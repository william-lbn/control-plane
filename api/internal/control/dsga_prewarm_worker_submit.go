package control

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func (p dsgaPrewarmWorkerSettings) gatewayServiceMatches(service *core.Service) bool {
	if service == nil || service.Namespace != p.GatewayNamespace || service.Name != p.GatewayName ||
		string(service.UID) != p.GatewayUID || service.ResourceVersion == "" || service.DeletionTimestamp != nil ||
		service.Spec.Type != core.ServiceTypeClusterIP || len(service.Spec.ExternalIPs) != 0 ||
		service.Spec.ExternalName != "" {
		return false
	}
	if ip := net.ParseIP(service.Spec.ClusterIP); ip == nil || !ip.IsGlobalUnicast() || ip.IsLoopback() {
		return false
	}
	matching := 0
	for _, port := range service.Spec.Ports {
		if port.Name == "dsga-tls" && port.Protocol == core.ProtocolTCP && port.Port == int32(p.GatewayPort) &&
			port.TargetPort == intstr.FromString("dsga-tls") && port.NodePort == 0 {
			matching++
		}
	}
	return matching == 1
}

// submitDSGAPrewarmToGateway sends at most one scoped start for the original
// Worker call. It never requests the Compute signing key or native token.
func submitDSGAPrewarmToGateway(ctx context.Context, kube *kubeClient, settings dsgaPrewarmWorkerSettings, intent dsgapi.PrewarmIntent,
	workload, signed string, body []byte, issuer ed25519.PublicKey, authorizeOperation func(context.Context) error) (dsgapi.PrewarmReceipt, error) {
	var empty dsgapi.PrewarmReceipt
	if kube == nil || authorizeOperation == nil || len(body) == 0 || len(body) > dsgaPrewarmScopedStartLimit || intent.Validate() != nil {
		return empty, errDSGAPrewarmOwnerPending
	}
	command, _, err := dsgapi.VerifyPrewarmOwnerCommand([]byte(signed), issuer, time.Now())
	if err != nil || command.Command.Action != dsgapi.CoordinationFreezeScopedPrewarm ||
		command.Command.Key == nil || *command.Command.Key != intent.Key || command.OriginalOrigin != intent.Origin ||
		command.Command.PrewarmProvider == nil {
		return empty, errDSGAPrewarmOwnerPending
	}
	digest := sha256.Sum256(body)
	if hex.EncodeToString(digest[:]) != command.Command.PrewarmProvider.RequestSHA256 {
		return empty, errDSGAPrewarmOwnerPending
	}
	sni, err := settings.gatewayTLSName(kube.namespace, workload)
	if err != nil {
		return empty, err
	}
	k8s, _, err := newDSGAKubeClients(kube)
	if err != nil {
		return empty, err
	}
	service, err := k8s.CoreV1().Services(settings.GatewayNamespace).Get(ctx, settings.GatewayName, metav1.GetOptions{})
	if err != nil || !settings.gatewayServiceMatches(service) {
		return empty, errDSGAPrewarmOwnerPending
	}
	base := "https://" + net.JoinHostPort(service.Spec.ClusterIP, strconv.Itoa(int(settings.GatewayPort)))
	file, err := os.Open(settings.GatewayCAFile)
	if err != nil {
		return empty, errDSGAPrewarmOwnerPending
	}
	defer file.Close()
	const maxCABytes = 64 << 10
	ca, err := io.ReadAll(io.LimitReader(file, maxCABytes+1))
	if err != nil || len(ca) > maxCABytes {
		return empty, errDSGAPrewarmOwnerPending
	}
	client, err := newDSGAStorageHTTP(sni, ca)
	if err != nil {
		return empty, err
	}
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithDeadline(ctx, time.Unix(int64(command.ExpiresAt), 0))
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, base+dsgaPrewarmScopedStartPath, bytes.NewReader(body))
	if err != nil {
		return empty, err
	}
	request.GetBody = nil
	request.Header.Set("Authorization", dsgaWorkerPrewarmAuthScheme+base64.RawURLEncoding.EncodeToString([]byte(signed)))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	if err := authorizeOperation(ctx); err != nil {
		return empty, err
	}
	response, err := client.Do(request)
	if err != nil {
		return empty, errDSGAPrewarmOwnerPending
	}
	defer response.Body.Close()
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || response.StatusCode != http.StatusAccepted ||
		response.Header.Get("Content-Encoding") != "" {
		return empty, errDSGAPrewarmOwnerPending
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 8193))
	var receipt dsgapi.PrewarmReceipt
	if err != nil || len(raw) > 8192 || json.Unmarshal(raw, &receipt) != nil || receipt.Validate(intent) != nil || receipt.State == "unknown" {
		return empty, errDSGAPrewarmOwnerPending
	}
	return receipt, nil
}
