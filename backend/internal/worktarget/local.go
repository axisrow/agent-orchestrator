// Package worktarget binds an already authorized local change record to
// observed committed Git evidence. It does not own authorization, persistence,
// scheduling, review verdicts, QA verdicts, or merge actions.
package worktarget

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// Kind distinguishes local Git evidence from any future SCM target. A local
// target has no PR URL, provider approval, or implicit publication route.
type Kind string

// LocalGit is an exact committed local Git target, never a provider PR.
const LocalGit Kind = "local_git"

const maxLocalPatchBytes = 2 * 1024 * 1024 // same bound as the local Git resolver

// ErrLocalTargetBinding means the observed committed evidence cannot be bound.
var ErrLocalTargetBinding = errors.New("local change evidence does not match the authorized target")

// Scope is a durable, opaque identity supplied by trusted project/session
// storage. RepositoryRevision changes when registration or ownership changes.
// A path, mutable repository name, or a worker's report is not this authority.
type Scope struct {
	OwnerID                 string
	ProjectID               string
	RepositoryID            string
	HostID                  string
	ImplementationSessionID string
	RepositoryRevision      uint64
}

// GitRevision names the exact committed comparison. BaseSHA is the observed
// target branch tip, while MergeBaseSHA is the actual diff base. This evidence
// does not identify a tested merge/integration tree.
type GitRevision struct {
	BaseRef      string
	BaseSHA      string
	BaseTreeSHA  string
	HeadSHA      string
	HeadTreeSHA  string
	MergeBaseSHA string
	HeadBranch   string
	PatchSHA256  string
}

// Identity is comparable and may be persisted or used in a later receipt
// fence. Generations must come from trusted monotonic storage; comparing them
// does not itself establish authorization, freshness, or a successful check.
type Identity struct {
	Kind             Kind
	ChangeID         string
	ChangeRevision   uint64
	Scope            Scope
	Git              GitRevision
	WorkflowRevision uint64
	WorkflowHash     string
	RegistryRevision uint64
}

// Authority is an internal trusted-record input, not a renderer/worker request.
// The caller must load the current owner/project/repository/session and policy
// generations using authenticated daemon authority. Canonical physical paths
// are retained only to match the resolver, never in the durable identity.
type Authority struct {
	Identity       Identity
	RepositoryRoot string
	WorktreeRoot   string
	GitCommonDir   string
}

// Observation is produced by the committed local Git resolver. An observation
// alone is not evidence of project registration or implementation ownership.
type Observation struct {
	Git            GitRevision
	RepositoryRoot string
	WorktreeRoot   string
	GitCommonDir   string
	Patch          string
}

// PinnedLocalTarget contains only validated immutable evidence. It deliberately
// cannot claim a review/QA verdict or create a synthetic SCM pull request.
type PinnedLocalTarget struct {
	identity Identity
	patch    string
}

func asciiAlphaNum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func opaque(value string) bool {
	if len(value) == 0 || len(value) > 160 || !asciiAlphaNum(value[0]) {
		return false
	}
	for i := range value {
		c := value[i]
		if asciiAlphaNum(c) || c == '-' || c == '_' || c == '.' || c == ':' {
			continue
		}
		return false
	}
	return true
}

