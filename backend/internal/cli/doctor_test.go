package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/registry"
)

func TestDoctorChecksGitVersion(t *testing.T) {
	setConfigEnv(t)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "/bin/git" || len(args) != 1 || args[0] != "--version" {
			t.Fatalf("unexpected command: %s %v", name, args)
		}
		return []byte("git version 2.43.0\n"), nil
	})

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "git")
	if check.Level != doctorPass || !strings.Contains(check.Message, "2.43.0") || !strings.Contains(check.Message, "supports worktrees") {
		t.Fatalf("git check = %+v, want PASS with version", check)
	}
}

func TestDoctorWarnsOnUnsupportedGitVersion(t *testing.T) {
	setConfigEnv(t)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.24.9\n"), nil
	})

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "git")
	if check.Level != doctorWarn || !strings.Contains(check.Message, ">= 2.25.0") {
		t.Fatalf("git check = %+v, want WARN with minimum version", check)
	}
}

func TestDoctorFailsWhenGitMissing(t *testing.T) {
	setConfigEnv(t)
	c := doctorContext(t, map[string]string{}, nil)

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "git")
	if check.Level != doctorFail {
		t.Fatalf("git check = %+v, want FAIL", check)
	}
}

func TestDoctorChecksTmuxVersion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ao doctor emits a conpty check on Windows, not tmux")
	}
	setConfigEnv(t)
	c := doctorContext(t, map[string]string{"git": "/bin/git", "tmux": "/bin/tmux"}, func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "/bin/git":
			return []byte("git version 2.43.0\n"), nil
		case "/bin/tmux":
			if len(args) != 1 || args[0] != "-V" {
				t.Fatalf("unexpected tmux command: %s %v", name, args)
			}
			return []byte("tmux 3.3a\n"), nil
		default:
			t.Fatalf("unexpected command: %s %v", name, args)
			return nil, nil
		}
	})

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "tmux")
	if check.Level != doctorPass || !strings.Contains(check.Message, "3.3a") || !strings.Contains(check.Message, "system for this ao process") {
		t.Fatalf("tmux check = %+v, want PASS with system source and version", check)
	}
}

func TestDoctorPrefersAndReportsConfiguredTmux(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ao doctor emits a conpty check on Windows, not tmux")
	}
	setConfigEnv(t)
	bundled := filepath.Join(t.TempDir(), "resources", "tmux", "bin", "tmux")
	c := doctorContext(t, map[string]string{"git": "/bin/git", bundled: bundled, "tmux": "/bin/tmux"}, func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "/bin/git":
			return []byte("git version 2.43.0\n"), nil
		case bundled:
			if len(args) != 1 || args[0] != "-V" {
				t.Fatalf("unexpected tmux command: %s %v", name, args)
			}
			return []byte("tmux 3.5a\n"), nil
		default:
			t.Fatalf("unexpected command: %s %v", name, args)
			return nil, nil
		}
	})
	t.Setenv("AO_TMUX_BINARY", bundled)

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "tmux")
	if check.Level != doctorPass || !strings.Contains(check.Message, bundled) || !strings.Contains(check.Message, "configured for this ao process") || !strings.Contains(check.Message, "3.5a") {
		t.Fatalf("tmux check = %+v, want PASS with configured source and version", check)
	}
}

// TestDoctorChecksTmuxVersionFailsOnError covers the case where tmux is found
// but the version command fails.
func TestDoctorChecksTmuxVersionFailsOnError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ao doctor emits a conpty check on Windows, not tmux")
	}
	setConfigEnv(t)
	c := doctorContext(t, map[string]string{"git": "/bin/git", "tmux": "/bin/tmux"}, func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if name == "/bin/git" {
			return []byte("git version 2.43.0\n"), nil
		}
		return nil, errors.New("exec: tmux: not found")
	})

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "tmux")
	if check.Level != doctorFail {
		t.Fatalf("tmux check = %+v, want FAIL on version error", check)
	}
}

func TestDoctorWarnsWhenTmuxMissing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ao doctor emits a conpty check on Windows, not tmux")
	}
	setConfigEnv(t)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "tmux")
	if check.Level != doctorWarn {
		t.Fatalf("tmux check = %+v, want WARN", check)
	}
	if !strings.Contains(check.Message, "no configured, bundled, or system tmux found") {
		t.Fatalf("tmux check = %+v, want all lookup locations reported missing", check)
	}
}

// A headless daemon's PATH can lack Homebrew's bin directory; doctor must find
// the same Homebrew tmux the spawn gate accepts instead of reporting it missing.
func TestDoctorFindsHomebrewTmuxMissingFromPATH(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("only macOS probes package-manager tmux outside PATH")
	}
	setConfigEnv(t)
	const homebrewTmux = "/opt/homebrew/bin/tmux"
	c := doctorContext(t, map[string]string{"git": "/bin/git", homebrewTmux: homebrewTmux}, func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "/bin/git":
			return []byte("git version 2.43.0\n"), nil
		case homebrewTmux:
			return []byte("tmux 3.5a\n"), nil
		default:
			t.Fatalf("unexpected command: %s %v", name, args)
			return nil, nil
		}
	})

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "tmux")
	if check.Level != doctorPass || !strings.Contains(check.Message, homebrewTmux) || !strings.Contains(check.Message, "system for this ao process") {
		t.Fatalf("tmux check = %+v, want PASS with Homebrew tmux as system", check)
	}
}

func TestDoctorChecksHarnessVersions(t *testing.T) {
	setConfigEnv(t)
	cmdPath := map[string]string{
		"git":    "/bin/git",
		"claude": "/bin/claude",
		"codex":  "/bin/codex",
	}
	c := doctorContext(t, cmdPath, func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "/bin/git":
			return []byte("git version 2.43.0\n"), nil
		case "/bin/claude", "/bin/codex":
			if len(args) == 1 && args[0] == "--version" {
				return []byte(strings.TrimPrefix(name, "/bin/") + " 1.2.3\n"), nil
			}
			// The codex launch-flag canary probes the same binary.
			if name == "/bin/codex" && len(args) > 0 && (args[0] == "--dangerously-bypass-hook-trust" || args[0] == "features") {
				return []byte("ok\n"), nil
			}
			t.Fatalf("unexpected harness command: %s %v", name, args)
			return nil, nil
		default:
			t.Fatalf("unexpected command: %s %v", name, args)
			return nil, nil
		}
	})

	checks := c.runDoctor(context.Background())
	for _, name := range []string{"claude-code", "codex"} {
		check := findDoctorCheck(t, checks, name)
		if check.Level != doctorPass || !strings.Contains(check.Message, "resolves to") {
			t.Fatalf("%s check = %+v, want PASS with path/version", name, check)
		}
	}
}

