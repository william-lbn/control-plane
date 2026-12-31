package control

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"net"
	"net/http"
	"time"

	vmv1 "github.com/neondatabase/autoscaling/neonvm/apis/neonvm/v1"
	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/neondatabase/autoscaling/pkg/dsga/journal"
	"github.com/neondatabase/autoscaling/pkg/dsga/resourceguard"
	"github.com/neondatabase/autoscaling/pkg/dsga/runtimeselection"
	"github.com/william-lbn/control-plane/api/internal/adapter"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// 公开状态仅投影本次真实GET的物理值，不把metadata、Pod Ready或applied代次
// 当作内存完成；中途代次变化返回未确认，下一次正常查询再观察。
type dsgaMemoryActual struct {
	ObservedAt         time.Time     `json:"observed_at"`
	VMMemoryBytes      dsgapi.Uint64 `json:"vm_memory_bytes"`
	SharedBufferBytes  dsgapi.Uint64 `json:"shared_buffer_bytes"`
	WorkMemoryMaxBytes dsgapi.Uint64 `json:"work_memory_max_bytes"`
	CapacityGeneration dsgapi.Uint64 `json:"capacity_generation"`
	AdmissionOpen      bool          `json:"sql_admission_open"`
}

func (s *server) observeDSGAEndpointMemory(ctx context.Context, e *dsgaEndpointRuntime, vm *vmv1.VirtualMachine, selected runtimeselection.Selection) (dsgaMemoryActual, error) {
	client := newDSGAProxy(nil).observer
	defer client.CloseIdleConnections()
	return s.observeDSGAEndpointMemoryWithHTTP(ctx, e, vm, selected, client)
}

