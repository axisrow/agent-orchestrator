package envfilter

import (
	"os"
	"strings"
)

// StandaloneRunID marks the independent reviewer, which receives an immutable
// comparison from AO. Only the daemon needs SCM access for this operation.
const StandaloneRunID = "AO_REVIEW_STANDALONE_RUN_ID"

// IsSCMSource covers token overrides, gh configuration, Git's indexed config
// (including HTTP headers), helpers and forwarded SSH agents. Match Windows'
// case-insensitive environment on every platform.
func IsSCMSource(key string) bool {
	key = strings.ToUpper(key)
	switch key {
	case "BASH_ENV", "ENV", "NETRC", "COPILOT_GITHUB_TOKEN":
		return true
	}
	for _, prefix := range []string{"AO_GITHUB_", "AO_GITLAB_", "GH_", "GITHUB_", "GITLAB_", "GLAB_", "GIT_", "GCM_", "SSH_", "ACTIONS_"} {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// WithoutSCMCredentials applies after all overlays. An absent GH_CONFIG_DIR
// or GIT_CONFIG_GLOBAL would re-enable the account's stored login and helpers.
// GIT_DIR also stops discovery of a surrounding checkout's local helpers.
// Keep the real HOME and the harness's model credentials. This controls normal
// credential discovery, not file or process access by another same-uid process.
func WithoutSCMCredentials(env []string) []string {
	out := make([]string, 0, len(env)+6)
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if !IsSCMSource(key) {
			out = append(out, entry)
		}
	}
	return append(out, "GH_CONFIG_DIR="+os.DevNull, "GH_PROMPT_DISABLED=1",
		"GIT_DIR="+os.DevNull, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
}
