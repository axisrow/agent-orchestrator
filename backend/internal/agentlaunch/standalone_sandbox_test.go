package agentlaunch

import (
	"strings"
	"testing"
)

func TestStandaloneSandboxHostSupport(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		for _, mode := range []string{"", "bwrap", "sandbox-exec", "none"} {
			err := standaloneSandboxConfig("darwin", arch, mode)
			if err == nil || !strings.Contains(err.Error(), "macOS") || !strings.Contains(err.Error(), "connected HTTPS host") {
				t.Fatalf("darwin/%s mode=%q: missing safe alternative: %v", arch, mode, err)
			}
		}
	}
	if err := standaloneSandboxConfig("linux", "amd64", "bwrap"); err != nil {
		t.Fatal(err)
	}
	if standaloneSandboxConfig("linux", "arm64", "bwrap") == nil || standaloneSandboxConfig("linux", "amd64", "") == nil {
		t.Fatal("unsupported host or missing isolation configured as available")
	}
}
