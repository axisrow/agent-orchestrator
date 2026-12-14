package agentlaunch

// CodexProxy reads the daemon's current preference for a new Codex child.
// A nil source or an empty preference preserves the entire launch environment.
type CodexProxy func() string

// Apply runs after the project and harness environment have been merged.
// Restrict inherited bypass lists to local IPC when a proxy is explicitly set.
func (source CodexProxy) Apply(env map[string]string) {
	if source == nil {
		return
	}
	proxy := source()
	if proxy == "" {
		return
	}
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		env[key] = proxy
	}
	const local = "localhost,127.0.0.1,::1"
	env["NO_PROXY"], env["no_proxy"] = local, local
}