// 与原初始化观察共用私有HTTP测试边界；生产地址仍只从原Service读取。
func (s *server) observeDSGAEndpointMemoryWithHTTP(ctx context.Context, e *dsgaEndpointRuntime, vm *vmv1.VirtualMachine, selected runtimeselection.Selection, client *http.Client) (dsgaMemoryActual, error) {
	var empty dsgaMemoryActual
	clients, vms, err := newDSGAKubeClients(s.kube)
	if err != nil {
		return empty, err
	}
	name := e.binding().Name
	cfg, err := clients.CoreV1().Secrets(e.Plan.Namespace).Get(ctx, name+"-config", metav1.GetOptions{})
	if err != nil {
		return empty, err
	}
	if string(cfg.UID) != e.ConfigUID || cfg.Immutable == nil || !*cfg.Immutable {
		return empty, errDSGACreationIdentity
	}
	credentials, err := clients.CoreV1().Secrets(e.Plan.Namespace).Get(ctx, name+"-credentials", metav1.GetOptions{})
	if err != nil {
		return empty, err
	}
	snap, err := snapshotDSGACredentials(credentials, e.Plan.Namespace, name+"-credentials", e.Payload.ProjectID, e.Payload.EndpointID)
	if err != nil || snap.reference() != e.Plan.Credentials {
		return empty, errDSGACreationIdentity
	}
	var serviceUID, sqlUID string
	if err = s.db.QueryRow(ctx, "SELECT service_uid FROM dsga_creation_services WHERE operation_id=$1 AND service_kind='management' AND vm_uid=$2", e.Operation, e.VMUID).Scan(&serviceUID); err != nil {
		return empty, err
	}
	if err = s.db.QueryRow(ctx, "SELECT service_uid FROM dsga_creation_services WHERE operation_id=$1 AND service_kind='postgres' AND vm_uid=$2", e.Operation, e.VMUID).Scan(&sqlUID); err != nil {
		return empty, err
	}
	in := managedSQLRouteInput{ProtocolVersion: 1, ManagementServiceUID: serviceUID, Binding: adapter.ManagedSQLBinding{ProtocolVersion: 1, Namespace: e.Plan.Namespace, ProjectID: e.Payload.ProjectID,
		EndpointID: e.Payload.EndpointID, BranchID: e.Payload.BranchID, TenantID: e.Payload.TenantID, TimelineID: e.Payload.TimelineID,
		VMUID: e.VMUID, Incarnation: e.Plan.Incarnation, ComputeInstanceID: e.Plan.ComputeInstanceID, ConfigSecretUID: e.ConfigUID,
		ConfigSHA256: managedSQLDigest(cfg.Data["config.json"]), SecretDataSHA256: managedSQLDataDigest(cfg.Data), CredentialSecretUID: string(credentials.UID), CredentialDataSHA256: managedSQLDataDigest(credentials.Data), ServiceUID: sqlUID}}
	source, err := readManagedSQLRouteSource(ctx, s.kube, in)
	if err != nil {
		return empty, err
	}
	observer, err := newDSGARuntimeObserver(client, source, e, selected)
	if err != nil {
		return empty, err
	}
	epoch := observer.epoch
	before, err := observer.memory(ctx)
	if err != nil {
		return empty, err
	}
	raw, err := observer.read(ctx, dsgaResourcePath)
	if err != nil {
		return empty, err
	}
	var root resourceguard.View
	if dsgapi.ValidateObservationJSON(raw, 1<<20, 65536) != nil || json.Unmarshal(raw, &root) != nil || root.Validate() != nil || root.Identity.VMUID != e.VMUID || root.Identity.ComputeInstanceID != e.Plan.ComputeInstanceID || root.IssuerFloorEpoch != epoch {
		return empty, errDSGACreationIdentity
	}
	limits, err := root.ConfirmedLimits()
	if err != nil {
		return empty, err
	}
	after, err := observer.memory(ctx)
	if err != nil || after.Instance != before.Instance || after.CapacityGeneration != before.CapacityGeneration ||
		after.LowBuffers != before.LowBuffers || after.HighBuffers != before.HighBuffers || after.AdmissionOpen != before.AdmissionOpen {
		return empty, errDSGACreationIdentity
	}
	latest, err := vms.NeonvmV1().VirtualMachines(e.Plan.Namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return empty, err
	}
	if latest.UID != vm.UID || latest.Status.PodName != vm.Status.PodName || latest.Status.Phase != vmv1.VmRunning || latest.Status.MemorySize == nil || vm.Status.MemorySize == nil ||
		latest.Status.MemorySize.Cmp(*vm.Status.MemorySize) != 0 || latest.Spec.Guest.MemorySlots.Use != vm.Spec.Guest.MemorySlots.Use {
		return empty, errDSGACreationIdentity
	}
	lastJournal, journalErr := journal.Inspect(latest, e.binding())
	if journalErr != nil || lastJournal.State().Owner.Epoch != epoch {
		return empty, errDSGACreationIdentity
	}
	memory, exact := latest.Status.MemorySize.AsInt64()
	if !exact || memory <= 0 || after.LowBuffers != after.HighBuffers {
		return empty, errDSGACreationIdentity
	}
	return dsgaMemoryActual{time.Now().UTC(), dsgapi.Uint64(memory), dsgapi.Uint64(after.LowBuffers) * 8192, limits.MemoryMaxBytes, after.CapacityGeneration, after.AdmissionOpen}, nil
}

// The initialization receipt checks role credentials and active HBA policy
// with fresh backend sessions. It is required for creation and publication,
// but using it to monitor idleness changes pg_stat_database.sessions.
// For an already bound instance, use Compute's existing management observer.
type dsgaRuntimeObserver struct {
	client   *http.Client
	source   managedSQLRouteSource
	instance dsgapi.Instance
	epoch    dsgapi.Uint64
}

