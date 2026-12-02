// Package branchrelay configures the private TLS hop between the public API
// and a branch service. The release supplies separate server and client CAs.
package branchrelay

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"os"
	"path/filepath"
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
