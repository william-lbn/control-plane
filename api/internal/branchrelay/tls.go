// Package branchrelay configures the private TLS hop between the public API
// and a branch service. The release supplies separate server and client CAs.
package branchrelay

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const ClientDir = "/run/branch-relay-client"
const ServerDir = "/run/branch-relay-server"

func config(dir, caFile, peer string, client bool) (*tls.Config, error) {
	ca, err := os.ReadFile(filepath.Join(dir, caFile))
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if peer == "" || !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("branch relay requires a peer name and trusted CA")
	}
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
	if err != nil {
		return nil, err
	}
	c := &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair},
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.VerifiedChains) == 0 || len(state.PeerCertificates) == 0 {
				return errors.New("branch relay peer chain unavailable")
			}
			names := state.PeerCertificates[0].DNSNames
			if len(names) != 1 || names[0] != peer {
				return errors.New("branch relay peer must have the exact assigned DNS identity")
			}
			return nil
		}}
	if client {
		c.RootCAs, c.ServerName = roots, peer
	} else {
		c.ClientCAs, c.ClientAuth = roots, tls.RequireAndVerifyClientCert
	}
	return c, nil
}

func ClientTLS(dir, serverDNS string) (*tls.Config, error) {
	return config(dir, "ca.crt", serverDNS, true)
}
func ServerTLS(dir, clientDNS string) (*tls.Config, error) {
	return config(dir, "client-ca.crt", clientDNS, false)
}

// ReloadingServerTLS uses the independent site trust roots and the exact
// branch Service name. Kubelet replaces ..data atomically for both key files.
func ReloadingServerTLS(dir, clientDNS, serverDNS string) (*tls.Config, error) {
	c, err := ServerTLS(dir, clientDNS)
	if err != nil {
		return nil, err
	}
	serverCA, err := os.ReadFile(filepath.Join(dir, "server-ca.crt"))
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if serverDNS == "" || !roots.AppendCertsFromPEM(serverCA) {
		return nil, errors.New("managed relay requires its exact DNS identity and server CA")
	}
	load := func(version string) (*tls.Certificate, error) {
		pair, err := tls.LoadX509KeyPair(filepath.Join(dir, version, "tls.crt"), filepath.Join(dir, version, "tls.key"))
		if err != nil {
			return nil, err
		}
		leaf, err := x509.ParseCertificate(pair.Certificate[0])
		if err != nil {
			return nil, err
		}
		if len(leaf.DNSNames) != 1 || leaf.DNSNames[0] != serverDNS || len(leaf.IPAddresses)+len(leaf.EmailAddresses)+len(leaf.URIs) != 0 {
			return nil, errors.New("managed relay certificate has a different branch identity")
		}
		if _, err := leaf.Verify(x509.VerifyOptions{DNSName: serverDNS, Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
			return nil, err
		}
		pair.Leaf = leaf
		return &pair, nil
	}
	snapshot := func() (string, error) {
		version, err := os.Readlink(filepath.Join(dir, "..data"))
		if err != nil {
			return "", err
		}
		if version == "." || version == ".." || filepath.Base(version) != version {
			return "", errors.New("invalid relay Secret projection")
		}
		return version, nil
	}
	version, err := snapshot()
	if err != nil {
		return nil, err
	}
	pair, err := load(version)
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	var lastRejected string
	c.Certificates = nil
	c.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		mu.Lock()
		defer mu.Unlock()
		if current, err := snapshot(); err == nil && current != version && current != lastRejected {
			if renewed, err := load(current); err == nil {
				pair, version, lastRejected = renewed, current, ""
			} else {
				lastRejected = current
			}
		}
		if !time.Now().Before(pair.Leaf.NotAfter) {
			return nil, errors.New("the last trusted relay certificate expired")
		}
		return pair, nil
	}
	return c, nil
}
