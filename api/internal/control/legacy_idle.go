package control

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// This observation lives only until enqueue. The operation payload, manual
// path and the worker's live connection and expected UID checks are unchanged.
type legacyIdleObservation struct {
	version int64
	seconds int
	born    time.Time
}

var errLegacyIdleChanged = errors.New("legacy idle observation no longer eligible")

func confirmLegacyIdle(ctx context.Context, tx pgx.Tx, p suspendPayload, observed legacyIdleObservation) error {
	if p.ExpectedVMUID == "" || p.WorkloadName != kubeName(p.EndpointID) || observed.born.IsZero() ||
		observed.version < 1 || !(computeLifecycle{true, observed.seconds}).valid() || !legacyIdleCapability().Enabled {
		return errLegacyIdleChanged
	}
	// Same advisory key as acquireProbeGate. A sample in progress must finish
	// before a later tick may decide. Never wait on the monitor or worker.
	var clear bool
	if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(hashtextextended($1, 741932))", p.EndpointID).Scan(&clear); err != nil {
		return err
	}
	if !clear {
		return errLegacyIdleChanged
	}

	// Serialize against lifecycle edits. Use a subsequent statement for
	// pending operations and samples so it sees commits made during the wait.
	var changed time.Time
	var expires *time.Time
	err := tx.QueryRow(ctx, `SELECT e.updated_at,b.expires_at FROM endpoints e
 JOIN projects p ON p.id=e.project_id AND p.deleted_at IS NULL AND p.state='ready' AND p.source='managed'
 JOIN branches b ON b.id=e.branch_id AND b.project_id=p.id AND b.deleted_at IS NULL AND b.state='ready'
 WHERE e.id=$1 AND e.project_id=$2 AND e.workload_name=$3 AND e.workload_kind='neonvm'
 AND e.state='active' AND e.deleted_at IS NULL AND e.scale_to_zero AND e.version=$4 AND e.idle_timeout_seconds=$5
 FOR SHARE OF p,b FOR UPDATE OF e`, p.EndpointID, p.ProjectID, p.WorkloadName, observed.version, observed.seconds).Scan(&changed, &expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return errLegacyIdleChanged
	}
	if err != nil {
		return err
	}
	var blocked bool
	if err = tx.QueryRow(ctx, `SELECT `+dsgaEndpointLifecycleExists+` OR EXISTS(
 SELECT 1 FROM operations o WHERE o.resource_type='endpoint' AND o.resource_id=e.id
 AND o.action IN ('suspend_endpoint',$2) AND o.state='failed' AND o.retryable)
 FROM endpoints e WHERE e.id=$1`, p.EndpointID, dsgaSuspendAction).Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return errLegacyIdleChanged
	}
	// A recent policy change starts a new window, even if a disable and
	// re-enable restored the same timeout. The VM must be at least this old.
	since := observed.born
	if changed.After(since) {
		since = changed
	}
	rows, err := tx.Query(ctx, idleSamplesSQL, p.EndpointID, since, observed.seconds)
	if err != nil {
		return err
	}
	samples, err := pgx.CollectRows(rows, pgx.RowToStructByPos[idleSample])
	if err != nil {
		return err
	}
	var now time.Time
	if err = tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		return err
	}
	if (expires != nil && !expires.After(now)) || !idleWindowEligible(samples, now, since, time.Duration(observed.seconds)*time.Second) {
		return errLegacyIdleChanged
	}
	return nil
}

// Legacy lifecycle edits require the same effective editor level as
// authorizeRoute. No DSGA release, binding or major-version gate applies.
func lockLegacyLifecycleAuthority(ctx context.Context, tx pgx.Tx, org, project string, u user) error {
	var member, grant string
	err := tx.QueryRow(ctx, `SELECT m.role FROM organizations o
 JOIN projects p ON p.org_id=o.id AND p.id=$2 AND p.deleted_at IS NULL
 JOIN organization_members m ON m.org_id=o.id AND m.user_id=$3
 JOIN users u ON u.id=m.user_id AND NOT u.disabled
 WHERE o.id=$1 AND o.state='active' AND p.state NOT IN ('deleted','deleting','recovering')
 FOR SHARE OF o,p,m,u`, org, project, u.ID).Scan(&member)
	if err != nil {
		return err
	}
	err = tx.QueryRow(ctx, `SELECT role FROM project_grants WHERE project_id=$1 AND user_id=$2 FOR SHARE`, project, u.ID).Scan(&grant)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if effectivePermission(member, grant) < 2 || (u.APIKey && (roleLevel(u.KeyRole) < 2 ||
		(u.KeyOrg != "" && u.KeyOrg != org) || (u.KeyProject != "" && u.KeyProject != project))) {
		return pgx.ErrNoRows
	}
	return nil
}