func TestDoctorWarnsWhenHarnessMissing(t *testing.T) {
	setConfigEnv(t)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "codex")
	if check.Level != doctorWarn || !strings.Contains(check.Message, "not found in PATH") {
		t.Fatalf("codex check = %+v, want WARN missing binary", check)
	}
}

// The daemon launches agents, so one it reports installed passes even when this
// shell's PATH has no binary for it, as with the built-in agent. An agent that
// neither finds still warns.
func TestDoctorTrustsDaemonForInstalledHarness(t *testing.T) {
	cfg := setConfigEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/healthz":
			_, _ = fmt.Fprintf(w, `{"status":"ok","service":"agent-orchestrator-daemon","pid":%d}`, os.Getpid())
		case "/readyz":
			_, _ = fmt.Fprintf(w, `{"status":"ready","service":"agent-orchestrator-daemon","pid":%d}`, os.Getpid())
		case "/api/v1/agents/readiness/ensure":
			_, _ = io.WriteString(w, readinessAgentsJSON("omp", "installed", "unauthorized"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)

	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})
	c.deps.ProcessAlive = func(int) bool { return true }
	checks := c.runDoctor(context.Background())

	if check := findDoctorCheck(t, checks, "omp"); check.Level != doctorPass || !strings.Contains(check.Message, "installed according to the running daemon") {
		t.Fatalf("omp check = %+v, want PASS from the daemon's inventory", check)
	}
	if check := findDoctorCheck(t, checks, "codex"); check.Level != doctorWarn || !strings.Contains(check.Message, "not found in PATH") {
		t.Fatalf("codex check = %+v, want WARN missing binary", check)
	}
}

// When a ready daemon cannot give its agent list, doctor says so instead of
// presenting this shell's PATH as the whole answer.
func TestDoctorSaysWhenDaemonAgentListIsUnavailable(t *testing.T) {
	cfg := setConfigEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/healthz":
			_, _ = fmt.Fprintf(w, `{"status":"ok","service":"agent-orchestrator-daemon","pid":%d}`, os.Getpid())
		case "/readyz":
			_, _ = fmt.Fprintf(w, `{"status":"ready","service":"agent-orchestrator-daemon","pid":%d}`, os.Getpid())
		default:
			http.Error(w, `{"error":"internal","code":"AGENTS_FAILED","message":"agent list failed"}`, http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)

	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})
	c.deps.ProcessAlive = func(int) bool { return true }
	checks := c.runDoctor(context.Background())

	if check := findDoctorCheck(t, checks, "agent-inventory"); check.Level != doctorWarn || !strings.Contains(check.Message, "this shell's PATH only") {
		t.Fatalf("agent-inventory check = %+v, want WARN naming the fallback", check)
	}
	if check := findDoctorCheck(t, checks, "codex"); check.Level != doctorWarn {
		t.Fatalf("codex check = %+v, want the PATH fallback", check)
	}
}

func TestDoctorWarnsWhenHarnessVersionFails(t *testing.T) {
	setConfigEnv(t)
	c := doctorContext(t, map[string]string{"git": "/bin/git", "codex": "/bin/codex"}, func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if name == "/bin/git" {
			return []byte("git version 2.43.0\n"), nil
		}
		return nil, errors.New("boom")
	})

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "codex")
	if check.Level != doctorWarn || !strings.Contains(check.Message, "failed") {
		t.Fatalf("codex check = %+v, want WARN version failure", check)
	}
}

func TestDoctorChecksGitHubTokenFromEnv(t *testing.T) {
	setConfigEnv(t)
	srv := githubDoctorServer(t, http.StatusOK, `{"login":"octocat"}`, "repo, read:org")
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})
	t.Setenv("AO_GITHUB_TOKEN", "env-token")
	c.deps.HTTPClient = srv.Client()
	c.deps.DoctorGitHubRESTBase = srv.URL

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "github-token")
	if check.Level != doctorPass || !strings.Contains(check.Message, "AO_GITHUB_TOKEN") || !strings.Contains(check.Message, "repo, read:org") {
		t.Fatalf("github-token check = %+v, want PASS with source and scopes", check)
	}
}

func TestDoctorChecksGitHubTokenFromGHCLI(t *testing.T) {
	setConfigEnv(t)
	srv := githubDoctorServer(t, http.StatusOK, `{"login":"octocat"}`, "")
	c := doctorContext(t, map[string]string{"git": "/bin/git", "gh": "/bin/gh"}, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "/bin/gh" {
			if len(args) != 2 || args[0] != "auth" || args[1] != "token" {
				t.Fatalf("unexpected gh command: %s %v", name, args)
			}
			return []byte("gh-token\n"), nil
		}
		return []byte("git version 2.43.0\n"), nil
	})
	c.deps.HTTPClient = srv.Client()
	c.deps.DoctorGitHubRESTBase = srv.URL

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "github-token")
	if check.Level != doctorPass || !strings.Contains(check.Message, "gh token valid") {
		t.Fatalf("github-token check = %+v, want PASS from gh", check)
	}
}

func TestDoctorWarnsWhenGitHubTokenMissing(t *testing.T) {
	setConfigEnv(t)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "github-token")
	if check.Level != doctorWarn || !strings.Contains(check.Message, "no GitHub token found") {
		t.Fatalf("github-token check = %+v, want WARN missing token", check)
	}
}

func TestDoctorFailsExpiredGitHubToken(t *testing.T) {
	setConfigEnv(t)
	srv := githubDoctorServer(t, http.StatusUnauthorized, `{"message":"Bad credentials"}`, "")
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})
	t.Setenv("GITHUB_TOKEN", "expired-token")
	c.deps.HTTPClient = srv.Client()
	c.deps.DoctorGitHubRESTBase = srv.URL

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "github-token")
	if check.Level != doctorFail || !strings.Contains(check.Message, "HTTP 401") {
		t.Fatalf("github-token check = %+v, want FAIL rejected token", check)
	}
}

func TestDoctorChecksGitLabTokenFromEnv(t *testing.T) {
	setConfigEnv(t)
	srv := gitlabDoctorServer(t, http.StatusOK, `{"username":"gitlab-user"}`)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})
	t.Setenv("AO_GITLAB_TOKEN", "env-token")
	c.deps.HTTPClient = srv.Client()
	c.deps.DoctorGitLabRESTBase = srv.URL

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "gitlab-token")
	if check.Level != doctorPass || !strings.Contains(check.Message, "AO_GITLAB_TOKEN") || !strings.Contains(check.Message, "gitlab-user") {
		t.Fatalf("gitlab-token check = %+v, want PASS with source and username", check)
	}
}

