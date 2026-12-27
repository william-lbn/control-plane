package control

import (
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// The installer derives the identity from the selected release. A request
// path, a published NodePort or another Service must never select the target.
var gatewayServiceLabel = regexp.MustCompile("^[a-z]([-a-z0-9]*[a-z0-9])?$")

func validGatewayService(name string) bool {
	return len(name) <= 63 && gatewayServiceLabel.MatchString(name)
}

func gatewayOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.Opaque != "" || strings.HasSuffix(u.Host, ":") || raw != "https://"+u.Host {
		return "", errors.New("a bound compute gateway HTTPS origin is required")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return "", errors.New("invalid compute gateway port")
		}
	}
	return raw, nil
}

// This endpoint checks the Service binding, not the readiness of its backends.
// Depending on our own ready endpoints here would deadlock a fresh install.
func matchesGatewayService(svc map[string]any, name, namespace string) bool {
	meta, _ := svc["metadata"].(map[string]any)
	spec, _ := svc["spec"].(map[string]any)
	selector, _ := spec["selector"].(map[string]any)
	uid, _ := meta["uid"].(string)
	return validGatewayService(name) && namespace != "" && uid != "" &&
		meta["deletionTimestamp"] == nil && meta["name"] == name && meta["namespace"] == namespace &&
		len(selector) == 2 && selector["app.kubernetes.io/component"] == "compute-management-gateway" &&
		selector["app.kubernetes.io/instance"] == name
}
