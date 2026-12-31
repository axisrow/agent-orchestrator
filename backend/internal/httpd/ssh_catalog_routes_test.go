package httpd

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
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
