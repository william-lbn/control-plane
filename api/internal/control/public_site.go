package control

import "k8s.io/apimachinery/pkg/util/validation"

// publicSiteLabel is presentation metadata only. In particular, a runtime
// region (even a unique one) cannot identify a managed deployment.
func publicSiteLabel(configured string, managed bool, runtimes []postgresRuntimeOption) (string, string) {
	if configured != "" {
		if len(validation.IsDNS1123Label(configured)) == 0 {
			return configured, "site_name"
		}
		return "", "unconfigured"
	}
	// Keep the original PG16 response for clients of the legacy provisioner.
	if !managed && len(runtimes) == 1 && runtimes[0].PostgresVersion == 16 && runtimes[0].RegionID != "" {
		return runtimes[0].RegionID, "legacy_region"
	}
	return "", "unconfigured"
}
