package agentlaunch

import (
	"maps"
	"os"
	"testing"
)

func TestCodexProxyScopedToNewChild(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://parent.test:80")
	original := map[string]string{"HTTPS_PROXY": "http://project.test:3128", "NO_PROXY": "*", "other": "kept"}
	var source CodexProxy
	var value string
	for _, p := range []CodexProxy{source, func() string { return value }} {
		child := maps.Clone(original)
		p.Apply(child)
		if !maps.Equal(child, original) {
			t.Fatal("disabled preference changed child")
		}
	}
	value = "socks5h://127.0.0.1:1080"
	source = func() string { return value }
	child := maps.Clone(original)
	source.Apply(child)
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"} {
		if child[key] != value {
			t.Errorf("%s missing", key)
		}
	}
	if child["NO_PROXY"] != "localhost,127.0.0.1,::1" || child["no_proxy"] != child["NO_PROXY"] || child["other"] != "kept" {
		t.Fatal("bad override")
	}
	value = ""
	next := maps.Clone(original)
	source.Apply(next)
	if !maps.Equal(next, original) || child["HTTPS_PROXY"] == "" || os.Getenv("HTTP_PROXY") != "http://parent.test:80" {
		t.Fatal("proxy leaked across launches")
	}
}