func TestDoctorChecksGitLabTokenFromEnvGitLabToken(t *testing.T) {
	setConfigEnv(t)
	srv := gitlabDoctorServer(t, http.StatusOK, `{"username":"gitlab-user"}`)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})
	t.Setenv("GITLAB_TOKEN", "env-token-2")
	c.deps.HTTPClient = srv.Client()
	c.deps.DoctorGitLabRESTBase = srv.URL

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "gitlab-token")
	if check.Level != doctorPass || !strings.Contains(check.Message, "GITLAB_TOKEN") {
		t.Fatalf("gitlab-token check = %+v, want PASS from GITLAB_TOKEN", check)
	}
}

func TestDoctorChecksGitLabTokenFromGLab(t *testing.T) {
	setConfigEnv(t)
	srv := gitlabDoctorServer(t, http.StatusOK, `{"username":"glab-user"}`)
	c := doctorContext(t, map[string]string{"git": "/bin/git", "glab": "/bin/glab"}, func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "/bin/glab" {
			if len(args) != 3 || args[0] != "auth" || args[1] != "status" || args[2] != "--show-token" {
				t.Fatalf("unexpected glab command: %s %v", name, args)
			}
			return []byte("Hostname: gitlab.com\n✓ Token found: glpat-token123\n"), nil
		}
		return []byte("git version 2.43.0\n"), nil
	})
	c.deps.HTTPClient = srv.Client()
	c.deps.DoctorGitLabRESTBase = srv.URL

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "gitlab-token")
	if check.Level != doctorPass || !strings.Contains(check.Message, "glab token valid") || !strings.Contains(check.Message, "glab-user") {
		t.Fatalf("gitlab-token check = %+v, want PASS from glab", check)
	}
}

func TestDoctorWarnsWhenGitLabTokenMissing(t *testing.T) {
	setConfigEnv(t)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "gitlab-token")
	if check.Level != doctorWarn || !strings.Contains(check.Message, "no GitLab token found") {
		t.Fatalf("gitlab-token check = %+v, want WARN missing token", check)
	}
}

func TestDoctorFailsExpiredGitLabToken(t *testing.T) {
	setConfigEnv(t)
	srv := gitlabDoctorServer(t, http.StatusUnauthorized, `{"message":"401 Unauthorized"}`)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})
	t.Setenv("GITLAB_TOKEN", "expired-token")
	c.deps.HTTPClient = srv.Client()
	c.deps.DoctorGitLabRESTBase = srv.URL

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "gitlab-token")
	if check.Level != doctorFail || !strings.Contains(check.Message, "HTTP 401") {
		t.Fatalf("gitlab-token check = %+v, want FAIL rejected token", check)
	}
}

// TestDoctorWithoutAllowlistProbesDefaultGitLabOnly covers the unchanged
// default: no AO_GITLAB_ALLOWED_HOSTS means one gitlab.com check, no host
// derivation.
func TestDoctorWithoutAllowlistProbesDefaultGitLabOnly(t *testing.T) {
	setConfigEnv(t)
	srv := gitlabDoctorServer(t, http.StatusOK, `{"username":"gitlab-user"}`)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})
	t.Setenv("AO_GITLAB_TOKEN", "env-token")
	c.deps.HTTPClient = srv.Client()
	c.deps.DoctorGitLabRESTBase = srv.URL
	c.deps.DoctorGitLabHostRESTBase = func(host string) string {
		t.Fatalf("host REST base derived for %q without an allowlist", host)
		return ""
	}

	gitlabChecks := 0
	for _, check := range c.runDoctor(context.Background()) {
		if strings.HasPrefix(check.Name, "gitlab-token") {
			gitlabChecks++
			if check.Name != "gitlab-token" || check.Level != doctorPass {
				t.Fatalf("gitlab check = %+v, want only the default PASS", check)
			}
		}
	}
	if gitlabChecks != 1 {
		t.Fatalf("gitlab-token checks = %d, want 1", gitlabChecks)
	}
}

// TestDoctorProbesSelfManagedGitLabHost covers the host-aware probe with a
// per-host override: the host is normalized, its port preserved, and its own
// token sent to it while the default check still runs.
func TestDoctorProbesSelfManagedGitLabHost(t *testing.T) {
	setConfigEnv(t)
	selfHosted, hostTokens := gitlabDoctorHostServer(t, http.StatusOK, `{"username":"self-hosted-user"}`)
	dotCom, dotComTokens := gitlabDoctorHostServer(t, http.StatusOK, `{"username":"dotcom-user"}`)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})
	t.Setenv("AO_GITLAB_TOKEN", "env-token")
	t.Setenv("AO_GITLAB_ALLOWED_HOSTS", "GitLab.Internal:8443")
	t.Setenv("AO_GITLAB_HOST_TOKENS", "gitlab.internal:8443=host-pat")
	c.deps.HTTPClient = selfHosted.Client()
	c.deps.DoctorGitLabRESTBase = dotCom.URL
	c.deps.DoctorGitLabHostRESTBase = func(host string) string {
		if host != "gitlab.internal:8443" {
			t.Errorf("host REST base requested for %q, want the normalized allowlist host", host)
		}
		return selfHosted.URL
	}

	checks := c.runDoctor(context.Background())
	check := findDoctorCheck(t, checks, "gitlab-token:gitlab.internal:8443")
	if check.Level != doctorPass || !strings.Contains(check.Message, "self-hosted-user") {
		t.Fatalf("host check = %+v, want PASS for the self-managed host", check)
	}
	if got := hostTokens(); len(got) != 1 || got[0] != "host-pat" {
		t.Fatalf("host probe tokens = %v, want the host override once", got)
	}
	if check := findDoctorCheck(t, checks, "gitlab-token"); check.Level != doctorPass {
		t.Fatalf("default check = %+v, want PASS", check)
	}
	if got := dotComTokens(); len(got) != 1 || got[0] != "env-token" {
		t.Fatalf("default probe tokens = %v, want the default token once", got)
	}
}

// TestDoctorFallsBackToDefaultTokenForHost covers an allowlisted host with no
// AO_GITLAB_HOST_TOKENS entry: it probes with the default token chain.
func TestDoctorFallsBackToDefaultTokenForHost(t *testing.T) {
	setConfigEnv(t)
	selfHosted, hostTokens := gitlabDoctorHostServer(t, http.StatusOK, `{"username":"self-hosted-user"}`)
	dotCom := gitlabDoctorServer(t, http.StatusOK, `{"username":"dotcom-user"}`)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})
	t.Setenv("AO_GITLAB_TOKEN", "default-token")
	t.Setenv("AO_GITLAB_ALLOWED_HOSTS", "gitlab.example.com")
	c.deps.HTTPClient = selfHosted.Client()
	c.deps.DoctorGitLabRESTBase = dotCom.URL
	c.deps.DoctorGitLabHostRESTBase = func(string) string { return selfHosted.URL }

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "gitlab-token:gitlab.example.com")
	if check.Level != doctorPass || !strings.Contains(check.Message, "AO_GITLAB_TOKEN") {
		t.Fatalf("host check = %+v, want PASS sourced from the default token", check)
	}
	if got := hostTokens(); len(got) != 1 || got[0] != "default-token" {
		t.Fatalf("host probe tokens = %v, want the default token", got)
	}
}

