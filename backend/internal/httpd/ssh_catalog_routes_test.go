package httpd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/sshcatalog"
)

func TestSSHCatalogMountAndLANBlock(t *testing.T) {
	r := chi.NewRouter()
	mountSSHCatalog(r, t.TempDir())
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:3001/internal/ssh-catalog/hosts", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"hosts":[]`) {
		t.Fatalf("catalog mount response %d: %s", w.Code, w.Body.String())
	}
	for _, path := range []string{"hosts", "register", "refresh", "snapshot", "remove"} {
		if !isLANControlBlockedPath("/internal/ssh-catalog/" + path) {
			t.Fatalf("LAN exposed catalog %s", path)
		}
	}
}

// Exercise the real Go router, persisted catalog and production Desktop client
// inside Electron. No external SSH target or agent is used.
func TestSSHCatalogDesktopElectron(t *testing.T) {
	binary := os.Getenv("AO_BOUNDARY_ELECTRON")
	if binary == "" {
		t.Skip("set AO_BOUNDARY_ELECTRON to the installed Electron executable")
	}
	dir := t.TempDir()
	// Keep the isolated Electron userData/sessionData paths across both process restarts.
	profileDir := t.TempDir()
	const linuxID = "h_11111111-1111-1111-1111-111111111111"
	const windowsID = "h_22222222-2222-2222-2222-222222222222"
	linux := sshcatalog.Target{Host: "linux.example.invalid", Port: 2222, User: "fixture", Profile: "pilot"}
	windows := sshcatalog.Target{Host: "windows.example.invalid", Port: 22, User: "fixture", Profile: "windows-pilot"}
	// This is the only synthetic boundary. Real client, HTTP security, route,
	// catalog validation and persistence run unchanged without remote SSH.
	verify := func(_ context.Context, target sshcatalog.Target, _ string) (sshcatalog.Identity, error) {
		switch target {
		case linux:
			return sshcatalog.Identity{HostID: linuxID, APIVersion: 1}, nil
		case windows:
			return sshcatalog.Identity{HostID: windowsID, APIVersion: 1}, nil
		default:
			return sshcatalog.Identity{}, sshcatalog.ErrUnverified
		}
	}
	script, err := filepath.Abs("../../../frontend/scripts/ssh-catalog.integration.cjs")
	if err != nil {
		t.Fatal(err)
	}
	run := func(phase string) {
		t.Helper()
		catalog, err := sshcatalog.Open(dir, verify)
		if err != nil {
			t.Fatal(err)
		}
		router := newTestRouter(config.Config{AllowedOrigins: []string{"app://renderer"}}, discardLogger(), nil)
		mountSSHCatalogHandler(router, sshcatalog.Handler(catalog))
		srv := httptest.NewServer(router)
		defer srv.Close()
		args := []string{script}
		if runtime.GOOS == "linux" {
			args = append([]string{"--no-sandbox", "--disable-gpu"}, args...)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, args...)
		cmd.Env = append(os.Environ(), "AO_SSH_CATALOG_URL="+srv.URL, "AO_SSH_CATALOG_DATA="+profileDir, "AO_SSH_CATALOG_PHASE="+phase, "ELECTRON_RUN_AS_NODE=")
		output, err := cmd.CombinedOutput()
		t.Logf("Electron %s: %s", phase, output)
		if err != nil || !strings.Contains(string(output), "AO_SSH_CATALOG_RESULT:0") {
			t.Fatalf("Desktop catalog %s integration failed: %v", phase, err)
		}
	}
	run("register")
	run("reopen")
	run("reopen-forget")
	reopened, err := sshcatalog.Open(dir, verify)
	if err != nil {
		t.Fatal(err)
	}
	entries := reopened.List()
	if len(entries) != 1 || entries[0].HostID != windowsID || entries[0].Target != windows || entries[0].Label != "Windows fixture" {
		t.Fatalf("native removal/reopen did not preserve the other verified host: %+v", entries)
	}
}
