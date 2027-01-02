package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Keep credential-helper and provider error bodies out of the queue and CLI.
// The client already distinguishes a rate-limited 403 from a permission denial.
func standaloneAccessError(status int, err error) error {
	switch {
	case errors.Is(err, ErrNotFound):
		return fmt.Errorf("%w: check the GitHub URL and your account's access to this pull request", ports.ErrSCMAccessDenied)
	case !errors.Is(err, ErrAuthFailed):
		return err
	case status == http.StatusForbidden:
		return fmt.Errorf("%w: check your GitHub account's access to this pull request", ports.ErrSCMAccessDenied)
	default:
		return fmt.Errorf("%w: run `gh auth login` on the machine running AO or reconnect GitHub, then resubmit the PR URL", ports.ErrSCMAuthRequired)
	}
}

// ReviewTarget confirms the requested PR identity and both immutable revisions.
func (p *Provider) ReviewTarget(ctx context.Context, ref ports.SCMPRRef) (ports.SCMPRObservation, error) {
	resp, err := p.client.doREST(ctx, http.MethodGet, repoPath(ref.Repo.Owner, ref.Repo.Name, "pulls", strconv.Itoa(ref.Number)), nil, nil)
	if err != nil {
		return ports.SCMPRObservation{}, standaloneAccessError(resp.StatusCode, err)
	}
	var pull restListPull
	if err := json.Unmarshal(resp.Body, &pull); err != nil {
		return ports.SCMPRObservation{}, err
	}
	if pull.State != "open" || pull.Number != ref.Number || !strings.EqualFold(pull.Base.Repo.FullName, ref.Repo.Repo) || !strings.EqualFold(pull.HTMLURL, ref.URL) {
		return ports.SCMPRObservation{}, fmt.Errorf("cannot verify open PR identity for %s", ref.URL)
	}
	return restListPullToSCM(pull), nil
}

// ReviewPatch compares immutable commits, never a moving branch or the implementation checkout.
// Fail closed at GitHub's file cap or if the provider omitted a patch.
func (p *Provider) ReviewPatch(ctx context.Context, ref ports.SCMPRRef, base, head string) (string, error) {
	resp, err := p.client.doREST(ctx, http.MethodGet, repoPath(ref.Repo.Owner, ref.Repo.Name, "compare", base+"..."+head), nil, nil)
	if err != nil {
		return "", standaloneAccessError(resp.StatusCode, err)
	}
	var diff struct {
		Files []struct {
			Filename, Patch string
			Changes         int
			Previous        string `json:"previous_filename"`
		}
	}
	if err := json.Unmarshal(resp.Body, &diff); err != nil {
		return "", err
	}
	if len(diff.Files) == 0 || len(diff.Files) >= 300 {
		return "", fmt.Errorf("empty or possibly truncated comparison")
	}
	var b strings.Builder
	for _, file := range diff.Files {
		changes := 0
		for line := range strings.SplitSeq(file.Patch, "\n") {
			if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
				changes++
			}
		}
		if file.Patch == "" || changes != file.Changes {
			return "", fmt.Errorf("incomplete diff for %q", file.Filename)
		}
		fmt.Fprintf(&b, "File %q (previous name %q)\n%s\n", file.Filename, file.Previous, file.Patch)
		if b.Len() > 256<<10 {
			return "", fmt.Errorf("diff exceeds standalone review limit (256 KiB)")
		}
	}
	return b.String(), nil
}
