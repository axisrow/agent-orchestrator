package harnessendpoint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

const agent = "claude-code"
const fixtureKey = "synthetic-" + "profile-fixture"

func fixture() Input {
	n := 1000000
	return Input{Profile: Profile{BaseURL: "https://provider.invalid/api/anthropic", AuthStyle: AuthBearer, Model: "glm-5.4", Models: []string{"glm-5.3-flash", "glm-5.4"}, Haiku: "glm-5.3-flash", Sonnet: "glm-5.3-flash", Opus: "glm-5.3-flash", Subagent: "glm-5.3-flash", MaxContextTokens: &n, AutoCompactWindow: &n, Effort: "max"}, APIKey: fixtureKey}
}

func TestProfileCommitRestartAndRollback(t *testing.T) {
	keyring.MockInit()
	dir := t.TempDir()
	s := ForDataDir(dir, "host-a")
	ctx := t.Context()
	got, err := s.Save(ctx, agent, fixture())
	if err != nil || !got.Configured || !got.HasAPIKey || got.Model != "glm-5.4" {
		t.Fatal("save failed", err)
	}
	before, err := os.ReadFile(s.path(agent))
	public, _ := json.Marshal(got)
	if err != nil || bytes.Contains(before, []byte(fixtureKey)) || bytes.Contains(public, []byte(fixtureKey)) || bytes.Contains(public, []byte("credentialId")) {
		t.Fatal("credential persisted or returned")
	}
	if _, err := ForDataDir(dir, "host-b").Status(agent); !errors.Is(err, ErrUnavailable) {
		t.Fatal("accepted foreign manifest")
	}
	if _, err := s.Save(ctx, "codex", fixture()); !errors.Is(err, ErrUnsupported) {
		t.Fatal("accepted unsupported harness")
	}
	s = ForDataDir(dir, "host-a")
	after, err := s.Status(agent)
	if err != nil || !reflect.DeepEqual(got, after) {
		t.Fatal("restart changed profile")
	}
	assertLaunch := func() {
		t.Helper()
		env, err := s.Env(ctx, agent, "", "")
		if err != nil || env["ANTHROPIC_AUTH_TOKEN"] != fixtureKey || env["ANTHROPIC_API_KEY"] != "" || env["ANTHROPIC_MODEL"] != "glm-5.4" || env["ANTHROPIC_BASE_URL"] != got.BaseURL || env["CLAUDE_CODE_MAX_CONTEXT_TOKENS"] != "1000000" || env["CLAUDE_CODE_AUTO_COMPACT_WINDOW"] != "1000000" || env["CLAUDE_CODE_EFFORT_LEVEL"] != "max" {
			t.Fatal("wrong effective endpoint")
		}
		for _, k := range []string{"ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL", "CLAUDE_CODE_SUBAGENT_MODEL"} {
			if env[k] != "glm-5.3-flash" {
				t.Fatal(k)
			}
		}
		for _, k := range []string{"CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "ANTHROPIC_API_KEY", "ANTHROPIC_CUSTOM_HEADERS"} {
			if val, ok := env[k]; !ok || val != "" {
				t.Fatal(k)
			}
		}
	}
	assertLaunch()
	if _, err := s.Env(ctx, agent, "unknown", ""); err == nil {
		t.Fatal("unsupported launch model")
	}
	env, err := s.Env(ctx, agent, "glm-5.3-flash", "low")
	if err != nil || env["ANTHROPIC_MODEL"] != "glm-5.3-flash" || env["CLAUDE_CODE_EFFORT_LEVEL"] != "low" {
		t.Fatal("explicit selection did not win")
	}
	for _, change := range []string{"origin", "port", "style", "model", "tier", "effort", "compact", "context", "catalog", "secret", "http", "userinfo", "query", "alias", "suffix", "control", "vault", "verify", "publish"} {
		t.Run(change, func(t *testing.T) {
			s := ForDataDir(dir, "host-a")
			next := fixture()
			next.APIKey = "second-" + fixtureKey
			next.Effort = "low"
			n := -1
			switch change {
			case "origin":
				next.BaseURL = "https://elsewhere.invalid"
				next.APIKey = ""
			case "port":
				next.BaseURL = "https://provider.invalid:4433"
				next.APIKey = ""
			case "style":
				next.AuthStyle = "auto"
			case "model":
				next.Model = "unlisted"
			case "tier":
				next.Sonnet = "unlisted"
			case "effort":
				next.Effort = "fast"
			case "compact":
				next.AutoCompactWindow = &n
			case "context":
				next.MaxContextTokens = &n
			case "catalog":
				next.Model = ""
				next.Models = nil
			case "secret":
				next.Models = append(next.Models, next.APIKey)
			case "http":
				next.BaseURL = "http://provider.invalid"
			case "userinfo":
				next.BaseURL = "https://user:pass@provider.invalid"
			case "query":
				next.BaseURL += "?auth=oops"
			case "alias":
				next.Models = append(next.Models, "opus")
			case "suffix":
				n = 200000
				next.MaxContextTokens = &n
				next.AutoCompactWindow = nil
				next.Models = append(next.Models, "custom[1m]")
			case "control":
				next.APIKey += "\n"
			case "vault":
				s.set = func(string, string, string) error { return errors.New(next.APIKey) }
			case "verify":
				s.get = func(string, string) (string, error) { return "", errors.New(next.APIKey) }
			case "publish":
				s.publish = func(string, []byte) error { return errors.New(next.APIKey) }
			}
			if _, err := s.Save(ctx, agent, next); err == nil || strings.Contains(err.Error(), next.APIKey) && next.APIKey != "" {
				t.Fatal("invalid update accepted or key leaked")
			}
			data, err := os.ReadFile(s.path(agent))
			if err != nil || !bytes.Equal(before, data) {
				t.Fatal("failed update changed manifest")
			}
			assertLaunch()
		})
	}
	next := fixture()
	next.APIKey = ""
	next.BaseURL = "https://PROVIDER.invalid:443/other"
	next.AuthStyle = AuthAPIKey
	next.MaxContextTokens = nil
	next.AutoCompactWindow = nil
	next.Effort = ""
	next.Subagent = ""
	if _, err := s.Save(ctx, agent, next); err != nil {
		t.Fatal(err)
	}
	env, err = s.Env(ctx, agent, "", "")
	if err != nil || env["ANTHROPIC_API_KEY"] != fixtureKey || env["ANTHROPIC_AUTH_TOKEN"] != "" || env["CLAUDE_CODE_MAX_CONTEXT_TOKENS"] != "" || env["CLAUDE_CODE_EFFORT_LEVEL"] != "" || env["CLAUDE_CODE_SUBAGENT_MODEL"] != "" {
		t.Fatal("same-origin update leaked stale values")
	}
	if _, err := s.Delete(agent); err != nil {
		t.Fatal(err)
	}
	if env, err := s.Env(ctx, agent, "", ""); err != nil || env != nil {
		t.Fatal("native launch retained endpoint")
	}
}

