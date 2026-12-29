package control

import (
	"context"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"syscall"
	"time"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/william-lbn/control-plane/api/internal/adapter"
)

type adapterKubernetes struct{ kube *kubeClient }

func (a adapterKubernetes) Request(ctx context.Context, method, path string, body any) (map[string]any, error) {
	result, err := a.kube.request(ctx, method, path, body)
	// Preserve the old bounded retry only for transient reads. Neither malformed
	// JSON, HTTP failures, TLS trust errors, cancellation nor mutations are replayed.
	if err != nil && method == http.MethodGet && body == nil && ctx.Err() == nil && transientAdapterRead(err) {
		if pauseErr := waitAdapterRetry(ctx); pauseErr == nil {
			result, err = a.kube.request(ctx, method, path, body)
		}
	}
	var dependency kubeError
	if errors.As(err, &dependency) {
		return nil, adapter.APIError{Status: dependency.Status}
	}
	return result, err
}
func transientAdapterRead(err error) bool {
	var trust x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var host x509.HostnameError
	if errors.As(err, &trust) || errors.As(err, &invalid) || errors.As(err, &host) {
		return false
	}
	var network net.Error
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ETIMEDOUT) || (errors.As(err, &network) && network.Timeout())
}
func waitAdapterRetry(ctx context.Context) error {
	timer := time.NewTimer(200 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func RunProxyAdapter(ctx context.Context) error {
	kube, err := newKubeClient()
	if err != nil {
		return err
	}
	kube.namespace = env("POD_NAMESPACE", kube.namespace)
	kube.http.Timeout = 15 * time.Second
	wakes, err := strconv.Atoi(env("NEON_ADAPTER_MAX_WAKES", "8"))
	if err != nil {
		return errors.New("invalid wake concurrency")
	}
	timeout, err := time.ParseDuration(env("NEON_ADAPTER_WAKE_TIMEOUT", "300s"))
	if err != nil {
		return errors.New("invalid wake timeout")
	}
	node, err := strconv.ParseUint(env("NEON_ADAPTER_PAGESERVER_NODE_ID", "2"), 10, 64)
	if err != nil {
		return errors.New("invalid Pageserver node ID")
	}
	config := adapter.Config{Namespace: kube.namespace, RoutesSecret: env("ROUTES_SECRET", routesSecret), NotificationsConfigMap: env("NOTIFICATIONS_CONFIGMAP", "neon-control-notifications"),
		ProxyToken: adapter.Credential{File: os.Getenv("PROXY_API_TOKEN_FILE"), Value: os.Getenv("PROXY_API_TOKEN")}, HookToken: adapter.Credential{File: os.Getenv("CONTROLLER_HOOK_TOKEN_FILE"), Value: os.Getenv("CONTROLLER_HOOK_TOKEN")},
		WakeTimeout: timeout, PollInterval: 2 * time.Second, MaxConcurrentWakes: wakes, PageserverNodeID: node}
	if raw := os.Getenv("NEON_ADAPTER_STORAGE_PROFILE"); raw != "" {
		profile, err := adapterStorageProfile(raw, kube.namespace)
		if err != nil {
			return err
		}
		config.ReadTenant = func(ctx context.Context, tenant string) (map[string]any, error) {
			storage, err := newDSGAStorageClientAccess(ctx, kube, profile, false)
			if err != nil {
				return nil, err
			}
			defer storage.CloseIdleConnections()
			return storage.request(ctx, http.MethodGet, "control/v1/tenant/"+tenant, nil)
		}
	}
	enabled, err := sqlWakeConfigured()
	if err != nil {
		return err
	}
	// The original HTTP server keeps hooks and health checks but must not
	// authenticate managed customers around the dedicated listener.
	compat := config
	compat.ManagedProbeOnly = enabled
	service, err := adapter.New(compat, adapterKubernetes{kube}, slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if err != nil {
		return err
	}
	httpServer := &http.Server{Addr: env("NEON_ADAPTER_BIND", ":8080"), Handler: service.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: timeout + 10*time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384}
	result := make(chan error, 2)
	var sqlWakeHTTP *http.Server
	if enabled {
		sqlWakeHTTP, err = newSQLWakeAdapter(config, adapterKubernetes{kube}, slog.New(slog.NewJSONHandler(os.Stdout, nil)))
		if err != nil {
			return err
		}
		go func() { result <- sqlWakeHTTP.ListenAndServeTLS("", "") }()
	}
	go func() { result <- httpServer.ListenAndServe() }()
	select {
	case <-ctx.Done():
	case err = <-result:
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if sqlWakeHTTP != nil {
		if stopErr := sqlWakeHTTP.Shutdown(shutdown); stopErr != nil {
			_ = sqlWakeHTTP.Close()
			if err == nil {
				err = stopErr
			}
		}
	}
	if stopErr := httpServer.Shutdown(shutdown); stopErr != nil {
		_ = httpServer.Close()
		if err == nil {
			err = stopErr
		}
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// 环境变量只携带Service/Secret引用，实际CA/JWT每次从固定UID对象读取，支持轮转。
func adapterStorageProfile(raw, namespace string) (dsgaStorageProfile, error) {
	var p dsgaStorageProfile
	if len(raw) > 4096 || dsgapi.ValidateJSON([]byte(raw), 4096, 64) != nil || dsgapi.UnmarshalObject([]byte(raw), &p) != nil || p.validate(namespace) != nil {
		return dsgaStorageProfile{}, errDSGAStorageManagement
	}
	return p, nil
}
