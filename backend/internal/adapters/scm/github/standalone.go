package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// ReviewTarget confirms the requested PR identity and both immutable revisions.
func (p *Provider) ReviewTarget(ctx context.Context, ref ports.SCMPRRef) (ports.SCMPRObservation, error) {
	resp, err := p.client.doRESTWithETag(ctx, repoPath(ref.Repo.Owner, ref.Repo.Name, "pulls", strconv.Itoa(ref.Number)), nil, "")
	if err != nil {
		return ports.SCMPRObservation{}, errAccess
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
		return "", errAccess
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
