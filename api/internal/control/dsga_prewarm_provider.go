package control

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const dsgaPrewarmProviderPrefix = "v1/dsga/prewarm/"
const dsgaPrewarmWorkerAudience = "neon-pageserver-prewarm-v1"

var errDSGAPrewarmProvider = errors.New("original prewarm provider result is unconfirmed")

type dsgaPrewarmProviderPlacement struct {
	ProviderOrigin uuid.UUID `json:"provider_origin"`
	NodeID         uint64    `json:"node_id"`
	TenantShard    string    `json:"tenant_shard"`
	TimelineID     string    `json:"timeline_id"`
	Generation     *uint32   `json:"generation"`
}

type dsgaPrewarmProviderBinding struct {
	TaskID          uuid.UUID `json:"task_id"`
	OperationDigest string    `json:"operation_digest"`
	ComputeOrigin   uuid.UUID `json:"compute_origin"`
	TenantShard     string    `json:"tenant_shard"`
	TimelineID      string    `json:"timeline_id"`
	Generation      uint32    `json:"generation"`
	GrantSequence   uint64    `json:"grant_sequence"`
}

type dsgaPrewarmProviderLocator struct {
	Binding        dsgaPrewarmProviderBinding `json:"binding"`
	ProviderOrigin uuid.UUID                  `json:"provider_origin"`
}

type dsgaPrewarmProviderGrant struct {
	dsgaPrewarmProviderLocator
	Workers        uint16 `json:"workers"`
	MaxRequests    uint32 `json:"max_requests"`
	RequestsPerSec uint32 `json:"max_requests_per_second"`
	MaxLayerBytes  uint64 `json:"max_layer_bytes"`
	ExpiresAt      uint64 `json:"expires_at"`
}

type dsgaPrewarmProviderReceipt struct {
	dsgaPrewarmProviderLocator
	ProtocolVersion           uint32 `json:"protocol_version"`
	Scope                     string `json:"scope"`
	Phase                     string `json:"phase"`
	WorkersOpen               uint16 `json:"workers_open"`
	WorkersCompleted          uint16 `json:"workers_completed"`
	RequestsAdmitted          uint32 `json:"requests_admitted"`
	LayerDownloadsStarted     uint64 `json:"layer_downloads_started"`
	LayerDownloadsInitialized uint64 `json:"layer_downloads_initialized"`
	LayerBytesReserved        uint64 `json:"layer_bytes_reserved"`
	HostReleaseAuthorized     *bool  `json:"host_release_authorized"`
}

