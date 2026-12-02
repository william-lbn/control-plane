package control

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestPrivateObjectStorageTrust(t *testing.T) {
	s := httptest.NewTLSServer(http.NotFoundHandler())
	defer s.Close()
	leaf := s.Certificate()
	ca := filepath.Join(t.TempDir(), "roots.pem")
	write := func(b []byte) {
		t.Helper()
		if err := os.WriteFile(ca, b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw}))
	cfg, err := storageClientTLS(ca)
	if err != nil || cfg.MinVersion < tls.VersionTLS12 || cfg.InsecureSkipVerify {
		t.Fatalf("invalid site TLS configuration: %v", err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: cfg.RootCAs, DNSName: "example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: cfg.RootCAs, DNSName: "unrelated-site.example"}); err == nil {
		t.Fatal("accepted another service identity")
	}
	write([]byte("not a CA"))
	if _, err := storageClientTLS(ca); err == nil {
		t.Fatal("invalid private trust root was accepted")
	}
	t.Setenv("NEON_STORAGE_LISTENER_TLS_DIR", t.TempDir())
	if err := serveStorageData(&http.Server{Addr: "127.0.0.1:0"}); err == nil {
		t.Fatal("listener accepted absent private certificate")
	}
}
