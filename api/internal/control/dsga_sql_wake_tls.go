package control

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	dsgapi "github.com/neondatabase/autoscaling/pkg/api/dsga"
	"github.com/william-lbn/control-plane/api/internal/adapter"
)

// The public API, Worker and compatibility adapter listener must never expose
// internal wake admission. Activation requires an explicit, complete profile.
func sqlWakeConfigured() (bool, error) {
	switch os.Getenv("NEON_DSGA_SQL_WAKE_ENABLED") {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, errSQLWake
	}
}

func sqlWakePort(value string) (string, error) {
	port, err := strconv.ParseUint(value, 10, 16)
	if err != nil || port == 0 || strconv.FormatUint(port, 10) != value {
		return "", errSQLWake
	}
	return net.JoinHostPort("", value), nil
}

func sqlWakeDNS(name string) bool {
	if name == "" || len(name) > 253 || net.ParseIP(name) != nil || !strings.Contains(name, ".") {
		return false
	}
	for _, part := range strings.Split(name, ".") {
		if len(part) == 0 || len(part) > 63 || part[0] == '-' || part[len(part)-1] == '-' {
			return false
		}
		for _, r := range part {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

func sqlWakePeer(name string) (tls.Certificate, *x509.CertPool, error) {
	cert, err := tls.LoadX509KeyPair(os.Getenv(name+"_CERT_FILE"), os.Getenv(name+"_KEY_FILE"))
	if err != nil {
		return tls.Certificate{}, nil, errSQLWake
	}
	ca, err := os.ReadFile(os.Getenv(name + "_CA_FILE"))
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return tls.Certificate{}, nil, errSQLWake
	}
	return cert, roots, nil
}

// The API and Adapter share no DB credentials. The API accepts only the
// configured client leaf identity, under a separate trust root.
func (s *server) newSQLWakeBrokerServer() (*http.Server, error) {
	if s.processRole != roleAPI || len(s.idempotencyKey) < 32 || !dsgaAutoSuspensionEnabled() ||
		os.Getenv("NEON_DSGA_SUSPENSION_ENABLED") != "true" {
		return nil, errSQLWake
	}
	addr, err := sqlWakePort(os.Getenv("NEON_SQL_WAKE_BROKER_PORT"))
	if err != nil {
		return nil, err
	}
	client := os.Getenv("NEON_SQL_WAKE_ADAPTER_NAME")
	if !sqlWakeDNS(client) {
		return nil, errSQLWake
	}
	cert, ca, err := sqlWakePeer("NEON_SQL_WAKE_BROKER")
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(os.Getenv("NEON_SQL_WAKE_TICKET_KEY_FILE"))
	if err != nil {
		return nil, errSQLWake
	}
	key, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || bytes.Equal(key, s.idempotencyKey) {
		return nil, errSQLWake
	}
	seal, err := newSQLWakeSeal(key)
	if err != nil {
		return nil, err
	}
	budget, err := sqlWakeBudget()
	if err != nil {
		return nil, err
	}
	secure := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: ca,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.VerifiedChains) == 0 || len(cs.PeerCertificates) == 0 {
				return errSQLWake
			}
			peer := cs.PeerCertificates[0]
			if peer.IsCA || len(peer.DNSNames) != 1 || peer.DNSNames[0] != client {
				return errSQLWake
			}
			return nil
		}}
	return sqlWakeListener(addr, &sqlWakeBroker{api: s, seal: seal, budget: budget}, secure, budget), nil
}

func sqlWakeBudget() (time.Duration, error) {
	if os.Getenv("NEON_SQL_CONNECT_TIMEOUT_SECONDS") == "" {
		return 0, errSQLWake
	}
	return sqlConnectTimeout()
}

func sqlWakeListener(addr string, handler http.Handler, secure *tls.Config, budget time.Duration) *http.Server {
	return &http.Server{Addr: addr, Handler: handler, TLSConfig: secure, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: budget, WriteTimeout: budget, IdleTimeout: budget, MaxHeaderBytes: 16384}
}

func sqlWakeClient(budget time.Duration) (adapter.SQLWakeBroker, error) {
	host := os.Getenv("NEON_SQL_WAKE_BROKER_NAME")
	port, err := sqlWakePort(os.Getenv("NEON_SQL_WAKE_BROKER_PORT"))
	if err != nil || !sqlWakeDNS(host) {
		return nil, errSQLWake
	}
	cert, roots, err := sqlWakePeer("NEON_SQL_WAKE_ADAPTER")
	if err != nil {
		return nil, err
	}
	origin := "https://" + host + port + "/internal/sql-wake/v1"
	client := &http.Client{Timeout: budget, Transport: &http.Transport{
		TLSClientConfig:    &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, Certificates: []tls.Certificate{cert}, ServerName: host},
		DisableCompression: true, IdleConnTimeout: budget, MaxResponseHeaderBytes: 16384,
	}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context, q adapter.SQLWakeCheck) (adapter.SQLWakeReply, error) {
		var status adapter.SQLWakeReply
		body, err := json.Marshal(q)
		if err != nil || len(body) > 16384 || !q.Valid() {
			return status, errSQLWake
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin, bytes.NewReader(body))
		if err != nil {
			return status, errSQLWake
		}
		req.Header.Set("Content-Type", "application/json")
		response, err := client.Do(req)
		if err != nil {
			return status, errSQLWake
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "application/json" {
			return status, errSQLWake
		}
		raw, err := io.ReadAll(io.LimitReader(response.Body, 8193))
		if err != nil || len(raw) > 8192 || dsgapi.ValidateJSON(raw, 8192, 32) != nil || dsgapi.UnmarshalObject(raw, &status) != nil {
			return status, errSQLWake
		}
		return status, nil
	}, nil
}

func newSQLWakeAdapter(config adapter.Config, kube adapter.Kubernetes, logger *slog.Logger) (*http.Server, error) {
	addr, err := sqlWakePort(os.Getenv("NEON_SQL_WAKE_PROXY_PORT"))
	if err != nil {
		return nil, err
	}
	cert, err := tls.LoadX509KeyPair(os.Getenv("NEON_SQL_WAKE_PROXY_CERT_FILE"), os.Getenv("NEON_SQL_WAKE_PROXY_KEY_FILE"))
	if err != nil {
		return nil, errSQLWake
	}
	budget, err := sqlWakeBudget()
	if err != nil {
		return nil, err
	}
	broker, err := sqlWakeClient(budget)
	if err != nil {
		return nil, err
	}
	secure := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	service, err := adapter.NewSQLWakeListener(config, kube, logger, adapter.Credential{File: os.Getenv("NEON_SQL_WAKE_PROXY_TOKEN_FILE")}, broker)
	if err != nil {
		return nil, err
	}
	return sqlWakeListener(addr, service, secure, budget), nil
}
