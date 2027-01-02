package control

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
)

// This envelope is private installation input. The authenticated actor is supplied
// by the operator environment, never by the tenant or the archived JSON. Journal
// bytes and claims remain with the installer. Only fingerprints enter operations.
const RecoveryTransitionMaxBytes = 4 * RecoveryObservationMaxBytes

type recoveryTransition struct {
	Generation json.RawMessage `json:"generation"`
	Index      json.RawMessage `json:"archive"`
	Operation  string          `json:"operation_id"`
	Request    string          `json:"request_id"`
	Selector   string          `json:"selector_sha256"`
	Plan       string          `json:"plan_sha256"`
	Inspected  json.RawMessage `json:"inspection,omitempty"`
}

func parseRecoveryTransition(mode, actor string, raw []byte) (recoveryReservation, recoveryArchiveIndex, []byte, error) {
	var empty recoveryReservation
	var none recoveryArchiveIndex
	var input recoveryTransition
	var index recoveryArchiveIndex
	if dsgapi.UnmarshalObjectBounded(raw, &input, RecoveryTransitionMaxBytes, 128) != nil ||
		dsgapi.UnmarshalObjectBounded(input.Index, &index, RecoveryObservationMaxBytes, 48) != nil {
		return empty, none, nil, errRecoveryReserved
	}
	// Validate the nested binding independently, including key spelling.
	var fields map[string]json.RawMessage
	if json.Unmarshal(input.Index, &fields) != nil || dsgapi.UnmarshalObjectBounded(fields["original"], &index.Original, RecoveryObservationMaxBytes, 24) != nil {
		return empty, none, nil, errRecoveryReserved
	}
	g, err := parseRecoveryGeneration(input.Generation)
	r := recoveryReservation{Generation: g, Operation: input.Operation, Actor: actor, Request: input.Request, Selector: input.Selector, Plan: input.Plan, Archive: index.fingerprint()}
	if _, bad := r.payload(); err != nil || bad != nil || !index.matches(r) {
		return empty, none, nil, errRecoveryReserved
	}
	switch mode {
	case "reserve", "claim":
		if len(input.Inspected) != 0 {
			return empty, none, nil, errRecoveryReserved
		}
	case "settle", "recorded":
		if _, err := originalRecoveryReceipt(input.Inspected, r, index); err != nil {
			return empty, none, nil, errRecoveryReserved
		}
	default:
		return empty, none, nil, errRecoveryReserved
	}
	return r, index, input.Inspected, nil
}

// Check the independently archived, current closure before either transaction.
// The Owner is still authoritative for the retained budget and native gates.
func (snap recoveryOwnerSnapshot) admits(r recoveryReservation, a recoveryArchiveIndex, now time.Time) bool {
	if !snap.fresh(now) || snap.index != a || !a.matches(r) {
		return false
	}
	m := &snap.state
	c := m.ServiceClosure
	if m.PGInstance == nil || m.ResourceIdentity == nil || m.Active != nil || m.MigrationBlocksResources() || c == nil ||
		c.Reason != "idle_source_unconfirmed" || c.Origin != m.Owner || c.Pending() || c.SuspensionOperation != "" ||
		c.Rearm != nil || c.RearmContinuation != nil {
		return false
	}
	if ro := c.Reopen; ro != nil {
		if ro.Origin != m.Owner || ro.Rearm != nil || ro.Closing == nil || ro.Closing.Close == nil {
			return false
		}
		c = ro.Closing.Close
	}
	actor, _, closed, selected := c.Selection()
	return c.Origin == m.Owner && actor == m.Owner && !c.Pending() && c.SuspensionOperation == "" &&
		!closed.Open && closed.Instance == *m.PGInstance && closed.IssuerEpoch == actor.Epoch && selected == r.Selector
}

// Keep all cluster reads outside metadata locks. A successful reserve is
// explicitly not a dispatch. No retry or recovered commit can issue a claim.
func (s *server) admitRecoveryTransition(ctx context.Context, mode string, r recoveryReservation, a recoveryArchiveIndex) error {
	snap, err := s.readRecoveryOwner(ctx, r.Generation)
	if err != nil || !snap.admits(r, a, time.Now()) {
		return errRecoveryReserved
	}
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return errRecoveryReserved
	}
	defer tx.Rollback(ctx)
	switch mode {
	case "reserve":
		err = reserveRecoveryTx(ctx, tx, r)
	case "claim":
		err = consumeRecoveryDispatchTx(ctx, tx, r)
	default:
		return errRecoveryReserved
	}
	if err != nil || !snap.fresh(time.Now()) || ctx.Err() != nil {
		return errRecoveryReserved
	}
	if tx.Commit(ctx) != nil || ctx.Err() != nil || !snap.fresh(time.Now()) {
		return errRecoveryReserved
	}
	return nil
}

// TransitionDSGARecovery is for the trusted installation command only. It neither
// contacts a Guest nor changes the Owner. After a lost response the installer
// must inspect the original intent. The recorded path is strictly read-only.
func TransitionDSGARecovery(ctx context.Context, dsn, mode, actor string, raw []byte) (string, error) {
	r, index, inspected, err := parseRecoveryTransition(mode, actor, raw)
	if err != nil || dsn == "" || ctx.Err() != nil {
		return "", errRecoveryReserved
	}
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return "", errRecoveryReserved
	}
	defer db.Close()
	if mode == "recorded" {
		report, e := originalRecoveryReceipt(inspected, r, index)
		if e != nil || checkRecordedRecovery(ctx, db, r, report) != nil {
			return "", errRecoveryReserved
		}
		return "original_recorded", nil
	}
	kube, err := newKubeClient()
	if err != nil {
		return "", errRecoveryReserved
	}
	s := &server{db: db, kube: kube}
	if mode == "settle" {
		if s.settleDSGARecovery(ctx, r, index, inspected) != nil {
			return "", errRecoveryReserved
		}
		return "original_recorded", nil
	}
	if s.admitRecoveryTransition(ctx, mode, r, index) != nil {
		return "", errRecoveryReserved
	}
	if mode == "reserve" {
		return "reserved", nil
	}
	if s.checkRecoveryAttempt(ctx, r) != nil || ctx.Err() != nil {
		return "", errRecoveryReserved
	}
	return "claimed_once", nil
}