// TestDoctorProbesEveryAllowedGitLabHost covers multi-instance setups: each
// allowlisted host gets its own check, duplicates and gitlab.com aliases
// collapse into the default check, and host names are normalized.
func TestDoctorProbesEveryAllowedGitLabHost(t *testing.T) {
	setConfigEnv(t)
	dotCom := gitlabDoctorServer(t, http.StatusOK, `{"username":"dotcom-user"}`)
	selfHosted, _ := gitlabDoctorHostServer(t, http.StatusUnauthorized, `{"message":"401 Unauthorized"}`)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})
	t.Setenv("AO_GITLAB_TOKEN", "env-token")
	t.Setenv("AO_GITLAB_ALLOWED_HOSTS", "gitlab.com, www.gitlab.com, GitLab.Internal , gitlab.internal,")
	t.Setenv("AO_GITLAB_HOST_TOKENS", "gitlab.internal=host-token")
	c.deps.HTTPClient = dotCom.Client()
	c.deps.DoctorGitLabRESTBase = dotCom.URL
	c.deps.DoctorGitLabHostRESTBase = func(host string) string {
		if host != "gitlab.internal" {
			t.Errorf("host REST base requested for %q, want gitlab.internal", host)
		}
		return selfHosted.URL
	}

	checks := c.runDoctor(context.Background())
	if check := findDoctorCheck(t, checks, "gitlab-token"); check.Level != doctorPass {
		t.Fatalf("default check = %+v, want PASS", check)
	}
	check := findDoctorCheck(t, checks, "gitlab-token:gitlab.internal")
	if check.Level != doctorFail || !strings.Contains(check.Message, "HTTP 401") {
		t.Fatalf("host check = %+v, want FAIL rejected token", check)
	}
	gitlabChecks := 0
	for _, check := range checks {
		if strings.HasPrefix(check.Name, "gitlab-token") {
			gitlabChecks++
		}
	}
	if gitlabChecks != 2 {
		t.Fatalf("gitlab-token checks = %d, want 2 (aliases and duplicates collapsed)", gitlabChecks)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// TestDoctorWarnsWhenSelfManagedHostUnreachable covers the off-VPN case: a
// dial/DNS/timeout failure against an internal instance must not fail `ao doctor`.
func TestDoctorWarnsWhenSelfManagedHostUnreachable(t *testing.T) {
	setConfigEnv(t)
	dotCom := gitlabDoctorServer(t, http.StatusOK, `{"username":"dotcom-user"}`)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})
	t.Setenv("AO_GITLAB_TOKEN", "env-token")
	t.Setenv("AO_GITLAB_ALLOWED_HOSTS", "gitlab.internal")
	t.Setenv("AO_GITLAB_HOST_TOKENS", "gitlab.internal=host-pat")
	c.deps.HTTPClient = &http.Client{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasPrefix(r.URL.String(), dotCom.URL) {
				return dotCom.Client().Transport.RoundTrip(r)
			}
			return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
		}),
	}
	c.deps.DoctorGitLabRESTBase = dotCom.URL
	c.deps.DoctorGitLabHostRESTBase = func(string) string { return "https://gitlab.internal/api/v4" }

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "gitlab-token:gitlab.internal")
	if check.Level != doctorWarn || !strings.Contains(check.Message, "unreachable") {
		t.Fatalf("host check = %+v, want WARN for an unreachable host", check)
	}
}

func TestDoctorFailsWhenSelfManagedHostHasTLSError(t *testing.T) {
	setConfigEnv(t)
	dotCom := gitlabDoctorServer(t, http.StatusOK, `{"username":"dotcom-user"}`)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})
	t.Setenv("AO_GITLAB_TOKEN", "env-token")
	t.Setenv("AO_GITLAB_ALLOWED_HOSTS", "gitlab.internal")
	t.Setenv("AO_GITLAB_HOST_TOKENS", "gitlab.internal=host-pat")
	c.deps.HTTPClient = &http.Client{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if strings.HasPrefix(r.URL.String(), dotCom.URL) {
				return dotCom.Client().Transport.RoundTrip(r)
			}
			return nil, errors.New("tls: failed to verify certificate: x509: certificate signed by unknown authority")
		}),
	}
	c.deps.DoctorGitLabRESTBase = dotCom.URL
	c.deps.DoctorGitLabHostRESTBase = func(string) string { return "https://gitlab.internal/api/v4" }

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "gitlab-token:gitlab.internal")
	if check.Level != doctorFail || !strings.Contains(check.Message, "x509") {
		t.Fatalf("host check = %+v, want FAIL for TLS error", check)
	}
}

func TestDoctorWarnsOnBlankHostTokenOverrideWithoutFallback(t *testing.T) {
	setConfigEnv(t)
	dotCom := gitlabDoctorServer(t, http.StatusOK, `{"username":"dotcom-user"}`)
	selfHosted, hostTokens := gitlabDoctorHostServer(t, http.StatusOK, `{"username":"self-hosted-user"}`)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})
	t.Setenv("AO_GITLAB_TOKEN", "default-token")
	t.Setenv("AO_GITLAB_ALLOWED_HOSTS", "gitlab.internal")
	t.Setenv("AO_GITLAB_HOST_TOKENS", "gitlab.internal=")
	c.deps.HTTPClient = dotCom.Client()
	c.deps.DoctorGitLabRESTBase = dotCom.URL
	c.deps.DoctorGitLabHostRESTBase = func(string) string { return selfHosted.URL }

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "gitlab-token:gitlab.internal")
	if check.Level != doctorWarn || !strings.Contains(check.Message, "empty") {
		t.Fatalf("host check = %+v, want WARN for blank host token override", check)
	}
	if got := hostTokens(); len(got) != 0 {
		t.Fatalf("host probe should not fall back to default token, got %v", got)
	}
}

func TestDoctorWarnsOnDefault401WhenAllowlistConfigured(t *testing.T) {
	setConfigEnv(t)
	dotCom := gitlabDoctorServer(t, http.StatusUnauthorized, `{"message":"401 Unauthorized"}`)
	selfHosted, _ := gitlabDoctorHostServer(t, http.StatusOK, `{"username":"corp-user"}`)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})
	t.Setenv("AO_GITLAB_TOKEN", "corp-pat")
	t.Setenv("AO_GITLAB_ALLOWED_HOSTS", "gitlab.corp")
	c.deps.HTTPClient = dotCom.Client()
	c.deps.DoctorGitLabRESTBase = dotCom.URL
	c.deps.DoctorGitLabHostRESTBase = func(string) string { return selfHosted.URL }

	checks := c.runDoctor(context.Background())
	if check := findDoctorCheck(t, checks, "gitlab-token"); check.Level != doctorWarn {
		t.Fatalf("default check = %+v, want WARN when allowlist is configured", check)
	}
	if check := findDoctorCheck(t, checks, "gitlab-token:gitlab.corp"); check.Level != doctorPass {
		t.Fatalf("host check = %+v, want PASS", check)
	}
}