func newDSGARuntimeObserver(client *http.Client, source managedSQLRouteSource, e *dsgaEndpointRuntime, selected runtimeselection.Selection) (dsgaRuntimeObserver, error) {
	var empty dsgaRuntimeObserver
	if client == nil || e == nil || source.vm == nil || source.management == nil || source.credentials == nil {
		return empty, errDSGACreationIdentity
	}
	startup, err := e.Plan.nativeBootstrap(e.Payload, e.VMUID)
	if err != nil || source.startup != startup || source.cfg.Spec.OperationUUID != e.Plan.OperationUUID ||
		source.snapshot.reference() != e.Plan.Credentials || selected.Instance.VMUID != startup.VMUID ||
		selected.Instance.ComputeInstanceID != startup.ComputeInstanceID || selected.Instance.Validate() != nil {
		return empty, errDSGACreationIdentity
	}
	log, err := journal.Inspect(source.vm, e.binding())
	if err != nil || log.State().Owner.Epoch == 0 {
		return empty, errDSGACreationIdentity
	}
	return dsgaRuntimeObserver{client: client, source: source, instance: selected.Instance, epoch: log.State().Owner.Epoch}, nil
}

const (
	dsgaMemoryPath   = "/dsg/v1/memory"
	dsgaResourcePath = "/dsg/v1/resource/state"
)

func (o dsgaRuntimeObserver) read(ctx context.Context, path string) ([]byte, error) {
	if path != dsgaMemoryPath && path != dsgaResourcePath {
		return nil, errDSGACreationIdentity
	}
	seed := o.source.credentials.Data["controlSigningSeed"]
	if len(seed) != ed25519.SeedSize || o.epoch == 0 {
		return nil, errDSGACreationIdentity
	}
	key := ed25519.NewKeyFromSeed(seed)
	now := time.Now()
	header, _ := json.Marshal(map[string]string{"alg": "EdDSA", "typ": "JWT", "kid": computeKeyID(key)})
	claims, _ := json.Marshal(dsgaProxyClaims{Audience: "neon-dsga", Scope: "compute_ctl:dsga", ComputeID: o.source.vm.Name,
		VMUID: o.instance.VMUID, ComputeInstanceID: o.instance.ComputeInstanceID, IssuerEpoch: o.epoch,
		NotBefore: uint64(now.Add(-time.Second).Unix()), Expires: uint64(now.Add(time.Minute).Unix())})
	signing := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	token := signing + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, []byte(signing)))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(o.source.management.Spec.ClusterIP, "3080")+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Cache-Control", "no-store")
	response, err := o.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	media, _, mediaErr := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if response.StatusCode != http.StatusOK || len(response.Header.Values("Cache-Control")) != 1 ||
		response.Header.Get("Cache-Control") != "no-store" || len(response.Header.Values("Content-Encoding")) != 0 ||
		mediaErr != nil || media != "application/json" || len(response.Header.Values("Content-Type")) != 1 {
		return nil, errDSGACreationIdentity
	}
	limit := int64(1 << 20)
	if path == dsgaMemoryPath {
		limit = 64 << 10
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, errDSGACreationIdentity
	}
	return raw, nil
}

func (o dsgaRuntimeObserver) memory(ctx context.Context) (dsgapi.Snapshot, error) {
	raw, err := o.read(ctx, dsgaMemoryPath)
	if err != nil {
		return dsgapi.Snapshot{}, err
	}
	return o.decodeMemory(raw)
}

func (o dsgaRuntimeObserver) decodeMemory(raw []byte) (dsgapi.Snapshot, error) {
	var fact dsgapi.MemoryResponse
	// MemoryResponse implements the strict SDK decoder on its own alias.
	if json.Unmarshal(raw, &fact) != nil || fact.ValidateFor(o.instance) != nil ||
		o.epoch == 0 || fact.Observed.IssuerFloorEpoch != o.epoch ||
		uint64(fact.Observed.MaximumBuffers)*8192 != o.source.startup.MaximumBufferBytes ||
		uint64(fact.Observed.LowBuffers)*8192 < o.source.startup.BootstrapBufferBytes {
		return dsgapi.Snapshot{}, errDSGACreationIdentity
	}
	return fact.Observed, nil
}
