package control

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/neondatabase/autoscaling/pkg/dsga/budgetclaims"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
)

func prewarmBackingDigest(state journal.Model) string {
	if state.InitialHeld == nil && state.CapacityHeld == nil && state.BudgetHeld == nil {
		return ""
	}
	raw, err := json.Marshal([]any{state.InitialHeld, state.CapacityHeld, state.BudgetHeld})
	if err != nil {
		return ""
	}
	d := sha256.Sum256(raw)
	return hex.EncodeToString(d[:])
}

func (s *server) runManualDSGAPrewarmWorker(ctx context.Context) {
	path := os.Getenv("NEON_DSGA_PREWARM_WORKER_POLICY_FILE")
	if path == "" || s.kube == nil {
		return
	}
	worker := newID("worker_")
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			settings, err := readDSGAPrewarmWorkerSettings(path, s.kube.namespace)
			if err != nil {
				s.logger.Warn("prewarm Worker policy unavailable")
				continue
			}
			key, err := settings.ownerSigner()
			if err != nil {
				s.logger.Warn("prewarm Worker signer unavailable")
				continue
			}
			fact, err := s.claimDSGAPrewarmOperation(ctx, worker)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				s.logger.Warn("prewarm operation claim unavailable")
				continue
			}
			done, stepErr := s.stepManualDSGAPrewarm(ctx, worker, fact, *settings, key)
			if !done {
				if err = s.deferDSGAPrewarmOperation(ctx, fact.Intent.Operation, worker, stepErr); err != nil && ctx.Err() == nil {
					s.logger.Warn("prewarm lease changed")
				}
			}
		}
	}
}

func (s *server) stepManualDSGAPrewarm(ctx context.Context, worker string, f dsgaPrewarmOperationFact, settings dsgaPrewarmWorkerSettings, key ed25519.PrivateKey) (bool, error) {
	if !f.ManualAuthorization || !f.validate() {
		return false, errDSGAPrewarmOperationChanged
	}
	if f.CancelRequested {
		switch f.Stage {
		case "queued":
			return s.finishManualDSGAPrewarm(ctx, worker, f, "cancelled", "cancelled_before_owner_selection")
		case "watching", "dispatch_frozen":
			next := f
			next.Stage = "stopping"
			return false, s.freezeDSGAPrewarmOperation(ctx, worker, f, next)
		case "stopping", "providers_drained":
		default:
			// A previous worker might have crossed the Owner or provider boundary.
			// Keep its original responsibility and never start new I/O on cancellation.
			return false, errDSGAPrewarmOwnerPending
		}
	}
	switch f.Stage {
	case "queued":
		return false, s.selectDSGAPrewarmWorkerOwner(ctx, worker, f)
	case "owner_selected":
		return false, s.prepareDSGAPrewarmWorkerOwner(ctx, worker, f, key)
	case "provider_planning":
		return false, s.planDSGAPrewarmWorkerProviders(ctx, worker, f, settings, key)
	case "provider_planned":
		return false, s.registerDSGAPrewarmWorkerProviders(ctx, worker, f, settings)
	case "provider_registered":
		return false, s.requestDSGAPrewarmDispatch(ctx, worker, f, settings)
	case "dispatch_requested":
		return false, s.confirmDSGAPrewarmDispatch(ctx, worker, f, key)
	case "dispatch_frozen":
		return false, s.startDSGAPrewarmWorker(ctx, worker, f, settings, key)
	case "watching", "stopping":
		return false, s.terminateDSGAPrewarmWorker(ctx, worker, f, settings, key)
	case "providers_drained":
		return s.settleManualDSGAPrewarm(ctx, worker, f)
	}
	return false, errDSGAPrewarmOperationChanged
}

func (s *server) settleManualDSGAPrewarm(ctx context.Context, worker string, f dsgaPrewarmOperationFact) (bool, error) {
	if !f.validate() || f.Stage != "providers_drained" || !canonicalPrewarmDigest(f.BackingSHA256) {
		return false, errDSGAPrewarmOperationChanged
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	current, err := s.readDSGAPrewarmWorkerOwner(ctx, f)
	if err != nil {
		return false, err
	}
	snapshot := current.snapshot
	state := snapshot.State()
	checkpoint, err := snapshot.Prewarm()
	if err != nil || current.leaseUID != f.ComputeExit.LeaseUID || checkpoint == nil || *checkpoint != f.ComputeExit.Checkpoint || state.Sequence < f.ComputeExit.JournalSequence || state.Active != nil || state.ServiceClosure != nil || state.MigrationBlocksResources() || prewarmBackingDigest(state) != f.BackingSHA256 {
		return false, errDSGAPrewarmOwnerPending
	}
	clients, _, err := newDSGAKubeClients(s.kube)
	if err != nil {
		return false, err
	}
	reader, err := budgetclaims.New(clients.CoreV1(), current.binding)
	if err != nil {
		return false, err
	}
	if state.InitialHeld != nil {
		initial, err := state.InitialBudgetFor()
		if err != nil {
			return false, err
		}
		if _, err = reader.ReadInitialBudget(ctx, snapshot, initial); err != nil {
			return false, err
		}
	} else if _, err = reader.ReadCurrent(ctx, snapshot); err != nil {
		return false, err
	}
	// The fixed prewarm allowance was already charged to the live parent VM.
	// Close just this child with its two-sided receipts, crediting zero Host bytes.
	end := "succeeded"
	if f.ComputeExit.Cancellation || f.CancelRequested {
		end = "cancelled"
	}
	return s.finishManualDSGAPrewarm(ctx, worker, f, end, "parent_backing_retained")
}

func (s *server) finishManualDSGAPrewarm(ctx context.Context, worker string, f dsgaPrewarmOperationFact, state, outcome string) (bool, error) {
	raw, err := json.Marshal(f)
	if err != nil {
		return false, err
	}
	tag, err := s.db.Exec(ctx, `UPDATE operations SET state=$4,finished_at=clock_timestamp(),lease_owner=NULL,lease_expires_at=NULL,
 payload=payload || jsonb_build_object('accounting_outcome',$5::text,'host_bytes_released',0)
 WHERE id=$1 AND action=$6 AND resource_type='endpoint_prewarm' AND state='retry_wait' AND lease_owner=$2
 AND lease_expires_at>clock_timestamp() AND payload=$3::jsonb`, f.Intent.Operation, worker, string(raw), state, outcome, dsgaPrewarmOperationAction)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() != 1 {
		return false, errDSGAPrewarmOperationChanged
	}
	return true, nil
}
