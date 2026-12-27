package control

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Prewarm has no built-in site addresses, signing key, rate or cache budget.
// The Worker resolves original provider Services and issuer UIDs at execution.
type dsgaPrewarmWorkerSettings struct {
	ProtocolVersion  uint32                             `json:"protocol_version"`
	ClusterDomain    string                             `json:"cluster_domain"`
	GatewayName      string                             `json:"gateway_service"`
	GatewayNamespace string                             `json:"gateway_namespace"`
	GatewayUID       string                             `json:"gateway_uid"`
	GatewayPort      uint16                             `json:"gateway_port"`
	OwnerSignerFile  string                             `json:"owner_signer_file"`
	GatewayCAFile    string                             `json:"gateway_ca_file"`
	WorkerCount      uint16                             `json:"worker_count"`
	RequestLimit     uint32                             `json:"request_limit"`
	IOPSLimit        uint32                             `json:"requests_per_second"`
	LayerByteLimit   uint64                             `json:"layer_byte_limit"`
	WorkSeconds      uint32                             `json:"work_seconds"`
	Profiles         map[uint64]dsgaPrewarmProviderSite `json:"providers"`
}

func (p dsgaPrewarmWorkerSettings) validate(namespace string) error {
	if p.ProtocolVersion != 1 || len(validation.IsDNS1123Subdomain(p.ClusterDomain)) != 0 || p.GatewayPort == 0 ||
		len(validation.IsDNS1035Label(p.GatewayName)) != 0 || len(validation.IsDNS1123Label(p.GatewayNamespace)) != 0 ||
		dsgapi.ValidateID(p.GatewayUID, "management gateway service UID") != nil ||
		!filepath.IsAbs(p.OwnerSignerFile) || !filepath.IsAbs(p.GatewayCAFile) ||
		p.WorkerCount == 0 || p.WorkerCount > 8 || p.RequestLimit == 0 || p.IOPSLimit == 0 || p.IOPSLimit > 1_000_000 ||
		p.WorkSeconds == 0 || p.WorkSeconds > 1800 || len(p.Profiles) == 0 || len(p.Profiles) > 128 {
		return fmt.Errorf("invalid trusted prewarm Worker policy")
	}
	for _, profile := range p.Profiles {
		if profile.ClusterDomain != p.ClusterDomain || !profile.valid(namespace) {
			return fmt.Errorf("invalid original prewarm provider profile")
		}
	}
	return nil
}

func (p dsgaPrewarmWorkerSettings) gatewayTLSName(namespace, workload string) (string, error) {
	if !computeWorkloadPattern.MatchString(workload) || len(validation.IsDNS1123Label(namespace)) != 0 ||
		p.validate(namespace) != nil {
		return "", fmt.Errorf("invalid original Compute management route")
	}
	// Network traffic reaches the fixed site Gateway Service. Its listener
	// selects the original Compute using the existing per-workload TLS SNI.
	serverName := workload + "-management." + namespace + ".svc"
	if len(validation.IsDNS1123Subdomain(serverName)) != 0 {
		return "", fmt.Errorf("invalid original Compute management DNS")
	}
	return serverName, nil
}

func readDSGAPrewarmWorkerSettings(path, namespace string) (*dsgaPrewarmWorkerSettings, error) {
	if path == "" {
		return nil, nil
	}
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("prewarm Worker policy must be projected at an absolute file path")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("prewarm Worker policy unavailable")
	}
	defer file.Close()
	const maxPolicyBytes = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(file, maxPolicyBytes+1))
	var p dsgaPrewarmWorkerSettings
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err != nil || len(raw) > maxPolicyBytes || dsgapi.ValidateJSON(raw, maxPolicyBytes, 4096) != nil ||
		decoder.Decode(&p) != nil || p.validate(namespace) != nil {
		return nil, fmt.Errorf("invalid trusted prewarm Worker policy")
	}
	return &p, nil
}

func (p dsgaPrewarmWorkerSettings) ownerSigner() (ed25519.PrivateKey, error) {
	file, err := os.Open(p.OwnerSignerFile)
	if err != nil {
		return nil, fmt.Errorf("prewarm Worker signing material unavailable")
	}
	defer file.Close()
	value, err := io.ReadAll(io.LimitReader(file, ed25519.SeedSize+1))
	if err != nil || len(value) != ed25519.SeedSize || bytes.Equal(value, make([]byte, ed25519.SeedSize)) {
		return nil, fmt.Errorf("invalid dedicated prewarm Worker signing material")
	}
	return ed25519.NewKeyFromSeed(value), nil
}
