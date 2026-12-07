package control

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
)

type kubeClient struct {
	base, namespace, token, tokenFile string
	http                              *http.Client
	cpuObserve                        dsgaCPUObserve // 仅私有协议测试注入；生产 nil 使用原可信 typed Reader。
}
type kubeError struct {
	Status  int
	Message string
}

func (e kubeError) Error() string { return fmt.Sprintf("kubernetes %d: %s", e.Status, e.Message) }

func newKubeClient() (*kubeClient, error) {
	namespace := env("NEON_KUBE_NAMESPACE", "neon")
	api := os.Getenv("NEON_KUBE_API")
	caFile, certFile, keyFile := os.Getenv("NEON_KUBE_CA"), os.Getenv("NEON_KUBE_CERT"), os.Getenv("NEON_KUBE_KEY")
	token := ""
	tokenFile := os.Getenv("NEON_KUBE_TOKEN_FILE")
	if api == "" {
		host := os.Getenv("KUBERNETES_SERVICE_HOST")
		if host == "" {
			return nil, errors.New("NEON_KUBE_API or Kubernetes service account required")
		}
		api = "https://" + host + ":" + env("KUBERNETES_SERVICE_PORT_HTTPS", "443")
		caFile = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
		tokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
		b, err := os.ReadFile(tokenFile)
		if err != nil {
			return nil, err
		}
		token = strings.TrimSpace(string(b))
	}
	target, err := url.Parse(api)
	if err != nil || target.Scheme != "https" || target.Host == "" || target.User != nil || target.RawQuery != "" || target.Fragment != "" {
		return nil, errors.New("Kubernetes API requires a fixed HTTPS endpoint without URL credentials")
	}
	if (certFile == "") != (keyFile == "") {
		return nil, errors.New("Kubernetes client certificate and key must be configured together")
	}
	ca, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("invalid Kubernetes CA")
	}
	// Mac/集群外开发通过SSH隧道连接时，拨号地址与服务证书身份不同。
	// 只覆盖受信任配置的校验名称，仍验证原CA和证书，绝不关闭TLS校验。
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool, ServerName: os.Getenv("NEON_KUBE_TLS_SERVER_NAME")}
	if tokenFile != "" && certFile != "" {
		return nil, errors.New("configure either Kubernetes token file or client certificate")
	}
	if certFile != "" && keyFile != "" {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, err
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
	}
	return &kubeClient{base: strings.TrimRight(api, "/"), namespace: namespace, token: token, tokenFile: tokenFile,
		http: &http.Client{Timeout: 35 * time.Second, Transport: &http.Transport{TLSClientConfig: tlsConfig, Proxy: nil}}}, nil
}

func (k *kubeClient) request(ctx context.Context, method, path string, body any) (map[string]any, error) {
	return k.requestBearer(ctx, method, path, body, "")
}

