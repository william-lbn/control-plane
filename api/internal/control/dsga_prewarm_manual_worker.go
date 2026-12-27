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
	"github.com/jackc/pgx/v5/pgxpool"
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

// A live, policy-qualified Worker holds this shared database/schema lock on a
// dedicated connection. Disconnecting withdraws readiness from every API pod.
const manualPrewarmReadyLock int32 = 0x5057524d

func (s *server) announceManualPrewarm(ctx context.Context) (*pgxpool.Conn, error) {
	conn, err := s.db.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	_, err = conn.Exec(ctx, `SELECT pg_advisory_lock_shared($1::integer,current_schema()::regnamespace::oid::integer)`, manualPrewarmReadyLock)
	if err != nil {
		closeManualPrewarmAnnouncement(conn)
		return nil, err
	}
	return conn, nil
}

func closeManualPrewarmAnnouncement(conn *pgxpool.Conn) {
	if conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn.Conn().Close(ctx)
	conn.Release()
}

func (s *server) runManualDSGAPrewarmWorker(ctx context.Context) {
	path := os.Getenv("NEON_DSGA_PREWARM_WORKER_POLICY_FILE")
	if !manualPrewarmEnabled() || path == "" || s.kube == nil {
		return
	}
	var ready *pgxpool.Conn
	withdraw := func() { closeManualPrewarmAnnouncement(ready); ready = nil }
	defer withdraw()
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
				withdraw()
				s.logger.Warn("prewarm Worker policy unavailable")
				continue
			}
			key, err := settings.ownerSigner()
			if err != nil {
				withdraw()
				s.logger.Warn("prewarm Worker signer unavailable")
				continue
			}
			if ready != nil && ready.Ping(ctx) != nil {
				withdraw()
			}
			if ready == nil {
				ready, err = s.announceManualPrewarm(ctx)
				if err != nil {
					continue
				}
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
			return s.finishManualDSGAPrewarm(ctx, worker, f)
		case "dispatch_requested":
			// 原 Owner 可能已经持久化同一请求。只接收既有凭据，后续仍走停止与排空。
			return false, s.confirmDSGAPrewarmDispatch(ctx, worker, f, key)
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
	return s.finishManualDSGAPrewarm(ctx, worker, f)
}

// 沿用原 Owner 已持久化的退出结果。排空只结束子任务占用，无法证明缓存实际装入。
// 原生 GetPage 每页一次准入。未命中分片允许零请求，活跃分片必须有完成的 Worker。
func prewarmCompletion(f dsgaPrewarmOperationFact) (state, code, message string) {
	exit := f.ComputeExit
	r := exit.Checkpoint.Result
	if f.CancelRequested || exit.Cancellation || r.Outcome == "cancelled" {
		return "cancelled", "", ""
	}
	// 取消按整笔原操作判定。各分片可能在取消前后分别排空，不能让分片编号决定终态。
	for _, p := range f.ProviderDrain {
		if p.Phase == "cancelled" {
			return "cancelled", "", ""
		}
	}
	var admitted uint64
	for _, p := range f.ProviderDrain {
		if p.Phase != "completed" || p.RequestsAdmitted != 0 && p.WorkersCompleted == 0 {
			return "failed", "prewarm_provider_unconfirmed", "Prewarm provider completion was not confirmed"
		}
		admitted += uint64(p.RequestsAdmitted)
	}
	switch r.Outcome {
	case "failed":
		return "failed", "prewarm_compute_failed", "Compute reported a prewarm failure"
	case "skipped":
		return "failed", "prewarm_skipped", "Compute skipped the prewarm request"
	case "completed":
		if r.InstalledPages == 0 {
			return "failed", "prewarm_no_pages_installed", "Prewarm did not install any pages"
		}
		if r.AcknowledgedKnown && r.InstalledPages <= r.AcknowledgedPages &&
			r.AcknowledgedPages <= r.TotalPages && uint64(r.AcknowledgedPages) <= admitted {
			return "succeeded", "", ""
		}
	}
	// 旧版本的退出记录没有结果，保留证据，不补发请求或把未知计为命中。
	return "failed", "prewarm_result_unconfirmed", "Prewarm page installation could not be confirmed"
}

func (s *server) finishManualDSGAPrewarm(ctx context.Context, worker string, f dsgaPrewarmOperationFact) (bool, error) {
	if !f.ManualAuthorization || !f.validate() {
		return false, errDSGAPrewarmOperationChanged
	}
	var state, outcome, code, message string
	switch {
	case f.Stage == "queued" && f.CancelRequested:
		state, outcome = "cancelled", "cancelled_before_owner_selection"
	case f.Stage == "providers_drained" && canonicalPrewarmDigest(f.BackingSHA256):
		state, code, message = prewarmCompletion(f)
		outcome = "parent_backing_retained"
	default:
		return false, errDSGAPrewarmOperationChanged
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return false, err
	}
	tag, err := s.db.Exec(ctx, `UPDATE operations SET state=$4,finished_at=clock_timestamp(),lease_owner=NULL,lease_expires_at=NULL,
 error_code=NULLIF($7::text,''),error_message=NULLIF($8::text,''),retryable=false,
 payload=payload || jsonb_build_object('accounting_outcome',$5::text,'host_bytes_released',0)
 WHERE id=$1 AND action=$6 AND resource_type='endpoint_prewarm' AND state='retry_wait' AND lease_owner=$2
 AND lease_expires_at>clock_timestamp() AND payload=$3::jsonb`, f.Intent.Operation, worker, string(raw), state, outcome, dsgaPrewarmOperationAction, code, message)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() != 1 {
		return false, errDSGAPrewarmOperationChanged
	}
	return true, nil
}
