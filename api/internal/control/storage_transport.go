package control

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"os"
	"path/filepath"
)

// The product bucket has its own CA. It must not change trust for OIDC or other external clients.
func storageClientTLS(filename string) (*tls.Config, error) {
	roots := x509.NewCertPool()
	pem, err := os.ReadFile(filename)
	if err != nil || !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("invalid private object storage CA")
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}, nil
}

func serveStorageData(server *http.Server) error {
	dir := os.Getenv("NEON_STORAGE_LISTENER_TLS_DIR")
	if dir == "" {
		return server.ListenAndServe()
	}
	server.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	return server.ListenAndServeTLS(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
}