func (k *kubeClient) requestBearer(ctx context.Context, method, path string, body any, bearer string) (map[string]any, error) {
	var input io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		input = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, k.base+path, input)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		contentType := "application/json"
		if method == http.MethodPatch {
			contentType = "application/merge-patch+json"
		}
		req.Header.Set("Content-Type", contentType)
	}
	// Projected service-account tokens rotate. Re-read on each request so a
	// long-running gateway never keeps using its expired startup credential.
	token := k.token
	if k.tokenFile != "" {
		b, err := os.ReadFile(k.tokenFile)
		if err != nil {
			return nil, errors.New("Kubernetes service-account credential unavailable")
		}
		token = strings.TrimSpace(string(b))
		if token == "" {
			return nil, errors.New("empty Kubernetes service-account credential")
		}
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := k.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		var detail struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(b, &detail)
		if detail.Message == "" {
			detail.Message = resp.Status
		}
		return nil, kubeError{resp.StatusCode, detail.Message}
	}
	if len(b) == 0 {
		return map[string]any{}, nil
	}
	var result map[string]any
	if err := json.Unmarshal(b, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func (k *kubeClient) path(kind, name string) string {
	n := url.PathEscape(k.namespace)
	var collection string
	switch kind {
	case "vm":
		collection = "/apis/vm.neon.tech/v1/namespaces/" + n + "/virtualmachines"
	case "deployment":
		collection = "/apis/apps/v1/namespaces/" + n + "/deployments"
	case "pod":
		collection = "/api/v1/namespaces/" + n + "/pods"
	case "secret":
		collection = "/api/v1/namespaces/" + n + "/secrets"
	case "configmap":
		collection = "/api/v1/namespaces/" + n + "/configmaps"
	case "service":
		collection = "/api/v1/namespaces/" + n + "/services"
	case "certificate":
		collection = "/apis/cert-manager.io/v1/namespaces/" + n + "/certificates"
	default:
		panic("unknown Kubernetes kind")
	}
	if name != "" {
		collection += "/" + url.PathEscape(name)
	}
	return collection
}

func (k *kubeClient) serviceRequest(ctx context.Context, service string, port int, path, method string, body any) (map[string]any, error) {
	proxyPath := fmt.Sprintf("/api/v1/namespaces/%s/services/http:%s:%d/proxy/%s",
		url.PathEscape(k.namespace), url.PathEscape(service), port, strings.TrimLeft(path, "/"))
	return k.request(ctx, method, proxyPath, body)
}

func nested(item map[string]any, names ...string) any {
	var value any = item
	for _, name := range names {
		m, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = m[name]
	}
	return value
}
func number(value any) float64 {
	switch v := value.(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case int64:
		return float64(v)
	case int32:
		return float64(v)
	case int16:
		return float64(v)
	case int8:
		return float64(v)
	case string:
		n, _ := strconv.ParseFloat(v, 64)
		return n
	}
	return 0
}
func stringVal(value any) string {
	if value == nil {
		return ""
	}
	return fmt.Sprint(value)
}

func cpuMilli(value any) int {
	raw := stringVal(value)
	if strings.HasSuffix(raw, "m") {
		n, _ := strconv.ParseFloat(strings.TrimSuffix(raw, "m"), 64)
		return int(n)
	}
	n, _ := strconv.ParseFloat(raw, 64)
	return int(n * 1000)
}

// VM configuration and controller status can differ during a resize.
func quantityMiB(value any) (int64, bool) {
	q, err := resource.ParseQuantity(stringVal(value))
	if err != nil {
		return 0, false
	}
	bytes, exact := q.AsInt64()
	return bytes >> 20, exact && bytes > 0 && bytes%(1<<20) == 0
}

func readVMResources(item, result map[string]any) {
	if cpu := cpuMilli(nested(item, "spec", "guest", "cpus", "use")); cpu > 0 {
		result["cpu_milli"] = cpu
	}
	slot, ok := quantityMiB(nested(item, "spec", "guest", "memorySlotSize"))
	count := number(nested(item, "spec", "guest", "memorySlots", "use"))
	if ok && count > 0 && count <= math.MaxInt32 && count == math.Trunc(count) && slot <= math.MaxInt64/int64(count) {
		result["memory_mib"] = slot * int64(count)
	}
	if cpu := cpuMilli(nested(item, "status", "cpus")); cpu > 0 {
		result["reported_cpu_milli"] = cpu
	}
	if memory, ok := quantityMiB(nested(item, "status", "memorySize")); ok {
		result["reported_memory_mib"] = memory
	}
}

func (k *kubeClient) runtime(ctx context.Context, kind, name string) map[string]any {
	result, _ := k.runtimeResource(ctx, kind, name)
	return result
}

// Keep the original Kubernetes observation available to the endpoint reader.
// The raw workload is never serialized into the tenant response.
func (k *kubeClient) runtimeResource(ctx context.Context, kind, name string) (map[string]any, map[string]any) {
	result := map[string]any{"observed_state": "unknown", "observed_at": time.Now().UTC().Format(time.RFC3339Nano)}
	apiKind := kind
	if kind == "neonvm" {
		apiKind = "vm"
	}
	if apiKind != "vm" && apiKind != "deployment" {
		result["error"] = "unsupported_workload"
		return result, nil
	}
	item, err := k.request(ctx, "GET", k.path(apiKind, name), nil)
	if err != nil {
		var ke kubeError
		if errors.As(err, &ke) && ke.Status == 404 && apiKind == "vm" {
			result["observed_state"] = "suspended"
			result["phase"] = "Absent"
			result["cpu_milli"] = 0
			result["memory_mib"] = 0
		} else {
			result["error"] = "kubernetes_unavailable"
		}
		return result, nil
	}
	if kind == "deployment" {
		replicas := int(number(nested(item, "spec", "replicas")))
		ready := int(number(nested(item, "status", "readyReplicas")))
		result["replicas"], result["ready_replicas"] = replicas, ready
		if replicas == 0 {
			result["observed_state"] = "suspended"
		} else if ready > 0 {
			result["observed_state"] = "active"
		} else {
			result["observed_state"] = "starting"
		}
		return result, item
	}
	phase := stringVal(nested(item, "status", "phase"))
	result["phase"] = phase
	result["workload_uid"] = nested(item, "metadata", "uid")
	result["workload_created_at"] = nested(item, "metadata", "creationTimestamp")
	switch phase {
	case "Running", "Scaling":
		result["observed_state"] = "active"
	case "Failed":
		result["observed_state"] = "failed"
	case "Succeeded":
		result["observed_state"] = "succeeded"
	default:
		result["observed_state"] = "starting"
	}
	readVMResources(item, result)
	result["pod_name"] = nested(item, "status", "podName")
	result["node_name"] = nested(item, "status", "nodeName")
	return result, item
}
