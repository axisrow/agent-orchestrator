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
	const hostID = "h_11111111-1111-1111-1111-111111111111"
	catalog, err := sshcatalog.Open(dir, func(context.Context, sshcatalog.Target, string) (sshcatalog.Identity, error) {
		return sshcatalog.Identity{HostID: hostID, APIVersion: 1}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Register(context.Background(), sshcatalog.Target{Host: "127.0.0.1", Port: 17843, User: "fixture"}, "fixture"); err != nil {
		t.Fatal(err)
	}
	router := newTestRouter(config.Config{DataDir: dir, AllowedOrigins: []string{"app://renderer"}}, discardLogger(), nil)
	srv := httptest.NewServer(router)
	defer srv.Close()
	script, err := filepath.Abs("../../../frontend/scripts/ssh-catalog.integration.cjs")
	if err != nil {
		t.Fatal(err)
	}
	args := []string{script}
	if runtime.GOOS == "linux" {
		args = append([]string{"--no-sandbox", "--disable-gpu"}, args...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = append(os.Environ(), "AO_SSH_CATALOG_URL="+srv.URL, "AO_SSH_CATALOG_DATA="+t.TempDir(), "ELECTRON_RUN_AS_NODE=")
	output, err := cmd.CombinedOutput()
	t.Logf("Electron: %s", output)
	if err != nil || !strings.Contains(string(output), "AO_SSH_CATALOG_RESULT:0") {
		t.Fatalf("Desktop catalog integration failed: %v", err)
	}
	reopened, err := sshcatalog.Open(dir, func(context.Context, sshcatalog.Target, string) (sshcatalog.Identity, error) {
		return sshcatalog.Identity{}, sshcatalog.ErrUnverified
	})
	if err != nil || len(reopened.List()) != 0 {
		t.Fatal("native removal not persisted")
	}
}
