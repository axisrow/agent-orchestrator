// Package scmwebhook normalizes authenticated repository webhook deliveries
// into refresh hints. It does not evaluate checks or authorize a merge.
package scmwebhook

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strings"
)

// MaxBodyBytes matches the existing Cloud GitHub webhook ingress limit.
// A future HTTP adapter must also bound the read before allocating the body.
const MaxBodyBytes = 2 << 20

var (
	// ErrInvalid indicates malformed or ambiguous ingress metadata or payload.
	ErrInvalid = errors.New("invalid GitHub webhook")
	// ErrAuth indicates missing or invalid raw-body authentication.
	ErrAuth = errors.New("unverified GitHub webhook")
	// ErrScope indicates a delivery outside the configured repository identity.
	ErrScope = errors.New("GitHub webhook outside configured repository")
	// ErrUnsupported indicates an event without a supported refresh target.
	ErrUnsupported = errors.New("unsupported GitHub webhook event")
	// ErrConflict is returned by a store when an existing ID has changed content.
	ErrConflict = errors.New("conflicting GitHub webhook delivery")
)

// Receipt identifies a verified payload and carries non-authoritative refresh
// hints only. It deliberately omits sender, verdict, raw payload and secrets.
type Receipt struct {
	RepositoryID int64
	DeliveryID   string
	Event        string
	BodySHA256   string
	Numbers      []int
	HeadSHA      string
	Ref          string
}

// TrackedPullRequest is a local tracked target, not a provider verdict.
// HeadRepositoryID is required for matching a pushed head ref (fork-safe).
type TrackedPullRequest struct {
	RepositoryID     int64
	Number           int
	HeadSHA          string
	HeadRepositoryID int64
	HeadRef          string
	BaseRef          string
}

// Headers preserves multiplicity so a future HTTP adapter cannot silently
// choose the first of several conflicting delivery headers.
type Headers struct {
	Delivery  []string
	Event     []string
	Signature []string
}

type repository struct{ ID int64 }
type pullRequest struct {
	Number int
	Base   struct{ Repo *repository }
}
type check struct {
	HeadSHA      string        `json:"head_sha"`
	PullRequests []pullRequest `json:"pull_requests"`
}
type envelope struct {
	Repository  *repository
	PullRequest *pullRequest `json:"pull_request"`
	CheckRun    *check       `json:"check_run"`
	CheckSuite  *check       `json:"check_suite"`
	SHA         string
	Ref         string
}

func single(values []string) string {
	if len(values) != 1 {
		return ""
	}
	return values[0]
}

func validDeliveryID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
				return false
			}
		}
	}
	return true
}

func validSHA(s string) bool {
	if len(s) != 40 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return s != strings.Repeat("0", 40)
}

func verifySignature(secret string, body []byte, signature string) bool {
	// Adapted from cloud/internal/githubapp/crypto.go VerifyWebhook.
	// Unlike that service constructor, this pure entry point must reject an
	// empty secret itself.
	const prefix = "sha256="
	if secret == "" || !strings.HasPrefix(signature, prefix) {
		return false
	}
	provided, err := hex.DecodeString(strings.TrimPrefix(signature, prefix))
	if err != nil {
		return false
	}
	expected := hmac.New(sha256.New, []byte(secret))
	_, _ = expected.Write(body)
	return hmac.Equal(provided, expected.Sum(nil))
}