func TestDoctorFailsOnDefault401WhenAllowlistIncludesDotCom(t *testing.T) {
	setConfigEnv(t)
	dotCom := gitlabDoctorServer(t, http.StatusUnauthorized, `{"message":"401 Unauthorized"}`)
	selfHosted, _ := gitlabDoctorHostServer(t, http.StatusOK, `{"username":"corp-user"}`)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})
	t.Setenv("AO_GITLAB_TOKEN", "corp-pat")
	t.Setenv("AO_GITLAB_ALLOWED_HOSTS", "gitlab.com,gitlab.corp")
	c.deps.HTTPClient = dotCom.Client()
	c.deps.DoctorGitLabRESTBase = dotCom.URL
	c.deps.DoctorGitLabHostRESTBase = func(string) string { return selfHosted.URL }

	checks := c.runDoctor(context.Background())
	if check := findDoctorCheck(t, checks, "gitlab-token"); check.Level != doctorFail {
		t.Fatalf("default check = %+v, want FAIL when gitlab.com is explicitly allowlisted", check)
	}
	if check := findDoctorCheck(t, checks, "gitlab-token:gitlab.corp"); check.Level != doctorPass {
		t.Fatalf("host check = %+v, want PASS", check)
	}
}

// gitlabDoctorHostServer is gitlabDoctorServer plus a recorder of the bearer
// tokens it was called with, so tests can assert which credential doctor picked
// for a host.
func gitlabDoctorHostServer(t *testing.T, status int, body string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var tokens []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/user" {
			t.Errorf("unexpected gitlab probe: %s %s", r.Method, r.URL.Path)
			return
		}
		mu.Lock()
		tokens = append(tokens, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), tokens...)
	}
}

func gitlabDoctorServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/user" {
			t.Errorf("unexpected gitlab probe: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("Authorization"); !strings.HasPrefix(got, "Bearer ") {
			t.Errorf("missing bearer auth header: %q", got)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
}

func TestDoctorJSONOutputIsDecodable(t *testing.T) {
	setConfigEnv(t)
	clearDoctorGitHubEnv(t)
	clearDoctorGitLabEnv(t)
	out, errOut, err := executeCLI(t, Deps{
		LookPath: func(name string) (string, error) {
			switch name {
			case "git":
				return "/bin/git", nil
			case "tmux":
				return "/bin/tmux", nil
			}
			return "", errors.New("missing")
		},
		CommandOutput: func(_ context.Context, name string, _ ...string) ([]byte, error) {
			if name == "/bin/tmux" {
				return []byte("tmux 3.3a\n"), nil
			}
			return []byte("git version 2.43.0\n"), nil
		},
		ProcessAlive: func(int) bool { return false },
	}, "doctor", "--json")
	if err != nil {
		t.Fatalf("doctor --json failed: %v\nstderr=%s\nstdout=%s", err, errOut, out)
	}
	var got doctorReport
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("decode doctor json: %v\nout=%s", err, out)
	}
	if !got.OK || len(got.Checks) == 0 {
		t.Fatalf("doctor json = %#v, want ok with checks", got)
	}
	if findDoctorCheck(t, got.Checks, "git").Section != doctorSectionTools {
		t.Fatalf("git json check missing section: %#v", findDoctorCheck(t, got.Checks, "git"))
	}
}

func TestDoctorTextOutputIsGrouped(t *testing.T) {
	setConfigEnv(t)
	clearDoctorGitHubEnv(t)
	clearDoctorGitLabEnv(t)
	out, errOut, err := executeCLI(t, Deps{
		LookPath: func(name string) (string, error) {
			switch name {
			case "git":
				return "/bin/git", nil
			case "tmux":
				return "/bin/tmux", nil
			}
			return "", errors.New("missing")
		},
		CommandOutput: func(_ context.Context, name string, _ ...string) ([]byte, error) {
			if name == "/bin/tmux" {
				return []byte("tmux 3.3a\n"), nil
			}
			return []byte("git version 2.43.0\n"), nil
		},
		ProcessAlive: func(int) bool { return false },
	}, "doctor")
	if err != nil {
		t.Fatalf("doctor failed: %v\nstderr=%s\nstdout=%s", err, errOut, out)
	}
	for _, want := range []string{
		"Core:\nPASS config:",
		"Tools:\nPASS git:",
		// Agent harnesses section — spot-check a few from the shipped set.
		"Agent harnesses:\nWARN claude-code:",
		"WARN codex:",
		"WARN opencode-v2:",
		"WARN agy:",
		"WARN omp:",
		"WARN pi:",
		"GitHub:\nWARN github-token:",
		"GitLab:\nWARN gitlab-token:",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("doctor output missing %q:\n%s", want, out)
		}
	}
}

// TestDoctorAllHarnessesPresent asserts that every agent harness in
// registry.Harnessed() surfaces a check in the runDoctor report.
func TestDoctorAllHarnessesPresent(t *testing.T) {
	setConfigEnv(t)

	harnesses := registry.Harnessed()
	if len(harnesses) == 0 {
		t.Fatal("registry.Harnessed() returned empty list")
	}

	// No harness binaries available — all land as WARN "not found in PATH".
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})

	checks := c.runDoctor(context.Background())
	for _, ha := range harnesses {
		id := string(ha.Harness)
		check := findDoctorCheck(t, checks, id)
		if check.Level != doctorWarn || !strings.Contains(check.Message, "not found in PATH") {
			t.Fatalf("harness %q check = %+v, want WARN not found in PATH", id, check)
		}
	}
}

// TestDoctorPathOnlyHarnessPassesOnFind covers the PATH-existence-only code
// path (VersionArg == "") used by harnesses whose spec has no stable --version
// flag. When the binary is found on PATH the check must pass without invoking
// CommandOutput.
func TestDoctorPathOnlyHarnessPassesOnFind(t *testing.T) {
	setConfigEnv(t)
	c := doctorContext(t,
		map[string]string{
			"git": "/bin/git",
			"pi":  "/usr/local/bin/pi",
		},
		func(_ context.Context, name string, _ ...string) ([]byte, error) {
			// Only git version calls are expected; pi has no VersionArg.
			if name == "/bin/git" {
				return []byte("git version 2.43.0\n"), nil
			}
			t.Fatalf("unexpected CommandOutput call for PATH-only harness: %s", name)
			return nil, nil
		},
	)

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "pi")
	if check.Level != doctorPass || !strings.Contains(check.Message, "resolves to") {
		t.Fatalf("pi check = %+v, want PASS with path", check)
	}
}

