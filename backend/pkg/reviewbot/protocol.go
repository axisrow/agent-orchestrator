// Package reviewbot defines the narrow GitHub App <-> daemon protocol.
// There is deliberately no general GitHub request or executable operation.
package reviewbot

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// PilotRepository is the only repository eligible for the pilot.
const PilotRepository = "axisrow/agent-orchestrator"
const (
	// Mention is the sole accepted prefix for PR comment commands.
	Mention = "@aomate"
	// Review checks the current PR, using verified incremental context when available.
	Review = "review"
	// Full requests a full comparison even when incremental history exists.
	Full = "full review"
	// Pause suspends automatic admission for one pull request.
	Pause = "pause"
	// Resume restores automatic admission subject to the repository policy.
	Resume = "resume"
)

var (
	// ErrDenied reports an operation outside the trusted scope or policy.
	ErrDenied = errors.New("review bot: access denied")
	// ErrStale indicates that the PR revision or its eligibility changed.
	ErrStale = errors.New("review bot: revision or policy changed")
	// ErrIncomplete rejects snapshots with missing context or incomplete patches.
	ErrIncomplete = errors.New("review bot: incomplete diff or required context")
	// ErrUnavailable reports an unavailable provider or an uncertain response.
	ErrUnavailable = errors.New("review bot: provider unavailable")
	// ErrRate indicates that the gateway must defer work due to rate limits.
	ErrRate = errors.New("review bot: provider rate limited")
	// ErrRejected reports a provider refusal to publish a review.
	ErrRejected = errors.New("review bot: publication rejected")
	actor       = regexp.MustCompile("^[a-z0-9][a-z0-9-]{0,80}$")
	sha         = regexp.MustCompile("^[0-9a-f]{40}$")
)

// Command accepts one complete supported command and ignores other comments.
func Command(body string) string {
	s := strings.TrimSpace(body)
	if len(s) > 2 && strings.HasPrefix(s, "`") && strings.HasSuffix(s, "`") {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	switch strings.ToLower(s) {
	case Mention + " " + Review:
		return Review
	case Mention + " " + Full:
		return Full
	case Mention + " " + Pause:
		return Pause
	case Mention + " " + Resume:
		return Resume
	}
	return ""
}

// Scope binds the app and its actor to one installation and repository.
type Scope struct {
	Login          string
	AppID          int64
	InstallationID int64
	RepositoryID   int64
	ActorID        int64
	Repository     string
}

// Valid checks the pilot allowlist and all required identity fields.
func (s Scope) Valid() bool {
	return actor.MatchString(s.Login) && s.AppID > 0 && s.InstallationID > 0 && s.RepositoryID > 0 && s.ActorID > 0 && s.Repository == PilotRepository
}

// Key partitions durable state by numeric provider identities.
func (s Scope) Key() string {
	return fmt.Sprintf("%d:%d:%d:%d", s.AppID, s.InstallationID, s.RepositoryID, s.ActorID)
}

// URL builds the canonical GitHub pull request URL.
func (s Scope) URL(number int) string {
	return fmt.Sprintf("https://github.com/%s/pull/%d", s.Repository, number)
}

// Event carries the routing facts of a signed webhook delivery.
type Event struct {
	Delivery, Digest, Action, Command string
	Number                            int
	CommentID, SenderID               int64
	Created                           time.Time
}

// Target describes the current PR identity, revision and policy inputs.
type Target struct {
	Number                                      int
	RepoID, HeadRepoID                          int64
	Head, Base, HeadRef, BaseRef, DefaultBranch string
	Open, Draft                                 bool
	Labels                                      []string
}

// Valid checks repository identity and the shape of both commit IDs.
func (t Target) Valid(s Scope) bool {
	return s.Valid() && t.Number > 0 && t.RepoID == s.RepositoryID && t.HeadRepoID > 0 && sha.MatchString(t.Head) && sha.MatchString(t.Base) && t.HeadRef != "" && t.BaseRef != "" && t.DefaultBranch != ""
}

// Same compares both repositories, branches and commits for one pull request.
func (t Target) Same(u Target) bool {
	return t.Number == u.Number && t.RepoID == u.RepoID && t.HeadRepoID == u.HeadRepoID && t.Head == u.Head && t.Base == u.Base && t.BaseRef == u.BaseRef && t.HeadRef == u.HeadRef
}

// Eligible checks the open state, draft flag, base branch and opt-out label.
func (t Target) Eligible() bool {
	if !t.Open || t.Draft || t.BaseRef != t.DefaultBranch {
		return false
	}
	for _, l := range t.Labels {
		if strings.EqualFold(l, "skip-review") {
			return false
		}
	}
	return true
}

// File records a provider patch and its expected count of changed lines.
type File struct {
	Filename string
	Previous string `json:"previous_filename"`
	Patch    string
	Changes  int
}

// Snapshot contains the comparison and untrusted context supplied to a reviewer.
type Snapshot struct {
	MergeBase                 string
	Files                     []File
	Rules, Title, Description string
	Issues                    []string
	// The server sets DeltaFrom only after proving ancestry and checking
	// completeness of the exact old..new comparison.
	DeltaFrom string
	Changed   []string
}

// Finding ties a required correction to literal evidence on an added line.
type Finding struct {
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Body     string `json:"body"`
	Evidence string `json:"evidence"`
	Severity string `json:"severity"`
}

// Result carries a proposed verdict and its supporting findings.
type Result struct {
	Verdict  string    `json:"verdict"`
	Body     string    `json:"body"`
	Coverage string    `json:"coverage"`
	Findings []Finding `json:"findings"`
}

// Publication describes a single review submission for a saved run.
type Publication struct {
	RunID, Body, Event string
	Findings           []Finding
}

// Marker correlates a remote review with the original run during reconciliation.
func (p Publication) Marker() string { return "<!-- ao-review-run:" + p.RunID + " -->" }

// Proof records the provider identity and outcome of a review.
type Proof struct {
	ID, NodeID, State, Commit, URL string
	ActorID                        int64
	Manual                         bool
}

// Verified requires the configured actor, exact head and a submitted review state.
func (p Proof) Verified(s Scope, t Target) bool {
	return s.Valid() && t.Valid(s) && !p.Manual && p.ID != "" && p.ActorID == s.ActorID && p.Commit == t.Head && (p.State == "APPROVED" || p.State == "CHANGES_REQUESTED" || p.State == "COMMENTED")
}

// Request selects a gateway operation within the configured scope.
type Request struct {
	Scope       Scope
	Op          string
	Delivery    string
	Target      Target
	Previous    string
	Publication Publication
}

// Response carries the typed result of a gateway operation.
type Response struct {
	Event    *Event
	Target   Target
	Snapshot Snapshot
	Decision ReviewDecision
	Proof    Proof
	Numbers  []int
	Error    string
}

// Broker provides the restricted transport between daemon and gateway.
type Broker interface {
	Call(context.Context, Request) (Response, error)
}
