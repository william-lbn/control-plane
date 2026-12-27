package control

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"time"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
)

const dsgaWorkerPrewarmAuthScheme = "DSGAPrewarm "

// Only a trusted Worker may present this signature. The value is the original
// bounded Owner command, with the complete outbound body represented by SHA.
func decodeDSGAWorkerScopedStartAuth(header string, now time.Time) (string, dsgapi.PrewarmOwnerCommand, bool) {
	var empty dsgapi.PrewarmOwnerCommand
	const maxEncoded = ((4096 + 2) / 3) * 4
	rawHeader, present := strings.CutPrefix(header, dsgaWorkerPrewarmAuthScheme)
	if !present || len(rawHeader) > maxEncoded {
		return "", empty, false
	}
	format := base64.RawURLEncoding
	encoded := os.Getenv("NEON_DSG_GATEWAY_PREWARM_WORKER_PUBLIC_KEY")
	key, err := format.DecodeString(encoded)
	if err != nil || len(key) != ed25519.PublicKeySize || format.EncodeToString(key) != encoded {
		return "", empty, false
	}
	raw, err := format.DecodeString(rawHeader)
	if err != nil || format.EncodeToString(raw) != rawHeader {
		return "", empty, false
	}
	command, _, err := dsgapi.VerifyPrewarmOwnerCommand(raw, ed25519.PublicKey(key), now)
	if err != nil || command.Command.Action != dsgapi.CoordinationFreezeScopedPrewarm {
		return "", empty, false
	}
	return string(raw), command, true
}

func validDSGAWorkerScopedStart(raw, installed string, request dsgapi.PrewarmOwnerCommand, body []byte, snapshot *journal.Snapshot) bool {
	if raw == "" || raw != installed || snapshot == nil || !snapshot.Dispatchable() ||
		request.Command.Key == nil || request.Command.PrewarmProvider == nil {
		return false
	}
	state := snapshot.State()
	if state.Incarnation != request.Incarnation || state.PGInstance == nil ||
		dsgapi.CoordinationBinding(*state.PGInstance) != request.Command.Instance ||
		state.Owner.Epoch != request.Command.ExpectedOwnerEpoch {
		return false
	}
	checkpoint, err := snapshot.Prewarm()
	if err != nil || checkpoint == nil || checkpoint.Intent.Key != *request.Command.Key ||
		checkpoint.Intent.Origin != request.OriginalOrigin ||
		checkpoint.ProviderAuthorization() != *request.Command.PrewarmProvider {
		return false
	}
	digest := sha256.Sum256(body)
	if hex.EncodeToString(digest[:]) != request.Command.PrewarmProvider.RequestSHA256 {
		return false
	}
	claims := dsgaProxyClaims{Scope: "compute_ctl:dsga", VMUID: request.Command.Instance.VMUID,
		ComputeInstanceID: request.Command.Instance.ComputeInstanceID, IssuerEpoch: request.Command.ExpectedOwnerEpoch}
	return validDSGAPrewarmProxy(http.MethodPost, dsgaPrewarmScopedStartPath, body, claims, state,
		snapshot.VirtualMachine().Annotations[dsgaPrewarmOwnerAnnotation])
}

// Minted for the single internal forward only. The token is never returned to
// the Worker. The VM's original per-instance signing key and native scope are
// unchanged, and the frozen body's check remains independent of the token.
func dsgaWorkerNativePrewarmToken(key ed25519.PrivateKey, workload string, claims dsgaProxyClaims, expiry dsgapi.Uint64, now time.Time) string {
	if len(key) != ed25519.PrivateKeySize || now.Unix() <= 0 || expiry <= dsgapi.Uint64(now.Unix()) {
		return ""
	}
	expires := min(int64(expiry), now.Add(time.Minute).Unix())
	header, _ := json.Marshal(map[string]any{"alg": "EdDSA", "typ": "JWT", "kid": computeKeyID(key)})
	payload, _ := json.Marshal(map[string]any{
		"aud": "neon-dsga", "scope": "compute_ctl:dsga", "compute_id": workload,
		"vm_uid": claims.VMUID, "compute_instance_id": claims.ComputeInstanceID, "issuer_epoch": claims.IssuerEpoch,
		"nbf": now.Add(-2 * time.Second).Unix(), "exp": expires,
	})
	format := base64.RawURLEncoding
	input := format.EncodeToString(header) + "." + format.EncodeToString(payload)
	return input + "." + format.EncodeToString(ed25519.Sign(key, []byte(input)))
}
