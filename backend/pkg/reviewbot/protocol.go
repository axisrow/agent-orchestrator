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

const PilotRepository = "axisrow/agent-orchestrator"
const (
	Mention = "@aomate"
	Review  = "review"
	Full    = "full review"
	Pause   = "pause"
	Resume  = "resume"
)

var (
	ErrDenied      = errors.New("review bot: access denied")
	ErrStale       = errors.New("review bot: revision or policy changed")
	ErrIncomplete  = errors.New("review bot: incomplete diff or required context")
	ErrUnavailable = errors.New("review bot: provider unavailable")
	ErrRate        = errors.New("review bot: provider rate limited")
	ErrRejected    = errors.New("review bot: publication rejected")
	actor          = regexp.MustCompile("^[a-z0-9][a-z0-9-]{0,80}$")
	sha            = regexp.MustCompile("^[0-9a-f]{40}$")
)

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

type Scope struct {
	Login          string
	AppID          int64
	InstallationID int64
	RepositoryID   int64
	ActorID        int64
	Repository     string
}

func (s Scope) Valid() bool {
	return actor.MatchString(s.Login) && s.AppID > 0 && s.InstallationID > 0 && s.RepositoryID > 0 && s.ActorID > 0 && s.Repository == PilotRepository
}

func (s Scope) Key() string {
	return fmt.Sprintf("%d:%d:%d:%d", s.AppID, s.InstallationID, s.RepositoryID, s.ActorID)
}

func (s Scope) URL(number int) string {
	return fmt.Sprintf("https://github.com/%s/pull/%d", s.Repository, number)
}

type Event struct {
	Delivery, Digest, Action, Command string
	Number                            int
	CommentID, SenderID               int64
	Created                           time.Time
}

type Target struct {
	Number                                      int
	RepoID, HeadRepoID                          int64
	Head, Base, HeadRef, BaseRef, DefaultBranch string
	Open, Draft                                 bool
	Labels                                      []string
}

func (t Target) Valid(s Scope) bool {
	return s.Valid() && t.Number > 0 && t.RepoID == s.RepositoryID && t.HeadRepoID > 0 && sha.MatchString(t.Head) && sha.MatchString(t.Base) && t.HeadRef != "" && t.BaseRef != "" && t.DefaultBranch != ""
}

func (t Target) Same(u Target) bool {
	return t.Number == u.Number && t.RepoID == u.RepoID && t.HeadRepoID == u.HeadRepoID && t.Head == u.Head && t.Base == u.Base && t.BaseRef == u.BaseRef && t.HeadRef == u.HeadRef
}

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

type File struct {
	Filename string
	Previous string `json:"previous_filename"`
	Patch    string
	Changes  int
}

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

type Finding struct {
	Path     string `json:"path"`
	Line     int    `json:"line"`
	Body     string `json:"body"`
	Evidence string `json:"evidence"`
	Severity string `json:"severity"`
}

type Result struct {
	Verdict  string    `json:"verdict"`
	Body     string    `json:"body"`
	Coverage string    `json:"coverage"`
	Findings []Finding `json:"findings"`
}

type Publication struct {
	RunID, Body, Event string
	Findings           []Finding
}

func (p Publication) Marker() string { return "<!-- ao-review-run:" + p.RunID + " -->" }

type Proof struct {
	ID, NodeID, State, Commit, URL string
	ActorID                        int64
	Manual                         bool
}

func (p Proof) Verified(s Scope, t Target) bool {
	return s.Valid() && t.Valid(s) && !p.Manual && p.ID != "" && p.ActorID == s.ActorID && p.Commit == t.Head && (p.State == "APPROVED" || p.State == "CHANGES_REQUESTED" || p.State == "COMMENTED")
}

type Request struct {
	Scope       Scope
	Op          string
	Delivery    string
	Target      Target
	Previous    string
	Publication Publication
}

type Response struct {
	Event    *Event
	Target   Target
	Snapshot Snapshot
	Proof    Proof
	Numbers  []int
	Error    string
}

type Broker interface {
	Call(context.Context, Request) (Response, error)
}