func failLegacyLifecycleAuthorization(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, pgx.ErrNoRows) {
		fail(w, r, 403, "forbidden", "Current project write permission is required")
		return
	}
	fail(w, r, 503, "metadata_unavailable", "Could not confirm project authority")
}

// auth already verified the CSRF proof or bearer secret. Lock that exact
// credential and check expiration with a fresh DB clock after all lock waits.
func lockLegacyLifecycleCredential(r *http.Request, tx pgx.Tx, org, project, endpoint string, u user) error {
	ctx := r.Context()
	var deadline *time.Time
	if err := tx.QueryRow(ctx, `SELECT b.expires_at FROM branches b JOIN endpoints e
 ON e.project_id=b.project_id AND e.branch_id=b.id WHERE e.id=$1 AND e.project_id=$2
 AND b.deleted_at IS NULL FOR SHARE OF b`, endpoint, project).Scan(&deadline); err != nil {
		return err
	}
	var expires time.Time
	if u.APIKey {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || token == "" {
			return pgx.ErrNoRows
		}
		if err := tx.QueryRow(ctx, `SELECT expires_at FROM api_keys
 WHERE id=$1 AND user_id=$2 AND key_hash=$3 AND revoked_at IS NULL
 AND COALESCE(org_id,'')=$4 AND COALESCE(project_id,'')=$5 AND max_role=$6 FOR SHARE`,
			u.KeyID, u.ID, digest(token), u.KeyOrg, u.KeyProject, u.KeyRole).Scan(&expires); err != nil {
			return err
		}
	} else {
		cookie, err := r.Cookie("neon_v2_session")
		if err != nil || cookie.Value == "" || u.CSRFHash == "" {
			return pgx.ErrNoRows
		}
		var binding *string
		if err = tx.QueryRow(ctx, `SELECT expires_at,sso_binding_id FROM sessions WHERE user_id=$1
 AND token_hash=$2 AND csrf_hash=$3 AND revoked_at IS NULL FOR SHARE`,
			u.ID, digest(cookie.Value), u.CSRFHash).Scan(&expires, &binding); err != nil {
			return err
		}
		if (binding != nil) != (u.SSOOrganization != "") {
			return pgx.ErrNoRows
		}
		if binding != nil {
			var valid bool
			if err = tx.QueryRow(ctx, `SELECT true FROM console_sso_bindings b
 JOIN console_sso_policies p ON p.org_id=b.org_id AND p.provider_id=b.provider_id
 AND p.provider_revision=b.provider_revision AND p.mode<>'disabled'
 JOIN organization_members m ON m.org_id=b.org_id AND m.user_id=b.user_id
 JOIN organizations o ON o.id=m.org_id AND o.state='active'
 WHERE b.id=$1 AND b.user_id=$2 AND b.org_id=$3 AND b.provider_id=$4 AND b.provider_revision=$5
 AND b.revoked_at IS NULL AND p.version=$6 FOR SHARE OF b,p,m,o`,
				*binding, u.ID, u.SSOOrganization, u.SSOProvider, u.SSORevision, u.SSOPolicyVersion).Scan(&valid); err != nil {
				return err
			}
		}
		// Check both the local session's MFA epoch and the target organization's
		// policy. A valid session from a different organization cannot satisfy it.
		var valid bool
		if err = tx.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM console_mfa f
 WHERE f.user_id=s.user_id AND f.enabled_at IS NOT NULL
 AND (s.mfa_verified_at IS NULL OR s.mfa_verified_at<f.enabled_at))
 AND NOT EXISTS(SELECT 1 FROM console_sso_policies p WHERE p.org_id=$2 AND p.mode='required'
 AND (p.org_id<>$3 OR p.provider_id<>$4 OR p.provider_revision<>$5 OR p.version<>$6))
 FROM sessions s WHERE s.token_hash=$1 AND COALESCE(s.sso_policy_version,0)=$6`,
			digest(cookie.Value), org, u.SSOOrganization, u.SSOProvider, u.SSORevision, u.SSOPolicyVersion).Scan(&valid); err != nil {
			return err
		}
		if !valid {
			return pgx.ErrNoRows
		}
	}
	var now time.Time
	if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		return err
	}
	if !expires.After(now) || (deadline != nil && !deadline.After(now)) {
		return pgx.ErrNoRows
	}
	return nil
}
