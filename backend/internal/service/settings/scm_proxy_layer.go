package settings

import (
	"os"
	"strings"
)

// ScmProxyEnvVars are the proxy environment variables Go's ProxyFromEnvironment
// consults, in both spellings. Go does not honor ALL_PROXY (that is curl
// semantics), so it must not count toward the layer: reporting "env" while the
// daemon dials directly would be a lie. Any non-empty value here means the
// environment layer of the SCM proxy resolution chain is live.
var ScmProxyEnvVars = []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"}

// ScmProxyActiveLayer reports which layer currently carries the daemon's SCM
// traffic: the explicit setting, the process environment (ProxyFromEnvironment),
// or a direct connection. Per-host NO_PROXY carving is not tracked: the value
// names the configured source, not a per-host routing decision.
//
// Shared by the settings API response, the daemon's startup log, and the
// SCM_UNAVAILABLE error message (#411): during a degraded proxy window the
// user must be able to tell which layer is failing without inspecting the
// daemon process environment.
func ScmProxyActiveLayer(setting string) string {
	if strings.TrimSpace(setting) != "" {
		return "setting"
	}
	for _, key := range ScmProxyEnvVars {
		if os.Getenv(key) != "" {
			return "env"
		}
	}
	return "direct"
}