func hexID(value string, length int) bool {
	if len(value) != length || strings.Trim(value, "0") == "" {
		return false
	}
	for i := range value {
		c := value[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validIdentity(i Identity) bool {
	if i.Kind != LocalGit || !opaque(i.ChangeID) || i.ChangeRevision == 0 ||
		i.WorkflowRevision == 0 || i.RegistryRevision == 0 ||
		!strings.HasPrefix(i.WorkflowHash, "sha256:") || !hexID(strings.TrimPrefix(i.WorkflowHash, "sha256:"), 64) {
		return false
	}
	s := i.Scope
	if !opaque(s.OwnerID) || !opaque(s.ProjectID) || !opaque(s.RepositoryID) ||
		!opaque(s.HostID) || !opaque(s.ImplementationSessionID) || s.RepositoryRevision == 0 {
		return false
	}
	g := i.Git
	n := len(g.HeadSHA)
	if n != 40 && n != 64 || !strings.HasPrefix(g.BaseRef, "refs/heads/") ||
		strings.ContainsAny(g.BaseRef+g.HeadBranch, "\x00\r\n") || !hexID(g.PatchSHA256, 64) {
		return false
	}
	for _, oid := range []string{g.BaseSHA, g.BaseTreeSHA, g.HeadSHA, g.HeadTreeSHA, g.MergeBaseSHA} {
		if !hexID(oid, n) {
			return false
		}
	}
	return true
}

func exactCanonicalPath(expected, observed string) bool {
	return expected == observed && filepath.IsAbs(expected) &&
		filepath.Clean(expected) == expected && !strings.ContainsAny(expected, "\x00\r\n")
}

// BindLocal compares a trusted record to a fresh resolver observation. It is
// intentionally pure: no repository access, external calls, authorization,
// or persistent state changes. The owner/session/controller authority must be
// established outside this function before invoking a real review or QA launch.
func BindLocal(authority Authority, observed Observation) (PinnedLocalTarget, error) {
	if !validIdentity(authority.Identity) ||
		!exactCanonicalPath(authority.RepositoryRoot, observed.RepositoryRoot) ||
		!exactCanonicalPath(authority.WorktreeRoot, observed.WorktreeRoot) ||
		!exactCanonicalPath(authority.GitCommonDir, observed.GitCommonDir) ||
		authority.Identity.Git != observed.Git {
		return PinnedLocalTarget{}, ErrLocalTargetBinding
	}
	if len(observed.Patch) == 0 || len(observed.Patch) > maxLocalPatchBytes ||
		!utf8.ValidString(observed.Patch) || strings.IndexByte(observed.Patch, 0) >= 0 ||
		strings.TrimSpace(observed.Patch) == "" {
		return PinnedLocalTarget{}, ErrLocalTargetBinding
	}
	digest := sha256.Sum256([]byte(observed.Patch))
	if hex.EncodeToString(digest[:]) != observed.Git.PatchSHA256 {
		return PinnedLocalTarget{}, ErrLocalTargetBinding
	}
	return PinnedLocalTarget{identity: authority.Identity, patch: observed.Patch}, nil
}

// Identity returns a copy without local paths or patch contents.
func (p PinnedLocalTarget) Identity() Identity { return p.identity }

// Matches compares identity only: it is not an authenticated report verifier.
func (p PinnedLocalTarget) Matches(receipt Identity) bool {
	return validIdentity(p.identity) && p.identity == receipt
}

// ReviewInput carries the existing standalone engine's exact base/head/diff
// arguments and shared local identity. It is evidence for an independently
// authorized reviewer attempt, not a launch or publication command.
type ReviewInput struct {
	Identity     Identity
	BaseSHA      string
	HeadSHA      string
	MergeBaseSHA string
	Diff         string
}

// ReviewInput returns the engine's immutable comparison arguments.
func (p PinnedLocalTarget) ReviewInput() (ReviewInput, error) {
	if !validIdentity(p.identity) || p.patch == "" {
		return ReviewInput{}, ErrLocalTargetBinding
	}
	g := p.identity.Git
	return ReviewInput{Identity: p.identity, BaseSHA: g.BaseSHA, HeadSHA: g.HeadSHA,
		MergeBaseSHA: g.MergeBaseSHA, Diff: p.patch}, nil
}

// QACheckoutInput binds a future QA pass to the head checkout and tree. The
// scheduler must separately establish current independent review approval,
// worker ownership, isolated checkout, and receipt authority. It is not a QA
// PASS and deliberately does not claim a tested integration tree.
type QACheckoutInput struct {
	Identity     Identity
	CheckoutSHA  string
	CheckoutTree string
}

// QACheckoutInput returns the future QA checkout identity, without authorization.
func (p PinnedLocalTarget) QACheckoutInput() (QACheckoutInput, error) {
	if !validIdentity(p.identity) || p.patch == "" {
		return QACheckoutInput{}, ErrLocalTargetBinding
	}
	g := p.identity.Git
	return QACheckoutInput{Identity: p.identity, CheckoutSHA: g.HeadSHA, CheckoutTree: g.HeadTreeSHA}, nil
}
