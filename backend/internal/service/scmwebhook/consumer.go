package scmwebhook

import (
	"context"
	"errors"
	"strings"
	"time"
)

const (
	maxWakeClaims = 16
	refreshLease  = time.Minute
)

// ErrInboxUnavailable denotes an unsuccessful durable claim or settlement.
// The result is deliberately generic; storage/provider errors are not sent to
// a remote caller or treated as workflow evidence.
var ErrInboxUnavailable = errors.New("webhook inbox unavailable")

// Claim identifies a single leased attempt. The token is storage fencing only.
type Claim struct {
	Receipt        Receipt
	Token          string
	LeaseExpiresAt time.Time
}

// ClaimStore extends the ingress store with explicit, fenced processing.
// A failed or uncertain refresh retains its lease until a later explicit
// event or recovery wake; it must not be immediately re-claimed in a loop.
type ClaimStore interface {
	Claim(context.Context, time.Duration) (Claim, bool, error)
	Complete(context.Context, Claim) (bool, error)
	Release(context.Context, Claim) (bool, error)
}

// RefreshEvidence reports a completed authoritative read only. A successful
// fresh observation may still contain failing or pending checks. It is not
// permission to merge, and a fresh observation must not be manufactured
// from webhook payload fields.
type RefreshEvidence struct {
	RepositoryID int64
	Number       int
	ProviderPRID string
	HeadSHA      string
	BaseSHA      string
	Known        bool
}

// RefreshReader is an inert read-only seam for the future actual SCM source.
// No credential, provider, merge or workflow side-effect adapter is wired.
// A successful Tracked read with zero matches means no owned target.
type RefreshReader interface {
	Tracked(context.Context, int64) ([]TrackedPullRequest, error)
	Refresh(context.Context, int64, int) (RefreshEvidence, error)
}

// WakeResult summarizes one bounded pass. More indicates the claim limit
// was reached, not a timer or a mandate to poll. A future existing coordinator
// may continue this explicit wake, and must not schedule idle periodic scans.
type WakeResult struct {
	Claimed   int
	Completed int
	Deferred  int
	More      bool
}

// Consumer runs synchronous event-triggered passes on a caller-owned
// coordinator. It starts no goroutine, timer, polling or network operation.
// The channel serializes simultaneous Wake/Recover calls without losing a
// committed delivery that arrives between the last claim and pass completion.
type Consumer struct {
	inbox     ClaimStore
	reader    RefreshReader
	gate      chan struct{}
	maxClaims int
	lease     time.Duration
	clock     func() time.Time
}

// NewConsumer creates an inert consumer; no work starts until an explicit Wake.
func NewConsumer(inbox ClaimStore, reader RefreshReader) *Consumer {
	c := &Consumer{inbox: inbox, reader: reader, gate: make(chan struct{}, 1), maxClaims: maxWakeClaims, lease: refreshLease, clock: time.Now}
	c.gate <- struct{}{}
	return c
}

// Recover is a single explicit startup or reconnect pass. Claims that remain
// leased are not stolen; pending or expired claims are selected by the store.
func (c *Consumer) Recover(ctx context.Context) (WakeResult, error) {
	return c.Wake(ctx)
}

// Wake consumes a bounded set of committed hints. It acknowledges processing
// only after all known targets were refreshed and the fenced Complete commit
// succeeded. It retains failed/unknown/partially read claims for a later
// explicit event, never retries the same failed claim in this pass.
func (c *Consumer) Wake(ctx context.Context) (WakeResult, error) {
	var out WakeResult
	if c == nil || c.inbox == nil || c.reader == nil || c.gate == nil || c.maxClaims <= 0 {
		return out, ErrInboxUnavailable
	}
	select {
	case <-ctx.Done():
		return out, ctx.Err()
	case <-c.gate:
	}
	defer func() { c.gate <- struct{}{} }()
	seen := make(map[string]bool, c.maxClaims)
	for out.Claimed < c.maxClaims {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		claim, ok, err := c.inbox.Claim(ctx, c.lease)
		if err != nil {
			return out, ErrInboxUnavailable
		}
		if !ok {
			return out, nil
		}
		out.Claimed++
		if claim.Token == "" || claim.Receipt.DeliveryID == "" || claim.Receipt.RepositoryID <= 0 || !claim.LeaseExpiresAt.After(c.clock()) {
			out.Deferred++
			return out, ErrInboxUnavailable
		}
		if seen[claim.Receipt.DeliveryID] {
			// A long refresh may have let its lease expire during this pass.
			// Stop rather than repeat a failed delivery; keep the fresh lease
			// for a later explicit event, with no autonomous retry.
			out.Deferred++
			return out, nil
		}
		seen[claim.Receipt.DeliveryID] = true
		if err := ctx.Err(); err != nil {
			// Cancellation occurred before any refresh. Release this precise
			// lease with bounded cleanup, then return without another claim.
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			applied, releaseErr := c.inbox.Release(cleanup, claim)
			cancel()
			out.Deferred++
			if releaseErr != nil || !applied {
				return out, ErrInboxUnavailable
			}
			return out, err
		}
		// Deadline bounds the current read only, never starts a retry or wake.
		readCtx, cancel := context.WithDeadline(ctx, claim.LeaseExpiresAt)
		handled := c.refresh(readCtx, claim.Receipt)
		cancel()
		if !handled || ctx.Err() != nil || !claim.LeaseExpiresAt.After(c.clock()) {
			out.Deferred++
			// A read may have happened. Do NOT release for immediate retry;
			// keep the claim until expiry and let later explicit wakes recover.
			if err := ctx.Err(); err != nil {
				return out, err
			}
			continue
		}
		applied, err := c.inbox.Complete(ctx, claim)
		if err != nil || !applied {
			out.Deferred++
			return out, ErrInboxUnavailable
		}
		out.Completed++
	}
	out.More = true
	return out, nil
}

func (c *Consumer) refresh(ctx context.Context, r Receipt) bool {
	tracked, err := c.reader.Tracked(ctx, r.RepositoryID)
	if err != nil || ctx.Err() != nil {
		return false
	}
	allKnown := true
	for _, number := range Targets(r, tracked) {
		if ctx.Err() != nil {
			return false
		}
		fresh, err := c.reader.Refresh(ctx, r.RepositoryID, number)
		if err != nil || !fresh.Known || fresh.RepositoryID != r.RepositoryID || fresh.Number != number ||
			strings.TrimSpace(fresh.ProviderPRID) == "" || !validSHA(fresh.HeadSHA) || !validSHA(fresh.BaseSHA) {
			allKnown = false
		}
	}
	return allKnown && ctx.Err() == nil
}