// TestDoctorNewVersionedHarnessPassesWithVersion verifies that a Tier-B
// harness with a --version flag (e.g. opencode-v2) resolves and reports correctly.
func TestDoctorNewVersionedHarnessPassesWithVersion(t *testing.T) {
	setConfigEnv(t)
	c := doctorContext(t,
		map[string]string{
			"git":         "/bin/git",
			"opencode-v2": "/usr/local/bin/opencode-v2",
		},
		func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "/bin/git" {
				return []byte("git version 2.43.0\n"), nil
			}
			if name == "/usr/local/bin/opencode-v2" && len(args) == 1 && args[0] == "--version" {
				return []byte("opencode-v2 2.0.0\n"), nil
			}
			t.Fatalf("unexpected command: %s %v", name, args)
			return nil, nil
		},
	)

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "opencode-v2")
	if check.Level != doctorPass || !strings.Contains(check.Message, "opencode-v2 2.0.0") {
		t.Fatalf("opencode-v2 check = %+v, want PASS with version string", check)
	}

}

func clearDoctorGitHubEnv(t *testing.T) {
	t.Helper()
	t.Setenv("AO_GITHUB_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")
}

func clearDoctorGitLabEnv(t *testing.T) {
	t.Helper()
	t.Setenv("AO_GITLAB_TOKEN", "")
	t.Setenv("GITLAB_TOKEN", "")
	t.Setenv("AO_GITLAB_ALLOWED_HOSTS", "")
	t.Setenv("AO_GITLAB_HOST_TOKENS", "")
}

// TestDoctorChecksAOBinaryIdentity covers the `ao-binary` check: workspace
// hooks invoke a bare `ao hooks <agent> <event>`, so doctor must surface when
// the `ao` on PATH is not the running binary (e.g. a legacy CLI without the
// hooks command shadowing the Go one).
func TestDoctorChecksAOBinaryIdentity(t *testing.T) {
	dir := t.TempDir()
	self := filepath.Join(dir, "ao")
	other := filepath.Join(dir, "ao-legacy")
	for _, p := range []string{self, other} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // test fixture must be executable-shaped
			t.Fatal(err)
		}
	}
	selfExe := func() (string, error) { return self, nil }

	daemon := filepath.Join(dir, "ao-bundled")
	if err := os.WriteFile(daemon, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // test fixture must be executable-shaped
		t.Fatal(err)
	}

	cases := []struct {
		name       string
		executable func() (string, error)
		daemonExe  string
		paths      map[string]string
		wantLevel  doctorLevel
		wantIn     string
	}{
		{"ao in PATH is this binary", selfExe, "", map[string]string{"ao": self}, doctorPass, "this binary"},
		{"ao in PATH is a different binary", selfExe, "", map[string]string{"ao": other}, doctorWarn, "not this binary"},
		{"ao missing from PATH", selfExe, "", map[string]string{}, doctorWarn, "not found in PATH"},
		{"running executable unresolvable", func() (string, error) { return "", errors.New("no exe") }, "", map[string]string{"ao": self}, doctorWarn, "could not resolve"},
		// The running daemon is the authority: doctor may itself BE the
		// shadowing copy, so comparing against its own executable would call
		// the shadow a match. Both paths must be named in the warning.
		{"ao in PATH shadows the running daemon", selfExe, daemon, map[string]string{"ao": self}, doctorWarn, "shadows the running daemon's binary " + daemon},
		{"ao in PATH is the running daemon's binary", selfExe, daemon, map[string]string{"ao": daemon}, doctorPass, "the running daemon's binary"},
		{"daemon binary resolves even when doctor's own does not", func() (string, error) { return "", errors.New("no exe") }, daemon, map[string]string{"ao": daemon}, doctorPass, "the running daemon's binary"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps := Deps{
				Executable: tc.executable,
				LookPath: func(name string) (string, error) {
					path, ok := tc.paths[name]
					if !ok || path == "" {
						return "", fmt.Errorf("%s missing", name)
					}
					return path, nil
				},
				ProcessAlive: func(int) bool { return false },
			}
			c := &commandContext{deps: deps.withDefaults()}
			check := c.checkAOBinary(tc.daemonExe)
			if check.Level != tc.wantLevel || !strings.Contains(check.Message, tc.wantIn) {
				t.Fatalf("ao-binary check = %+v, want level %s with %q", check, tc.wantLevel, tc.wantIn)
			}
		})
	}
}

// TestDoctorIncludesAOBinaryCheck asserts runDoctor actually surfaces the
// ao-binary check, so the identity probe cannot silently fall out of the report.
func TestDoctorIncludesAOBinaryCheck(t *testing.T) {
	setConfigEnv(t)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})

	// doctorContext's LookPath has no "ao", so the check lands as a WARN.
	check := findDoctorCheck(t, c.runDoctor(context.Background()), "ao-binary")
	if check.Level != doctorWarn || !strings.Contains(check.Message, "not found in PATH") {
		t.Fatalf("ao-binary check = %+v, want WARN for missing ao", check)
	}
}

func doctorContext(t *testing.T, paths map[string]string, commandOutput func(context.Context, string, ...string) ([]byte, error)) *commandContext {
	t.Helper()
	t.Setenv("AO_TMUX_BINARY", "")
	clearDoctorGitHubEnv(t)
	clearDoctorGitLabEnv(t)
	deps := Deps{
		LookPath: func(name string) (string, error) {
			path, ok := paths[name]
			if !ok || path == "" {
				return "", fmt.Errorf("%s missing", name)
			}
			return path, nil
		},
		ProcessAlive: func(int) bool { return false },
	}
	if commandOutput != nil {
		deps.CommandOutput = commandOutput
	}
	return &commandContext{deps: deps.withDefaults()}
}

func githubDoctorServer(t *testing.T, status int, body, scopes string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/user" {
			t.Fatalf("unexpected github probe: %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); !strings.HasPrefix(got, "Bearer ") {
			t.Fatalf("missing bearer auth header: %q", got)
		}
		if scopes != "" {
			w.Header().Set("X-OAuth-Scopes", scopes)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
}

func findDoctorCheck(t *testing.T, checks []doctorCheck, name string) doctorCheck {
	t.Helper()
	for _, check := range checks {
		if check.Name == name {
			return check
		}
	}
	t.Fatalf("doctor check %q not found in %+v", name, checks)
	return doctorCheck{}
}

func codexCanaryFake(t *testing.T, probeOutput string, probeErr error) func(context.Context, string, ...string) ([]byte, error) {
	t.Helper()
	return func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case name == "/bin/git":
			return []byte("git version 2.43.0\n"), nil
		case name == "/bin/codex" && len(args) == 1 && args[0] == "--version":
			return []byte("codex-cli 0.136.0\n"), nil
		case name == "/bin/codex":
			return []byte(probeOutput), probeErr
		default:
			t.Fatalf("unexpected command: %s %v", name, args)
			return nil, nil
		}
	}
}