func TestCredentialStorageModes(t *testing.T) {
	keyring.MockInit()
	ctx := t.Context()

	// A headless host: the OS vault refuses every write. Only the keychain
	// mode needs it; the session mode saves and launches without the vault.
	dir := t.TempDir()
	s := ForDataDir(dir, "host-a")
	s.set = func(string, string, string) error { return errors.New("Secret Service unavailable") }
	if _, err := s.Save(ctx, agent, fixture()); !errors.Is(err, ErrCredential) {
		t.Fatal("keychain save ignored the broken vault")
	}
	if _, err := s.Status(agent); err != nil {
		t.Fatal(err)
	}
	session := fixture()
	session.StorageMode = CredentialModeSession
	saved, err := s.Save(ctx, agent, session)
	if err != nil {
		t.Fatal(err)
	}
	if saved.CredentialMode != CredentialModeSession || !saved.CredentialHeld {
		t.Fatal("session save did not hold the key")
	}
	if public, err := json.Marshal(saved); err != nil || bytes.Contains(public, []byte(fixtureKey)) {
		t.Fatal("status exposed the key")
	}
	if manifest, err := os.ReadFile(s.path(agent)); err != nil || bytes.Contains(manifest, []byte(fixtureKey)) || bytes.Contains(manifest, []byte("credentialId\":\"\"")) {
		t.Fatal("session manifest persisted the key")
	}
	env, err := s.Env(ctx, agent, "", "")
	if err != nil || env["ANTHROPIC_AUTH_TOKEN"] != fixtureKey || env["ANTHROPIC_API_KEY"] != "" {
		t.Fatal("session launch failed")
	}

	// A restarted daemon keeps the public profile but not the key, and the
	// re-entered key re-arms the same profile.
	restarted := ForDataDir(dir, "host-a")
	status, err := restarted.Status(agent)
	if err != nil || !status.Configured || !status.HasAPIKey || status.CredentialHeld {
		t.Fatal("restart lost the profile or fabricated the key")
	}
	if _, err := restarted.Env(ctx, agent, "", ""); !errors.Is(err, ErrCredentialMissing) {
		t.Fatal("launch without the session key did not refuse")
	}
	in := fixture()
	in.StorageMode = CredentialModeSession
	in.APIKey = ""
	if _, err := restarted.Save(ctx, agent, in); err == nil {
		t.Fatal("re-arm without the key succeeded")
	}
	if _, err := restarted.Save(ctx, agent, session); err != nil {
		t.Fatal(err)
	}
	if env, err := restarted.Env(ctx, agent, "", ""); err != nil || env["ANTHROPIC_AUTH_TOKEN"] != fixtureKey {
		t.Fatal("re-entered key did not re-arm the profile")
	}

	// Switching the storage mode requires the key again; the keychain profile
	// then launches from the vault and retires the memory entry.
	switched := fixture()
	switched.StorageMode = CredentialModeKeychain
	switched.APIKey = ""
	if _, err := restarted.Save(ctx, agent, switched); err == nil {
		t.Fatal("mode switch reused the old key")
	}
	switched.APIKey = fixtureKey
	if _, err := restarted.Save(ctx, agent, switched); err != nil {
		t.Fatal(err)
	}
	if env, err := restarted.Env(ctx, agent, "", ""); err != nil || env["ANTHROPIC_AUTH_TOKEN"] != fixtureKey {
		t.Fatal("keychain switch failed")
	}
	if _, err := restarted.Delete(agent); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Env(ctx, agent, "", ""); err != nil {
		t.Fatal("keychain launch survived deletion")
	}

	// The hostEnv mode stores no key at all: the harness reads one from this
	// host's environment, so AO blanks competing switches but leaves the key
	// variables untouched.
	host := ForDataDir(t.TempDir(), "host-a")
	hostEnv := fixture()
	hostEnv.StorageMode = CredentialModeHostEnv
	if _, err := host.Save(ctx, agent, hostEnv); err == nil {
		t.Fatal("hostEnv save accepted a key")
	}
	hostEnv.APIKey = ""
	saved, err = host.Save(ctx, agent, hostEnv)
	if err != nil || saved.HasAPIKey || saved.CredentialHeld || saved.CredentialMode != CredentialModeHostEnv {
		t.Fatal("hostEnv save stored a key or wrong metadata")
	}
	if manifest, err := os.ReadFile(host.path(agent)); err != nil || bytes.Contains(manifest, []byte(fixtureKey)) || bytes.Contains(manifest, []byte("credentialId")) {
		t.Fatal("hostEnv manifest persisted a key reference")
	}
	t.Setenv("ANTHROPIC_AUTH_TOKEN", fixtureKey)
	env, err = host.Env(ctx, agent, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if env["ANTHROPIC_BASE_URL"] == "" || env["CLAUDE_CODE_OAUTH_TOKEN"] != "" {
		t.Fatal("hostEnv launch lost the endpoint or kept a competing credential")
	}
	if _, ok := env["ANTHROPIC_AUTH_TOKEN"]; ok {
		t.Fatal("hostEnv launch set a key variable")
	}
	if _, err := host.ListModels(ctx, agent, hostEnv); err == nil {
		t.Fatal("hostEnv discovery used no key")
	}
	if _, err := host.Delete(agent); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(host.path(agent)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("hostEnv manifest survived deletion")
	}
}

// Regression: a session key is bound to its origin exactly like a vault item.
// Tampering with the non-secret manifest cannot redirect the key to another
// endpoint; the launch refuses and the empty-key reuse refuses.
func TestSessionKeyOriginBinding(t *testing.T) {
	keyring.MockInit()
	bound := ForDataDir(t.TempDir(), "host-a")
	session := fixture()
	session.StorageMode = CredentialModeSession
	if _, err := bound.Save(t.Context(), agent, session); err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile(bound.path(agent))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bound.path(agent), bytes.Replace(manifest, []byte("provider.invalid"), []byte("elsewhere.invalid"), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	if env, err := bound.Env(t.Context(), agent, "", ""); !errors.Is(err, ErrCredentialMissing) {
		t.Fatal("tampered manifest did not refuse the session key:", err, env)
	} else if env != nil {
		t.Fatal("refused launch returned an env overlay")
	}
	in := fixture()
	in.StorageMode = CredentialModeSession
	in.APIKey = ""
	if _, err := bound.Save(t.Context(), agent, in); err == nil {
		t.Fatal("tampered manifest reused the session key")
	}
	if _, err := bound.Status(agent); err != nil {
		t.Fatal(err)
	}
}

// Regression: a hostEnv record never touches the OS vault, not even to retire
// it, and a broken vault must not block any part of its lifecycle. Its launch
// keeps exactly one candidate key source: the variable the chosen auth style
// names; the competing key variable is blanked and the chosen one is left to
// the host's environment.
func TestHostEnvLifecycleNeverTouchesVault(t *testing.T) {
	keyring.MockInit()
	ctx := t.Context()
	broken := ForDataDir(t.TempDir(), "host-a")
	calls := 0
	broken.get = func(string, string) (string, error) { calls++; return "", errors.New("vault broken") }
	broken.set = func(string, string, string) error { calls++; return errors.New("vault broken") }
	broken.remove = func(string, string) error { calls++; return errors.New("vault broken") }
	noStore := fixture()
	noStore.StorageMode = CredentialModeHostEnv
	noStore.APIKey = ""
	if saved, err := broken.Save(ctx, agent, noStore); err != nil || saved.HasAPIKey || saved.CredentialHeld {
		t.Fatal("hostEnv save needed the vault:", err)
	}
	if _, err := broken.Status(agent); err != nil {
		t.Fatal(err)
	}
	if _, err := broken.ListModels(ctx, agent, noStore); err == nil {
		t.Fatal("hostEnv discovery without a key must refuse")
	}
	if _, err := broken.Delete(agent); err != nil {
		t.Fatal("hostEnv delete needed the vault:", err)
	}
	if calls != 0 {
		t.Fatal("hostEnv lifecycle touched the OS vault")
	}
	keyed := ForDataDir(t.TempDir(), "host-a")
	styleSwitch := fixture()
	styleSwitch.StorageMode = CredentialModeHostEnv
	styleSwitch.APIKey = ""
	styleSwitch.AuthStyle = AuthAPIKey
	if _, err := keyed.Save(ctx, agent, styleSwitch); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", fixtureKey)
	if env, err := keyed.Env(ctx, agent, "", ""); !errors.Is(err, ErrHostCredentialMissing) || env != nil {
		t.Fatal("launch without selected host credential must refuse")
	}
	t.Setenv("ANTHROPIC_API_KEY", fixtureKey)
	env, err := keyed.Env(ctx, agent, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := env["ANTHROPIC_API_KEY"]; ok {
		t.Fatal("hostEnv launch must leave the chosen key variable to the host")
	}
	if env["ANTHROPIC_AUTH_TOKEN"] != "" {
		t.Fatal("hostEnv launch left the competing key variable in place")
	}
}

// A draft using a different mode must not silently reuse the saved key.
type inertRoundTripper func(*http.Request) (*http.Response, error)

func (f inertRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestCatalogRequiresKeyAfterStorageModeChange(t *testing.T) {
	keyring.MockInit()
	s := ForDataDir(t.TempDir(), "host-a")
	in := fixture()
	in.StorageMode = CredentialModeSession
	if _, err := s.Save(t.Context(), agent, in); err != nil {
		t.Fatal(err)
	}
	in.APIKey = ""
	in.StorageMode = CredentialModeHostEnv
	s.client = &http.Client{Transport: inertRoundTripper(func(*http.Request) (*http.Response, error) {
		t.Fatal("catalog must not contact a transport without an explicitly re-entered credential")
		return nil, errors.New("unexpected request")
	})}
	if _, err := s.ListModels(t.Context(), agent, in); err == nil {
		t.Fatal("mode change must require an explicit credential")
	}
}

func TestModelDiscovery(t *testing.T) {
	keyring.MockInit()
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"ok", 200, `{"data":[{"id":"second"},{"id":"first"},{"id":"second"}]}`, nil},
		{"empty", 200, `{"data":[]}`, nil}, {"malformed", 200, `{}`, ErrListingFailed},
		{"echo", 200, `{"data":[{"id":"` + fixtureKey + `"}]}`, ErrListingFailed},
		{"missing", 404, fixtureKey, ErrNoModelListing}, {"method", 405, fixtureKey, ErrNoModelListing},
		{"denied", 401, fixtureKey, ErrKeyRejected}, {"forbidden", 403, fixtureKey, ErrListingForbidden},
		{"redirect", 307, fixtureKey, ErrListingFailed}, {"unavailable", 503, fixtureKey, ErrListingFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/models" || r.Method != http.MethodGet || r.Header.Get("x-api-key") != fixtureKey || r.Header.Get("Authorization") != "" {
					t.Error("wrong request or followed redirect")
				}
				if tc.status == 307 {
					w.Header().Set("Location", "/other")
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			s := ForDataDir(t.TempDir(), "one")
			in := fixture()
			in.BaseURL = server.URL
			in.AuthStyle = AuthAPIKey
			before, err := s.Save(t.Context(), agent, in)
			if err != nil {
				t.Fatal(err)
			}
			in.APIKey = ""
			ids, err := s.ListModels(t.Context(), agent, in)
			if !errors.Is(err, tc.want) || err != nil && strings.Contains(err.Error(), fixtureKey) {
				t.Fatal("incorrect catalog result")
			}
			if tc.name == "ok" && !slices.Equal(ids, []string{"second", "first"}) || tc.name == "empty" && (ids == nil || len(ids) != 0) {
				t.Fatal("unexpected listing")
			}
			after, err := s.Status(agent)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("discovery silently changed the profile")
			}
			in.BaseURL = "https://elsewhere.invalid"
			if _, err := s.ListModels(t.Context(), agent, in); err == nil {
				t.Fatal("reused a saved key across origins")
			}
		})
	}
	s := ForDataDir(t.TempDir(), "two")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.ListModels(ctx, agent, fixture()); !errors.Is(err, ErrListingFailed) {
		t.Fatal("interrupted discovery returned success")
	}
}

