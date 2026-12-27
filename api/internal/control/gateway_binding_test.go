package control

import (
	"strings"
	"testing"
)

func TestGatewayServiceBinding(t *testing.T) {
	for _, name := range []string{"", "1gateway", "gw-", "g.w", "G", "../services", strings.Repeat("x", 64)} {
		if validGatewayService(name) {
			t.Fatalf("accepted invalid gateway name %q", name)
		}
	}
	for _, name := range []string{"g", "edge-blue", strings.Repeat("x", 63)} {
		ns := "site-alternate"
		t.Run(name, func(t *testing.T) {
			for key, mutate := range map[string]func(map[string]any, map[string]any){
				"valid":           nil,
				"missing-uid":     func(m, s map[string]any) { delete(m, "uid") },
				"terminating":     func(m, s map[string]any) { m["deletionTimestamp"] = "set" },
				"other-release":   func(m, s map[string]any) { m["name"] = "other" },
				"other-namespace": func(m, s map[string]any) { m["namespace"] = "other" },
				"other-component": func(m, s map[string]any) { s["app.kubernetes.io/component"] = "api" },
				"other-instance":  func(m, s map[string]any) { s["app.kubernetes.io/instance"] = "other" },
				"overbroad":       func(m, s map[string]any) { delete(s, "app.kubernetes.io/instance") },
				"extra":           func(m, s map[string]any) { s["extra"] = "unmatched" },
			} {
				meta := map[string]any{"name": name, "namespace": ns, "uid": "original"}
				selector := map[string]any{"app.kubernetes.io/instance": name, "app.kubernetes.io/component": "compute-management-gateway"}
				if mutate != nil {
					mutate(meta, selector)
				}
				svc := map[string]any{"metadata": meta, "spec": map[string]any{"selector": selector}}
				if matchesGatewayService(svc, name, ns) != (mutate == nil) {
					t.Errorf("incorrect decision for %s", key)
				}
			}
		})
	}
}

func TestGatewayExplicitOrigin(t *testing.T) {
	for _, raw := range []string{"", "http://gw", "https://", "https://user@gw", "https://gw/path", "https://gw?x", "https://gw#x", "https://gw:port", "https://gw:", "https://gw:0", "https://gw:65536"} {
		if _, err := gatewayOrigin(raw); err == nil {
			t.Fatalf("accepted invalid origin %q", raw)
		}
	}
	for _, raw := range []string{"https://gw-a.site.svc:8443", "https://edge.example", "https://[::1]:9443"} {
		if got, err := gatewayOrigin(raw); err != nil || got != raw {
			t.Fatalf("unexpected bound origin %q", raw)
		}
	}
}