// Verify checks raw-body HMAC and the explicitly configured immutable
// repository ID, before interpreting any target hint. Header IDs and event
// names are not signed by GitHub; they are used for routing/idempotency only.
// All downstream outcomes must come from fresh authoritative reads.
func Verify(secret string, repositoryID int64, headers Headers, body []byte) (Receipt, error) {
	if len(body) == 0 || len(body) > MaxBodyBytes || repositoryID <= 0 {
		return Receipt{}, ErrInvalid
	}
	id, event := single(headers.Delivery), single(headers.Event)
	if !validDeliveryID(id) || event == "" {
		return Receipt{}, ErrInvalid
	}
	if !verifySignature(secret, body, single(headers.Signature)) {
		return Receipt{}, ErrAuth
	}
	var e envelope
	if err := json.Unmarshal(body, &e); err != nil || e.Repository == nil || e.Repository.ID <= 0 {
		return Receipt{}, ErrInvalid
	}
	if e.Repository.ID != repositoryID {
		return Receipt{}, ErrScope
	}

	out := Receipt{RepositoryID: repositoryID, DeliveryID: strings.ToLower(id), Event: event}
	sum := sha256.Sum256(body)
	out.BodySHA256 = hex.EncodeToString(sum[:])
	numbers := map[int]bool{}
	add := func(pr pullRequest) error {
		if pr.Number <= 0 || pr.Base.Repo == nil || pr.Base.Repo.ID <= 0 {
			return ErrInvalid
		}
		if pr.Base.Repo.ID == repositoryID {
			numbers[pr.Number] = true
		}
		return nil
	}
	addCheck := func(c *check) error {
		if c == nil || !validSHA(c.HeadSHA) {
			return ErrInvalid
		}
		out.HeadSHA = c.HeadSHA
		for _, pr := range c.PullRequests {
			if err := add(pr); err != nil {
				return err
			}
		}
		return nil
	}
	switch event {
	case "pull_request", "pull_request_review", "pull_request_review_comment", "pull_request_review_thread":
		if e.PullRequest == nil || e.CheckRun != nil || e.CheckSuite != nil {
			return Receipt{}, ErrInvalid
		}
		if err := add(*e.PullRequest); err != nil {
			return Receipt{}, err
		}
		if len(numbers) != 1 {
			return Receipt{}, ErrScope
		}
	case "check_run":
		if e.PullRequest != nil || e.CheckSuite != nil {
			return Receipt{}, ErrInvalid
		}
		if err := addCheck(e.CheckRun); err != nil {
			return Receipt{}, err
		}
	case "check_suite":
		if e.PullRequest != nil || e.CheckRun != nil {
			return Receipt{}, ErrInvalid
		}
		if err := addCheck(e.CheckSuite); err != nil {
			return Receipt{}, err
		}
	case "status":
		if e.PullRequest != nil || e.CheckRun != nil || e.CheckSuite != nil || e.Ref != "" || !validSHA(e.SHA) {
			return Receipt{}, ErrInvalid
		}
		out.HeadSHA = e.SHA
	case "push":
		if e.PullRequest != nil || e.CheckRun != nil || e.CheckSuite != nil || e.SHA != "" || e.Ref == "" || len(e.Ref) > 1024 || strings.ContainsAny(e.Ref, "\x00\r\n\t") {
			return Receipt{}, ErrInvalid
		}
		if !strings.HasPrefix(e.Ref, "refs/heads/") || len(e.Ref) == len("refs/heads/") {
			return Receipt{}, ErrUnsupported
		}
		out.Ref = strings.TrimPrefix(e.Ref, "refs/heads/")
	default:
		return Receipt{}, ErrUnsupported
	}
	for n := range numbers {
		out.Numbers = append(out.Numbers, n)
	}
	sort.Ints(out.Numbers)
	return out, nil
}

// Targets returns every currently tracked PR affected by a verified hint.
// Numbers and exact head SHA are a union, never a first-match lookup. A push
// can affect either a tracked base or a same-repository head branch. A stale
// event can only cause a refresh; it cannot change the gate result itself.
func Targets(receipt Receipt, tracked []TrackedPullRequest) []int {
	explicit := map[int]bool{}
	for _, n := range receipt.Numbers {
		if n > 0 {
			explicit[n] = true
		}
	}
	matched := map[int]bool{}
	if receipt.RepositoryID <= 0 {
		return nil
	}
	for _, pr := range tracked {
		if pr.RepositoryID != receipt.RepositoryID || pr.Number <= 0 {
			continue
		}
		if explicit[pr.Number] ||
			(validSHA(receipt.HeadSHA) && pr.HeadSHA == receipt.HeadSHA) ||
			(receipt.Ref != "" && (pr.BaseRef == receipt.Ref || (pr.HeadRepositoryID == receipt.RepositoryID && pr.HeadRef == receipt.Ref))) {
			matched[pr.Number] = true
		}
	}
	var out []int
	for n := range matched {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

// Inbox is the future durable SQLite write boundary. Persist must atomically
// key by source (GitHub) and canonical DeliveryID, compare repository, event
// and body SHA for duplicate identity, return ErrConflict for changed content,
// and return success only AFTER commit. The process must retain receipt hints
// for pending work across restart; do not treat an in-memory map as durable.
type Inbox interface {
	Persist(context.Context, Receipt) (inserted bool, err error)
}

// Admission is only the transport ACK disposition; never merge authority.
type Admission uint8

const (
	// NotAcknowledged means no transport success may be returned.
	NotAcknowledged Admission = iota
	// Accepted means a new receipt was committed.
	Accepted
	// Duplicate means the exact receipt was already committed.
	Duplicate
)

// Receive is a network-free ingress entry point. A future adapter may ACK and
// wake the existing queue on Accepted or Duplicate, never on a store error.
// Wake on duplicate is intentional: it may recover a lost post-commit wake.
// No scheduler, timer, process start, network call or merge is implemented.
func Receive(ctx context.Context, inbox Inbox, secret string, repositoryID int64, headers Headers, body []byte) (Admission, error) {
	receipt, err := Verify(secret, repositoryID, headers, body)
	if err != nil {
		return NotAcknowledged, err
	}
	if inbox == nil {
		return NotAcknowledged, ErrInvalid
	}
	inserted, err := inbox.Persist(ctx, receipt)
	if err != nil {
		return NotAcknowledged, err
	}
	if inserted {
		return Accepted, nil
	}
	return Duplicate, nil
}