func TestHostDefaultConfigDirPrecedence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	ordinary := filepath.Join(home, ".claude")
	for _, tc := range []struct {
		name, pin string
		env       map[string]string
		want      bool
	}{
		{"native default", "", nil, true},
		{"explicit ordinary home", "", map[string]string{"HOME": home}, true},
		{"alternate home", "", map[string]string{"HOME": filepath.Join(home, "other")}, false},
		{"alternate user profile", "", map[string]string{"USERPROFILE": filepath.Join(home, "other")}, false},
		{"explicit ordinary directory", "", map[string]string{"CLAUDE_CONFIG_DIR": ordinary, "HOME": home}, true},
		{"alternate directory", "", map[string]string{"CLAUDE_CONFIG_DIR": filepath.Join(home, "account")}, false},
		{"bound account even at ordinary directory", "", map[string]string{"CLAUDE_CONFIG_DIR": ordinary, "CLAUDE_SECURESTORAGE_CONFIG_DIR": ordinary}, false},
		{"different effective home", "", map[string]string{"CLAUDE_CONFIG_DIR": ordinary, "HOME": filepath.Join(home, "other")}, false},
		{"different provider pin", "direct", map[string]string{"CLAUDE_CONFIG_DIR": ordinary}, false},
		{"explicit provider", "", map[string]string{"CLAUDE_CONFIG_DIR": ordinary, "ANTHROPIC_BASE_URL": "https://fixture.invalid"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := UsesHostDefault(tc.pin, "fixture", nil, tc.env); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// Test-only registry entries exercise the pure protocol foundation without
// exposing custom Codex endpoints in the product or contacting a provider.
func TestEndpointCatalogProtocolFoundation(t *testing.T) {
	if _, ok := Lookup("codex"); ok {
		t.Fatal("Codex endpoint must not be exposed until launch integration is complete")
	}
	codexSpec := Spec{AgentID: "codex", BaseURLEnv: "AO_CODEX_ENDPOINT_BASE_URL", KeyEnv: map[AuthStyle]string{AuthBearer: "AO_CODEX_ENDPOINT_API_KEY"}, DefaultAuthStyle: AuthBearer, ModelEnv: "AO_CODEX_ENDPOINT_MODEL", ModelsPath: "/models"}
	specs["codex"] = codexSpec
	t.Cleanup(func() { delete(specs, "codex") })
	t.Run("versioned codex base and unchanged Claude behavior", func(t *testing.T) {
		got, err := normalizeTarget(codexSpec, Profile{BaseURL: "https://fixture.invalid/v1", AuthStyle: AuthBearer})
		if err != nil || got.BaseURL != "https://fixture.invalid/v1" {
			t.Fatalf("Codex versioned base must be retained: %v", err)
		}
		if _, err := normalizeTarget(specs["claude-code"], Profile{BaseURL: "https://fixture.invalid/v1", AuthStyle: AuthBearer}); err == nil || err.Error() != "Remove the trailing /v1. Claude Code adds it automatically." {
			t.Fatalf("Claude version validation changed: %v", err)
		}
		for _, url := range []string{"http://fixture.invalid/v1", "https://user@fixture.invalid/v1", "https://fixture.invalid/v1?key=x", "https://fixture.invalid/v1#fragment"} {
			if _, err := normalizeTarget(codexSpec, Profile{BaseURL: url, AuthStyle: AuthBearer}); err == nil {
				t.Fatal("accepted invalid endpoint URL")
			}
		}
		if _, err := normalizeTarget(codexSpec, Profile{BaseURL: "https://fixture.invalid/v1", AuthStyle: AuthAPIKey}); err == nil {
			t.Fatal("Codex must accept bearer only")
		}
	})
	for _, tc := range []struct {
		name, agent, base, path string
		style                   AuthStyle
		anthropic               bool
	}{
		{"codex versioned", "codex", "https://fixture.invalid/v1", "/v1/models", AuthBearer, false},
		{"codex custom prefix", "codex", "https://fixture.invalid/gateway", "/gateway/models", AuthBearer, false},
		{"claude bearer", "claude-code", "https://fixture.invalid/gateway", "/gateway/v1/models", AuthBearer, true},
		{"claude api-key", "claude-code", "https://fixture.invalid", "/v1/models", AuthAPIKey, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			const token = "test-only-fixture-token-not-a-credential"
			s := &Store{client: &http.Client{Transport: inertRoundTripper(func(req *http.Request) (*http.Response, error) {
				requests++
				if req.Method != http.MethodGet || req.URL.Path != tc.path || req.Header.Get("Accept") != "application/json" || (req.Header.Get("anthropic-version") == "2023-06-01") != tc.anthropic {
					t.Error("wrong protocol-specific catalog request")
				}
				if tc.style == AuthBearer {
					if req.Header.Get("Authorization") != "Bearer "+token || req.Header.Get("x-api-key") != "" {
						t.Error("wrong bearer-only fixture authentication")
					}
				} else if req.Header.Get("x-api-key") != token || req.Header.Get("Authorization") != "" {
					t.Error("wrong header-only fixture authentication")
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"fixture-model"},{"id":"fixture-model"}]}`)), Header: make(http.Header)}, nil
			})}}
			ids, err := s.ListModels(t.Context(), tc.agent, Input{Profile: Profile{BaseURL: tc.base, AuthStyle: tc.style}, APIKey: token, StorageMode: CredentialModeSession})
			if err != nil || requests != 1 || !slices.Equal(ids, []string{"fixture-model"}) {
				t.Fatalf("inert discovery failed, requests=%d error=%v", requests, err)
			}
		})
	}
	t.Run("no listing never resolves key or transport", func(t *testing.T) {
		disabled := codexSpec
		disabled.AgentID = "no-catalog-fixture"
		disabled.ModelsPath = ""
		specs[disabled.AgentID] = disabled
		t.Cleanup(func() { delete(specs, disabled.AgentID) })
		s := &Store{client: &http.Client{Transport: inertRoundTripper(func(*http.Request) (*http.Response, error) {
			t.Fatal("unavailable catalog contacted transport")
			return nil, errors.New("unexpected request")
		})}}
		if _, err := s.ListModels(t.Context(), disabled.AgentID, Input{}); !errors.Is(err, ErrNoModelListing) {
			t.Fatalf("expected no-catalog error, got %v", err)
		}
	})
}
