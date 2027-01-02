package github

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/process"
)

var (
	errAccess        = errors.New("cannot access GitHub PR: check the URL and existing GitHub credentials for pull request and contents read access")
	errMismatch      = errors.New("GitHub PR identity or commits changed; verify the URL and retry")
	errCheckoutRoute = errors.New("verified review checkout cannot use the configured SCM route")
	commitID         = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// CheckoutSource verifies both objects in an isolated checkout before giving
// the existing confined standalone engine the provider's immutable comparison. It is
// used inside the standalone queue’s admission and capacity boundary.
type CheckoutSource struct {
	ports.SCMReviewSource
	Tokens  TokenSource
	DataDir string
	Logger  *slog.Logger
	Proxy   func(*http.Request) (*url.URL, error)
	runGit  reviewGitRunner // synthetic fixture only; production uses the process helper.
}

type reviewGitRunner func(context.Context, string, []string, ...string) (string, error)

// ReviewTarget requires the explicitly configured SCM route before resolving a PR.
func (s CheckoutSource) ReviewTarget(ctx context.Context, ref ports.SCMPRRef) (ports.SCMPRObservation, error) {
	if s.SCMReviewSource == nil || s.Proxy == nil {
		return ports.SCMPRObservation{}, errCheckoutRoute
	}
	return s.SCMReviewSource.ReviewTarget(ctx, ref)
}

// ReviewPatch fetches from the URL's base repository, never a local remote.
// The reviewer gets only the patch. Cleanup finishes before model invocation.
func (s CheckoutSource) ReviewPatch(ctx context.Context, ref ports.SCMPRRef, base, head string) (patch string, err error) {
	parsed, parseErr := domain.ParseStandaloneReviewURL(ref.URL)
	if parseErr != nil || parsed.URL != ref.URL || parsed.Repository != ref.Repo.Repo ||
		parsed.Host != ref.Repo.Host || parsed.Provider != ref.Repo.Provider || parsed.Repository != ref.Repo.Owner+"/"+ref.Repo.Name ||
		parsed.Number != ref.Number || !commitID.MatchString(head) || !commitID.MatchString(base) {
		return "", errMismatch
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if s.Proxy == nil || s.SCMReviewSource == nil {
		return "", errCheckoutRoute
	}
	remote := "https://github.com/" + parsed.Repository + ".git"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, remote, http.NoBody)
	if err != nil {
		return "", errCheckoutRoute
	}
	proxy, err := s.Proxy(req)
	if err != nil {
		return "", errCheckoutRoute
	}
	proxyURL := "" // nil is the daemon-selected direct route, not a fallback.
	if proxy != nil {
		if proxy.Hostname() == "" || proxy.RawQuery != "" || proxy.Fragment != "" || proxy.Opaque != "" || (proxy.Path != "" && proxy.Path != "/") {
			return "", errCheckoutRoute
		}
		switch proxy.Scheme {
		case "http", "https", "socks5", "socks5h":
		default:
			return "", errCheckoutRoute
		}
		proxyURL = proxy.String()
	}
	if s.Tokens == nil {
		return "", errAccess
	}
	token, err := s.Tokens.Token(ctx)
	if err != nil || token == "" {
		return "", errAccess
	}
	return s.verifiedPatch(ctx, ref, base, head, remote, token, proxyURL)
}

func (s CheckoutSource) verifiedPatch(ctx context.Context, ref ports.SCMPRRef, base, head, remote, token, proxy string) (patch string, err error) {
	if s.DataDir == "" {
		return "", errors.New("missing review data directory")
	}
	dir, err := os.MkdirTemp(s.DataDir, "review-checkout-")
	if err != nil {
		return "", errors.New("cannot create temporary review directory")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		_ = os.Remove(dir)
		return "", errors.New("cannot protect temporary review directory")
	}
	defer func() {
		_ = permissions(root, true)
		_ = root.Close()
		if cleanErr := os.RemoveAll(dir); cleanErr != nil {
			if s.Logger != nil {
				s.Logger.Error("review checkout cleanup failed", "directory", filepath.Base(dir))
			}
			patch = ""
			err = fmt.Errorf("cannot remove temporary review directory %s", filepath.Base(dir))
		} else if s.Logger != nil {
			s.Logger.Info("removed review checkout", "directory", filepath.Base(dir))
		}
	}()

	run := s.runGit
	if run == nil {
		run = runReviewGit
	}
	if err := checkout(ctx, ref.Number, base, head, dir, remote, token, proxy, run); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", err
	}
	if permissions(root, false) != nil {
		return "", errors.New("cannot protect review checkout")
	}
	latest, err := s.ReviewTarget(ctx, ref)
	if err != nil {
		return "", errAccess
	}
	if latest.HeadSHA != head || latest.BaseSHA != base || latest.Number != ref.Number || !strings.EqualFold(latest.URL, ref.URL) || !strings.EqualFold(latest.BaseRepo, ref.Repo.Repo) || latest.Closed || latest.Merged {
		return "", errMismatch
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return s.SCMReviewSource.ReviewPatch(ctx, ref, base, head)
}

func runReviewGit(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := process.CommandContext(ctx, "git", args...)
	// Git transport helpers can keep the output pipes and checkout open.
	process.ConfigureTreeCancellation(cmd)
	cmd.WaitDelay = time.Second
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func checkout(ctx context.Context, number int, base, head, dir, remote, token, proxy string, run reviewGitRunner) error {
	git := func(args ...string) (string, error) {
		env := []string{
			"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_TERMINAL_PROMPT=0",
			"GIT_CEILING_DIRECTORIES=" + dir,
		}
		if args[0] == "fetch" {
			// The daemon selected one SCM route for this exact HTTPS target.
			// Do not inherit NO_PROXY, ALL_PROXY or any ambient Git override.
			for _, key := range []string{"SSL_CERT_FILE", "SSL_CERT_DIR"} {
				if value, ok := os.LookupEnv(key); ok {
					env = append(env, key+"="+value)
				}
			}
			auth := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
			env = append(env, "GIT_CONFIG_COUNT=3",
				"GIT_CONFIG_KEY_0=http.https://github.com/.extraHeader",
				"GIT_CONFIG_VALUE_0=Authorization: Basic "+auth,
				"GIT_CONFIG_KEY_1=http.followRedirects", "GIT_CONFIG_VALUE_1=false",
				"GIT_CONFIG_KEY_2=http.proxy", "GIT_CONFIG_VALUE_2="+proxy)
		}
		return run(ctx, dir, env, args...)
	}
	if _, err := git("init", "--quiet", "--template="); err != nil {
		return errors.New("cannot initialize temporary checkout; check git installation")
	}
	if _, err := git("fetch", "--quiet", "--no-tags", "--depth=64", "--no-recurse-submodules",
		remote, fmt.Sprintf("refs/pull/%d/head:refs/ao/head", number), base+":refs/ao/base"); err != nil {
		return errAccess
	}
	for name, want := range map[string]string{"head": head, "base": base} {
		if got, err := git("rev-parse", "--verify", "refs/ao/"+name+"^{commit}"); err != nil || got != want {
			return errMismatch
		}
	}
	if _, err := git("checkout", "--quiet", "--detach", head); err != nil {
		return errors.New("cannot check out verified PR head")
	}
	return nil
}

func permissions(root *os.Root, writable bool) error {
	return fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if writable && d.IsDir() {
			return root.Chmod(path, 0o700)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if writable {
			// Windows read-only files must become deletable as well as directories.
			return root.Chmod(path, info.Mode().Perm()|0o200)
		}
		return root.Chmod(path, info.Mode().Perm()&0o500)
	})
}