func TestDoctorCodexLaunchFlagsPass(t *testing.T) {
	setConfigEnv(t)
	c := doctorContext(t, map[string]string{"git": "/bin/git", "codex": "/bin/codex"}, codexCanaryFake(t, "ok\n", nil))

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "codex-launch-flags")
	if check.Level != doctorPass || !strings.Contains(check.Message, "accepts") {
		t.Fatalf("canary = %+v, want PASS accepts", check)
	}
}

func TestDoctorCodexLaunchFlagsWarnOnRejectedFlag(t *testing.T) {
	setConfigEnv(t)
	c := doctorContext(t, map[string]string{"git": "/bin/git", "codex": "/bin/codex"},
		codexCanaryFake(t, "error: unexpected argument '--dangerously-bypass-hook-trust' found\n", errors.New("exit status 2")))

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "codex-launch-flags")
	if check.Level != doctorWarn || !strings.Contains(check.Message, "rejected AO's launch flags") {
		t.Fatalf("canary = %+v, want WARN rejected flags", check)
	}
}

func TestDoctorCodexLaunchFlagsWarnOnUnknownConfigField(t *testing.T) {
	setConfigEnv(t)
	c := doctorContext(t, map[string]string{"git": "/bin/git", "codex": "/bin/codex"},
		codexCanaryFake(t, "unknown configuration field `hooks` in -c/--config override\n", nil))

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "codex-launch-flags")
	if check.Level != doctorWarn || !strings.Contains(check.Message, "no longer recognizes") {
		t.Fatalf("canary = %+v, want WARN unknown config field", check)
	}
}

func TestDoctorCodexLaunchFlagsSkippedWithoutCodex(t *testing.T) {
	setConfigEnv(t)
	c := doctorContext(t, map[string]string{"git": "/bin/git"}, func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	})

	check := findDoctorCheck(t, c.runDoctor(context.Background()), "codex-launch-flags")
	if check.Level != doctorPass || !strings.Contains(check.Message, "skipped") {
		t.Fatalf("canary = %+v, want skipped PASS", check)
	}
}

func TestDoctorHooksLogStates(t *testing.T) {
	gitOnly := func(context.Context, string, ...string) ([]byte, error) {
		return []byte("git version 2.43.0\n"), nil
	}

	t.Run("missing log passes", func(t *testing.T) {
		setConfigEnv(t)
		c := doctorContext(t, map[string]string{"git": "/bin/git"}, gitOnly)
		check := findDoctorCheck(t, c.runDoctor(context.Background()), "hooks-log")
		if check.Level != doctorPass || !strings.Contains(check.Message, "no hook delivery failures") {
			t.Fatalf("hooks-log = %+v, want PASS no failures", check)
		}
	})

	t.Run("recent failures warn", func(t *testing.T) {
		cfg := setConfigEnv(t)
		writeHooksLogLines(t, cfg.dataDir,
			time.Now().Add(-48*time.Hour).UTC().Format(time.RFC3339)+" session=old ao hooks codex stop: stale",
			time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)+" session=mer-1 ao hooks codex stop: connection refused",
		)
		c := doctorContext(t, map[string]string{"git": "/bin/git"}, gitOnly)
		check := findDoctorCheck(t, c.runDoctor(context.Background()), "hooks-log")
		if check.Level != doctorWarn || !strings.Contains(check.Message, "1 hook delivery failure") || !strings.Contains(check.Message, "connection refused") {
			t.Fatalf("hooks-log = %+v, want WARN with recent count and latest line", check)
		}
	})

	t.Run("only stale failures pass", func(t *testing.T) {
		cfg := setConfigEnv(t)
		writeHooksLogLines(t, cfg.dataDir,
			time.Now().Add(-72*time.Hour).UTC().Format(time.RFC3339)+" session=old ao hooks codex stop: stale",
		)
		c := doctorContext(t, map[string]string{"git": "/bin/git"}, gitOnly)
		check := findDoctorCheck(t, c.runDoctor(context.Background()), "hooks-log")
		if check.Level != doctorPass || !strings.Contains(check.Message, "last 24h") {
			t.Fatalf("hooks-log = %+v, want PASS stale-only", check)
		}
	})
}

func writeHooksLogLines(t *testing.T, dataDir string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(dataDir, 0o750); err != nil {
		t.Fatal(err)
	}
	content := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dataDir, hooksLogName), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// stuckDeliveriesDaemon serves the stuck-deliveries section `ao doctor` reads
