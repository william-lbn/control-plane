package branchrelay

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type issuer struct {
	cert *x509.Certificate
	key  ed25519.PrivateKey
	pem  []byte
}

func newIssuer(t *testing.T, name string) issuer {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	return issuer{ca, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

func (i issuer) credentials(t *testing.T, names []string, usage x509.ExtKeyUsage, caFile string, ca []byte) string {
	t.Helper()
	pub, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: names, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{usage}, KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, cert, i.cert, pub, i.key)
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, data := range map[string][]byte{"tls.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), "tls.key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), caFile: ca} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestBranchRelayPeerIdentity(t *testing.T) {
	const serverDNS = "neon-da-0123456789abcdef.neon.svc.cluster.local"
	const clientDNS = "control-api.neon.svc.cluster.local"
	serverCA, clientCA := newIssuer(t, "branch servers"), newIssuer(t, "API clients")
	for _, tc := range []struct {
		name   string
		names  []string
		client string
		trust  bool
		pass   bool
	}{
		{"assigned", []string{serverDNS}, clientDNS, true, true},
		{"other-branch", []string{"neon-da-2222222222222222.neon.svc.cluster.local"}, clientDNS, true, false},
		{"shared-wildcard", []string{"*.neon.svc.cluster.local"}, clientDNS, true, false},
		{"additional-branch", []string{serverDNS, "other.neon.svc.cluster.local"}, clientDNS, true, false},
		{"other-client", []string{serverDNS}, "control-api.other.svc.cluster.local", true, false},
		{"untrusted-server", []string{serverDNS}, clientDNS, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ca := serverCA.pem
			if !tc.trust {
				ca = clientCA.pem
			}
			clientDir := clientCA.credentials(t, []string{tc.client}, x509.ExtKeyUsageClientAuth, "ca.crt", ca)
			serverDir := serverCA.credentials(t, tc.names, x509.ExtKeyUsageServerAuth, "client-ca.crt", clientCA.pem)
			clientTLS, err := ClientTLS(clientDir, serverDNS)
			if err != nil {
				t.Fatal(err)
			}
			serverTLS, err := ServerTLS(serverDir, clientDNS)
			if err != nil {
				t.Fatal(err)
			}
			stub := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
			stub.TLS = serverTLS
			stub.StartTLS()
			defer stub.Close()
			client := http.Client{Transport: &http.Transport{TLSClientConfig: clientTLS}, Timeout: 2 * time.Second}
			defer client.CloseIdleConnections()
			res, err := client.Get(stub.URL)
			if err == nil {
				defer res.Body.Close()
			}
			if (err == nil) != tc.pass {
				t.Fatalf("Expected successful verified handshake = %v, got %v", tc.pass, err)
			}
		})
	}
}

func TestManagedRelayReloadsOnlyTrustedSameBranchLeaf(t *testing.T) {
	const serverDNS = "neon-da-0123456789abcdef.neon.svc.db.internal"
	const clientDNS = "control-api.neon.svc.db.internal"
	authority, peers := newIssuer(t, "branch-server"), newIssuer(t, "api-client")
	clientDir := peers.credentials(t, []string{clientDNS}, x509.ExtKeyUsageClientAuth, "ca.crt", authority.pem)
	projection := t.TempDir()
	copy := func(target, source string) {
		t.Helper()
		raw, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, entry := range []struct{ version, dns string }{
		{"old", serverDNS}, {"wrong", "neon-da-1111111111111111.neon.svc.db.internal"}, {"renewed", serverDNS},
	} {
		source := authority.credentials(t, []string{entry.dns}, x509.ExtKeyUsageServerAuth, "client-ca.crt", peers.pem)
		target := filepath.Join(projection, entry.version)
		if err := os.Mkdir(target, 0700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"tls.crt", "tls.key"} {
			copy(filepath.Join(target, name), filepath.Join(source, name))
		}
	}
	rotate := func(to string) {
		t.Helper()
		source := filepath.Join(projection, ".next")
		if err := os.Symlink(to, source); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(source, filepath.Join(projection, "..data")); err != nil {
			t.Fatal(err)
		}
	}
	rotate("old")
	for _, name := range []string{"tls.crt", "tls.key"} {
		if err := os.Symlink(filepath.Join("..data", name), filepath.Join(projection, name)); err != nil {
			t.Fatal(err)
		}
	}
	for name, raw := range map[string][]byte{"client-ca.crt": peers.pem, "server-ca.crt": authority.pem} {
		if err := os.WriteFile(filepath.Join(projection, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	serverTLS, err := ReloadingServerTLS(projection, clientDNS, serverDNS)
	if err != nil {
		t.Fatal(err)
	}
	stub := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	stub.TLS = serverTLS
	stub.StartTLS()
	defer stub.Close()
	clientTLS, err := ClientTLS(clientDir, serverDNS)
	if err != nil {
		t.Fatal(err)
	}
	client := http.Client{Transport: &http.Transport{TLSClientConfig: clientTLS, DisableKeepAlives: true}, Timeout: 2 * time.Second}
	fingerprint := func() string {
		t.Helper()
		response, err := client.Get(stub.URL)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != 204 {
			t.Fatalf("status %d", response.StatusCode)
		}
		return string(response.TLS.PeerCertificates[0].Raw)
	}
	before := fingerprint()
	rotate("wrong")
	if got := fingerprint(); got != before {
		t.Fatal("accepted a different branch identity")
	}
	rotate("renewed")
	if got := fingerprint(); got == before {
		t.Fatal("trusted renewed key and leaf were not loaded")
	}
}