func prewarmProviderFact(raw map[string]any, fact any, expected ...string) error {
	encoded, err := json.Marshal(raw)
	if err != nil || len(encoded) > 4096 {
		return errDSGAPrewarmProvider
	}
	fields, err := dsgaArrayExactObject(encoded, expected...)
	if err != nil {
		return errDSGAPrewarmProvider
	}
	if binding, present := fields["binding"]; present {
		if _, err := dsgaArrayExactObject(binding, "task_id", "operation_digest", "compute_origin", "tenant_shard", "timeline_id", "generation", "grant_sequence"); err != nil {
			return errDSGAPrewarmProvider
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	if decoder.Decode(fact) != nil {
		return errDSGAPrewarmProvider
	}
	return nil
}

func (c *dsgaStorageClient) prewarmPlacement(ctx context.Context, expectedNode uint64, shard, timeline string) (dsgaPrewarmProviderPlacement, error) {
	var placement dsgaPrewarmProviderPlacement
	if !validPrewarmProviderShard(shard) || !dsgaStorageID.MatchString(timeline) {
		return placement, errDSGAPrewarmProvider
	}
	fact, err := c.storageRequest(ctx, http.MethodGet, dsgaPrewarmProviderPrefix+"placement/"+shard+"/"+timeline, nil, "pageserverapi", true)
	if err != nil {
		return placement, err
	}
	if prewarmProviderFact(fact, &placement, "provider_origin", "node_id", "tenant_shard", "timeline_id", "generation") != nil ||
		placement.ProviderOrigin == uuid.Nil || placement.NodeID != expectedNode ||
		placement.TenantShard != shard || placement.TimelineID != timeline || placement.Generation == nil {
		return dsgaPrewarmProviderPlacement{}, errDSGAPrewarmProvider
	}
	return placement, nil
}

func validPrewarmProviderShard(shard string) bool {
	if len(shard) == 32 {
		return dsgaStorageID.MatchString(shard)
	}
	if len(shard) != 37 || shard[32] != '-' || !dsgaStorageID.MatchString(shard[:32]) {
		return false
	}
	index, err := hex.DecodeString(shard[33:])
	return err == nil && hex.EncodeToString(index) == shard[33:] && index[0] < index[1]
}

func (g dsgaPrewarmProviderGrant) validate() error {
	if g.ProviderOrigin == uuid.Nil || g.Binding.TaskID == uuid.Nil || g.Binding.ComputeOrigin == uuid.Nil ||
		len(g.Binding.OperationDigest) != 64 || !dsgaStorageID.MatchString(g.Binding.OperationDigest[:32]) ||
		!dsgaStorageID.MatchString(g.Binding.OperationDigest[32:]) || !validPrewarmProviderShard(g.Binding.TenantShard) ||
		!dsgaStorageID.MatchString(g.Binding.TimelineID) || g.Binding.GrantSequence == 0 ||
		g.Workers == 0 || g.Workers > 8 || g.MaxRequests == 0 || g.RequestsPerSec == 0 ||
		g.RequestsPerSec > 1_000_000 || g.ExpiresAt == 0 || g.ExpiresAt > uint64(1<<63-1) {
		return errDSGAPrewarmProvider
	}
	if g.Binding.TaskID != g.taskID() {
		return errDSGAPrewarmProvider
	}
	return nil
}

func (g dsgaPrewarmProviderGrant) taskID() uuid.UUID {
	h := sha256.New()
	h.Write([]byte("neon-dsga-prewarm-task-v1\x00"))
	h.Write([]byte(g.Binding.OperationDigest))
	h.Write(g.Binding.ComputeOrigin[:])
	h.Write(g.ProviderOrigin[:])
	h.Write([]byte{byte(len(g.Binding.TenantShard))})
	h.Write([]byte(g.Binding.TenantShard))
	h.Write([]byte(g.Binding.TimelineID))
	var wire [38]byte
	binary.BigEndian.PutUint32(wire[0:4], g.Binding.Generation)
	binary.BigEndian.PutUint64(wire[4:12], g.Binding.GrantSequence)
	binary.BigEndian.PutUint16(wire[12:14], g.Workers)
	binary.BigEndian.PutUint32(wire[14:18], g.MaxRequests)
	binary.BigEndian.PutUint32(wire[18:22], g.RequestsPerSec)
	binary.BigEndian.PutUint64(wire[22:30], g.MaxLayerBytes)
	binary.BigEndian.PutUint64(wire[30:38], g.ExpiresAt)
	h.Write(wire[:])
	var id uuid.UUID
	copy(id[:], h.Sum(nil))
	id[6] = (id[6] & 0x0f) | 0x80
	id[8] = (id[8] & 0x3f) | 0x80
	return id
}

func (r dsgaPrewarmProviderReceipt) validate(grant dsgaPrewarmProviderGrant) error {
	if r.dsgaPrewarmProviderLocator != grant.dsgaPrewarmProviderLocator ||
		r.ProtocolVersion != 1 || r.Scope != "pageserver_prewarm_io" ||
		r.HostReleaseAuthorized == nil || *r.HostReleaseAuthorized ||
		uint32(r.WorkersOpen)+uint32(r.WorkersCompleted) > uint32(grant.Workers) || r.RequestsAdmitted > grant.MaxRequests ||
		r.LayerDownloadsInitialized > r.LayerDownloadsStarted || r.LayerBytesReserved > grant.MaxLayerBytes {
		return errDSGAPrewarmProvider
	}
	switch r.Phase {
	case "completed", "cancelled":
		if r.WorkersOpen != 0 || r.LayerDownloadsInitialized != r.LayerDownloadsStarted {
			return errDSGAPrewarmProvider
		}
	case "open", "cancelling", "unconfirmed":
	default:
		return errDSGAPrewarmProvider
	}
	return nil
}

type dsgaPrewarmProviderAction string

const (
	dsgaPrewarmProviderRegister dsgaPrewarmProviderAction = "register"
	dsgaPrewarmProviderObserve  dsgaPrewarmProviderAction = "observe"
	dsgaPrewarmProviderFinish   dsgaPrewarmProviderAction = "finish"
	dsgaPrewarmProviderCancel   dsgaPrewarmProviderAction = "cancel"
)

// Operates on one immutable original grant. Ambiguous failures are left for
// the durable caller to replay and never produce a replacement provider key.
func (c *dsgaStorageClient) prewarmProvider(ctx context.Context, action dsgaPrewarmProviderAction, grant dsgaPrewarmProviderGrant) (dsgaPrewarmProviderReceipt, error) {
	var receipt dsgaPrewarmProviderReceipt
	if err := grant.validate(); err != nil {
		return receipt, err
	}
	var body any
	switch action {
	case dsgaPrewarmProviderRegister:
		body = grant
	case dsgaPrewarmProviderObserve, dsgaPrewarmProviderFinish, dsgaPrewarmProviderCancel:
		body = grant.dsgaPrewarmProviderLocator
	default:
		return receipt, errDSGAPrewarmProvider
	}
	fact, err := c.storageRequest(ctx, http.MethodPost, dsgaPrewarmProviderPrefix+string(action), body, "pageserverapi", true)
	if err != nil {
		return receipt, err
	}
	if prewarmProviderFact(fact, &receipt, "binding", "provider_origin", "protocol_version", "scope", "phase", "workers_open", "workers_completed",
		"requests_admitted", "layer_downloads_started", "layer_downloads_initialized", "layer_bytes_reserved", "host_release_authorized") != nil ||
		receipt.validate(grant) != nil {
		return dsgaPrewarmProviderReceipt{}, errDSGAPrewarmProvider
	}
	return receipt, nil
}

type dsgaPrewarmWorkerClaims struct {
	dsgaPrewarmProviderLocator
	Worker               uint16 `json:"worker"`
	Audience             string `json:"aud"`
	ExpiresAt            uint64 `json:"exp"`
	jwt.RegisteredClaims `json:"-"`
}

// The private key is supplied by the independently configured storage issuer.
// Only a matching, open receipt can produce a short-lived worker credential.
func (c *dsgaStorageClient) signPrewarmWorker(grant dsgaPrewarmProviderGrant, opened dsgaPrewarmProviderReceipt, worker uint16, signer ed25519.PrivateKey, now time.Time) (string, error) {
	if c == nil || len(signer) != ed25519.PrivateKeySize || !c.publicKey.Equal(signer.Public()) ||
		grant.validate() != nil || opened.validate(grant) != nil || opened.Phase != "open" || worker >= grant.Workers {
		return "", errDSGAPrewarmProvider
	}
	end := time.Unix(int64(grant.ExpiresAt), 0)
	validity := end.Sub(now)
	if validity <= 0 || validity > time.Hour {
		return "", errDSGAPrewarmProvider
	}
	claims := dsgaPrewarmWorkerClaims{
		dsgaPrewarmProviderLocator: grant.dsgaPrewarmProviderLocator,
		Worker:                     worker,
		Audience:                   dsgaPrewarmWorkerAudience,
		ExpiresAt:                  grant.ExpiresAt,
		RegisteredClaims: jwt.RegisteredClaims{
			Audience:  jwt.ClaimStrings{dsgaPrewarmWorkerAudience},
			ExpiresAt: jwt.NewNumericDate(end),
		},
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims).SignedString(signer)
	if err != nil || len(token) > 2048 {
		return "", errDSGAPrewarmProvider
	}
	return token, nil
}