// from the running daemon (fork issue #211).
func stuckDeliveriesDaemon(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/reports/deliveries/stuck" {
			t.Errorf("unexpected daemon request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	cfg := setConfigEnv(t)
	writeRunFileFor(t, cfg, srv)
	return srv
}

func doctorContextAlive(t *testing.T, paths map[string]string) *commandContext {
	t.Helper()
	deps := Deps{
		LookPath: func(name string) (string, error) {
			path, ok := paths[name]
			if !ok || path == "" {
				return "", fmt.Errorf("%s missing", name)
			}
			return path, nil
		},
		ProcessAlive: func(int) bool { return true },
	}
	return &commandContext{deps: deps.withDefaults()}
}

// A stuck group renders as an informational WARN in the Deliveries section
// (terminal retirements on their own line) and lands in --json as the same
// data, machine-readable; neither fails doctor.
func TestDoctorStuckDeliveriesSection(t *testing.T) {
	stuckDeliveriesDaemon(t, `{"groups":[{"projectId":"ccstatusline","sessionId":"worker-1","recipient":"no active orchestrator","causeClass":"no active orchestrator","cause":"project ccstatusline has no orchestrator","attempts":3631,"ageSeconds":93600,"oldestDeliveryAt":"2026-10-29T15:46:00Z","deliveries":1,"zombie":true,"terminal":false},{"projectId":"q","sessionId":"worker-2","recipient":"","causeClass":"archived project","attempts":40,"ageSeconds":180000,"oldestDeliveryAt":"2026-10-30T00:41:00Z","deliveries":2,"zombie":true,"terminal":true}]}`)
	c := doctorContextAlive(t, map[string]string{})

	checks, groups := c.checkStuckDeliveries(context.Background())
	if len(groups) != 2 || groups[0].ProjectID != "ccstatusline" || groups[1].Terminal != true {
		t.Fatalf("groups = %+v", groups)
	}
	if len(checks) != 2 {
		t.Fatalf("checks = %+v, want one per group", checks)
	}
	stuck := checks[0]
	if stuck.Level != doctorWarn || stuck.Section != doctorSectionDeliveries || stuck.Name != "stuck-delivery" ||
		!strings.Contains(stuck.Message, "ccstatusline -> no active orchestrator") ||
		!strings.Contains(stuck.Message, "3631 attempt(s)") || !strings.Contains(stuck.Message, "26h") {
		t.Fatalf("stuck check = %+v", stuck)
	}
	died := checks[1]
	if died.Level != doctorWarn || died.Name != "delivery-died" || !strings.Contains(died.Message, "never be delivered") {
		t.Fatalf("terminal check = %+v", died)
	}
	age := humanDeliveryAge(93600)
	if age != "26h0m0s" {
		t.Fatalf("age = %q", age)
	}
}

func TestDoctorStuckDeliveriesEmptyAndSilentWithoutDaemon(t *testing.T) {
	stuckDeliveriesDaemon(t, `{"groups":[]}`)
	c := doctorContextAlive(t, map[string]string{})
	checks, groups := c.checkStuckDeliveries(context.Background())
	if len(groups) != 0 || len(checks) != 1 || checks[0].Level != doctorPass || checks[0].Name != "stuck-deliveries" {
		t.Fatalf("empty checks = %+v groups = %+v", checks, groups)
	}

	// No run-file at all: the section stays out of the report quietly — the
	// daemon check already fails on its own.
	setConfigEnv(t)
	checks, groups = c.checkStuckDeliveries(context.Background())
	if len(checks) != 0 || len(groups) != 0 {
		t.Fatalf("checks without daemon = %+v, want silent skip", checks)
	}
}

// deliveryMetricsDaemon serves the delivery-metrics section `ao doctor` reads
// from the running daemon (fork issue #242).
func deliveryMetricsDaemon(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/reports/deliveries/metrics" {
			t.Errorf("unexpected daemon request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	cfg := setConfigEnv(t)
	writeRunFileFor(t, cfg, srv)
	return srv
}

// The delivery-metrics section is informational PASS rows: one per cohort plus
// the per-project breakdown, and the same data lands in the JSON report.
func TestDoctorDeliveryMetricsSection(t *testing.T) {
	deliveryMetricsDaemon(t, `{"window":{"reports":7,"acknowledged":4,"stale":2,"superseded":1,"open":1,"deliveryRatePct":57.1,"staleSharePct":28.6,"supersededSharePct":14.3,"medianDeliveryAgeSeconds":70,"p95DeliveryAgeSeconds":210,"staleByCause":{"expired":1,"reprompt_superseded":1}},"allTime":{"reports":8,"acknowledged":5,"stale":2,"superseded":1,"open":1,"deliveryRatePct":62.5,"staleSharePct":25,"supersededSharePct":12.5,"medianDeliveryAgeSeconds":70,"p95DeliveryAgeSeconds":310},"perProject":[{"projectId":"cc","reports":5,"acknowledged":4,"stale":1,"superseded":0,"deliveryRatePct":80}]}`)
	c := doctorContextAlive(t, map[string]string{})

	checks, metrics := c.checkDeliveryMetrics(context.Background())
	if metrics == nil || metrics.Window.Reports != 7 || metrics.AllTime.DeliveryRatePct != 62.5 ||
		len(metrics.PerProject) != 1 || metrics.PerProject[0].ProjectID != "cc" {
		t.Fatalf("metrics = %+v", metrics)
	}
	if len(checks) != 3 {
		t.Fatalf("checks = %+v, want window, all-time, and project rows", checks)
	}
	window := checks[0]
	if window.Level != doctorPass || window.Section != doctorSectionDeliveries || window.Name != "delivery-metrics" ||
		!strings.Contains(window.Message, "last 7d - 57.1% delivered (4/7)") ||
		!strings.Contains(window.Message, "28.6% stale (expired: 1, reprompt_superseded: 1)") ||
		!strings.Contains(window.Message, "14.3% superseded") ||
		!strings.Contains(window.Message, "median delivery age 1m10s, p95 4m0s") {
		t.Fatalf("window check = %+v", window)
	}
	allTime := checks[1]
	if allTime.Level != doctorPass || allTime.Name != "delivery-metrics-all-time" ||
		!strings.Contains(allTime.Message, "all time - 62.5% delivered (5/8)") {
		t.Fatalf("all-time check = %+v", allTime)
	}
	project := checks[2]
	if project.Level != doctorPass || project.Name != "delivery-metrics-project" ||
		!strings.Contains(project.Message, "cc (last 7d) - 80.0% delivered (4/5), 1 stale, 0 superseded") {
		t.Fatalf("project check = %+v", project)
	}
}

func TestDoctorDeliveryMetricsEmptyAndSilentWithoutDaemon(t *testing.T) {
	deliveryMetricsDaemon(t, `{"window":{"reports":0,"acknowledged":0,"stale":0,"superseded":0,"open":0,"deliveryRatePct":0,"staleSharePct":0,"supersededSharePct":0,"medianDeliveryAgeSeconds":0,"p95DeliveryAgeSeconds":0},"allTime":{"reports":0,"acknowledged":0,"stale":0,"superseded":0,"open":0,"deliveryRatePct":0,"staleSharePct":0,"supersededSharePct":0,"medianDeliveryAgeSeconds":0,"p95DeliveryAgeSeconds":0}}`)
	c := doctorContextAlive(t, map[string]string{})
	checks, metrics := c.checkDeliveryMetrics(context.Background())
	if metrics == nil || len(checks) != 2 || checks[0].Level != doctorPass || !strings.Contains(checks[0].Message, "0.0% delivered (0/0)") {
		t.Fatalf("empty checks = %+v metrics = %+v", checks, metrics)
	}

	// No run-file at all: the section stays out of the report quietly, exactly
	// like the stuck-deliveries section.
	setConfigEnv(t)
	checks, metrics = c.checkDeliveryMetrics(context.Background())
	if len(checks) != 0 || metrics != nil {
		t.Fatalf("checks without daemon = %+v, want silent skip", checks)
	}
}

func TestDoctorExplicitNativeRuntime(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Unix native opt-in")
	}
	t.Setenv("AO_RUNTIME_BACKEND", "native")
	c := commandContext{}
	got := c.checkTerminalRuntime(t.Context())
	if got.Level != doctorPass || got.Name != "native-pty" {
		t.Fatalf("check=%+v", got)
	}
	t.Setenv("AO_RUNTIME_BACKEND", "typo")
	got = c.checkTerminalRuntime(t.Context())
	if got.Level != doctorFail {
		t.Fatalf("invalid backend=%+v", got)
	}
}
