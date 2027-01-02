package github

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type syntheticCheckoutSource struct {
	dir     string
	target  ports.SCMPRObservation
	reads   int
	patches int
}

func (f *syntheticCheckoutSource) ReviewTarget(context.Context, ports.SCMPRRef) (ports.SCMPRObservation, error) {
	f.reads++
	return f.target, nil
}

func (f *syntheticCheckoutSource) ReviewPatch(context.Context, ports.SCMPRRef, string, string) (string, error) {
	f.patches++
	dirs, err := os.ReadDir(f.dir)
	if err != nil || len(dirs) != 1 {
		return "", errors.New("missing isolated checkout")
	}
	info, err := dirs[0].Info()
	if err != nil || info.Mode().Perm()&0o222 != 0 {
		return "", errors.New("writable checkout")
	}
	return "immutable fixture patch", nil
}

func TestVerifiedReviewCheckoutSynthetic(t *testing.T) {
	ref := ports.SCMPRRef{
		Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Repo: "fork/repo", Owner: "fork", Name: "repo"},
		URL:  "https://github.com/fork/repo/pull/42", Number: 42,
	}
	base, head := strings.Repeat("a", 40), strings.Repeat("b", 40)
	const route = "socks5h://proxy.invalid:1080"
	t.Setenv("HTTPS_PROXY", "http://ambient.invalid:8888")
	t.Setenv("NO_PROXY", "github.com")
	t.Setenv("GIT_CONFIG_COUNT", "77")
	for _, tc := range []struct {
		name                                                                                                      string
		badHead, badBase, changedTarget, wrongRepo, canceled, direct, missingSelector, invalidRoute, missingToken bool
		want                                                                                                      error
	}{
		{name: "verified"},
		{name: "head mismatch", badHead: true, want: errMismatch},
		{name: "base mismatch", badBase: true, want: errMismatch},
		{name: "changed target after checkout", changedTarget: true, want: errMismatch},
		{name: "wrong repository", wrongRepo: true, want: errMismatch},
		{name: "canceled fetch", canceled: true, want: context.Canceled},
		{name: "intentional direct", direct: true},
		{name: "missing selector", missingSelector: true, want: errCheckoutRoute},
		{name: "invalid route", invalidRoute: true, want: errCheckoutRoute},
		{name: "missing token", missingToken: true, want: errAccess},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f := &syntheticCheckoutSource{dir: dir, target: ports.SCMPRObservation{
				URL: ref.URL, Number: ref.Number, BaseRepo: ref.Repo.Repo, HeadSHA: head, BaseSHA: base,
			}}
			if tc.changedTarget {
				f.target.HeadSHA = strings.Repeat("c", 40)
			}
			targetRef := ref
			if tc.wrongRepo {
				targetRef.Repo.Repo = "upstream/repo"
			}
			token := "fixture"
			if tc.missingToken {
				token = ""
			}
			expectedRoute := route
			if tc.direct {
				expectedRoute = ""
			}
			var calls []string
			s := CheckoutSource{SCMReviewSource: f, DataDir: dir, Tokens: StaticTokenSource(token),
				Proxy: func(req *http.Request) (*url.URL, error) {
					if req.URL.String() != "https://github.com/fork/repo.git" {
						t.Fatalf("proxy requested for %s", req.URL)
					}
					if tc.direct {
						return nil, nil
					}
					if tc.invalidRoute {
						return nil, errors.New("private route detail")
					}
					return url.Parse(route)
				},
				runGit: func(ctx context.Context, scratch string, env []string, args ...string) (string, error) {
					calls = append(calls, strings.Join(args, " "))
					if filepath.Dir(scratch) != dir {
						t.Fatalf("unexpected checkout path")
					}
					for _, value := range env {
						if strings.Contains(value, "ambient.invalid") || strings.HasPrefix(value, "NO_PROXY=") || value == "GIT_CONFIG_COUNT=77" {
							t.Fatal("inherited ambient route or Git configuration")
						}
					}
					switch args[0] {
					case "init":
						if !slices.Contains(args, "--template=") {
							t.Fatal("used a Git template")
						}
						return "", os.WriteFile(filepath.Join(scratch, "fixture.txt"), []byte("fixture"), 0o600)
					case "fetch":
						if !slices.Contains(args, "https://github.com/fork/repo.git") || !slices.Contains(args, "refs/pull/42/head:refs/ao/head") || !slices.Contains(args, base+":refs/ao/base") {
							t.Fatal("unverified fetch scope")
						}
						for _, want := range []string{
							"GIT_CONFIG_KEY_0=http.https://github.com/.extraHeader",
							"GIT_CONFIG_KEY_1=http.followRedirects", "GIT_CONFIG_VALUE_1=false",
							"GIT_CONFIG_KEY_2=http.proxy", "GIT_CONFIG_VALUE_2=" + expectedRoute,
						} {
							if !slices.Contains(env, want) {
								t.Fatalf("missing fetch configuration %s", want)
							}
						}
						if tc.canceled {
							cancel()
							return "", ctx.Err()
						}
						return "", nil
					case "rev-parse":
						if args[2] == "refs/ao/head^{commit}" {
							if tc.badHead {
								return base, nil
							}
							return head, nil
						}
						if args[2] == "refs/ao/base^{commit}" {
							if tc.badBase {
								return head, nil
							}
							return base, nil
						}
					case "checkout":
						if slices.Equal(args, []string{"checkout", "--quiet", "--detach", head}) {
							return "", nil
						}
					}
					t.Fatalf("unexpected Git request %v", args)
					return "", fs.ErrInvalid
				},
			}
			if tc.missingSelector {
				s.Proxy = nil
			}
			got, err := s.ReviewPatch(ctx, targetRef, base, head)
			if !errors.Is(err, tc.want) || strings.Contains(reviewCheckoutTestErrorText(err), "private route detail") {
				t.Fatalf("unexpected error %v, want %v", err, tc.want)
			}
			if tc.want == nil {
				if got != "immutable fixture patch" || f.reads != 1 || f.patches != 1 {
					t.Fatalf("verified patch missing: %q, reads=%d patches=%d", got, f.reads, f.patches)
				}
			} else if got != "" || f.patches != 0 {
				t.Fatalf("failed checkout exposed patch: %q", got)
			}
			if (tc.wrongRepo || tc.missingSelector || tc.invalidRoute || tc.missingToken) && len(calls) != 0 {
				t.Fatal("Git invoked before scope/route/token admission")
			}
			if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
				t.Fatalf("checkout leaked: %v, %v", entries, err)
			}
		})
	}
}

func reviewCheckoutTestErrorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestReviewCheckoutPermissionsLeaveSymlinksAlone(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "untouched")
	if err := os.WriteFile(outside, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Skip(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	inside := filepath.Join(dir, "owned")
	if err := os.WriteFile(inside, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, writable := range []bool{false, true} {
		if err := permissions(root, writable); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(inside); err != nil || (info.Mode().Perm()&0o200 != 0) != writable {
			t.Fatal("wrong owned file write permission")
		}
		if info, err := os.Stat(outside); err != nil || info.Mode().Perm()&0o200 == 0 {
			t.Fatal("changed external file")
		}
	}
}
