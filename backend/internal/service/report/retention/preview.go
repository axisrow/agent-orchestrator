// Package retention previews report eligibility without scheduling or deleting.
// Host logs, transcripts and archives have independent policies.
package retention

import (
	"context"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/cdc"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// Publication identifies one immutable result at the contract's destination.
// Destination includes the repository and issue (or other durable channel).
type Publication struct {
	ReportID, TaskID, RunID, Destination, Digest string
}

// Evidence must come from the trusted result verifier (#577), never the worker.
// Accepted covers the whole current contract. ReferencesClear includes active
// follow-ups and the latest report of an open session. Unknown facts stay false.
type Evidence struct {
	Accepted, Read, ReferencesClear bool
	Expected                        Publication
	ReceiptID                       string
	Published                       Publication
}

// Readback fetches the current object by durable receipt ID, independently
// of the stored publication. A missing object or unavailable source must fail.
type Readback func(context.Context, string) (Publication, error)

type Candidate struct {
	Report domain.ReportRecord
	Proof  Evidence
}

type Decision struct {
	ReportID string
	Reason   string
}

// Preview evaluates at most one CDC-sized batch per invocation. Resume at
// input[len(decisions):]. No default age, size eviction or background loop.
// The caller supplies the explicit report policy and a fresh evidence snapshot.
func Preview(ctx context.Context, input []Candidate, now time.Time, keep time.Duration, readback Readback) []Decision {
	batch := input[:min(len(input), int(cdc.DefaultRetentionBatch))]
	out := make([]Decision, 0, len(batch))
	for _, c := range batch {
		if ctx.Err() != nil {
			break
		}
		out = append(out, Decision{c.Report.ID, reason(ctx, c, now, keep, readback)})
	}
	return out
}

func reason(ctx context.Context, c Candidate, now time.Time, keep time.Duration, readback Readback) string {
	r, p := c.Report, c.Proof
	switch {
	case keep <= 0 || now.IsZero():
		return "policy_unknown"
	case r.DeliveryState != domain.ReportAcknowledged:
		return "not_acknowledged"
	case r.Validate() != nil || r.ClaimedAt.Before(r.CreatedAt) || r.AcknowledgedAt.Before(r.ClaimedAt):
		return "invalid_report"
	case !r.AcknowledgedAt.Before(now.Add(-keep)):
		return "within_retention"
	case !p.Read:
		return "read_unverified"
	case !p.ReferencesClear:
		return "references_unresolved"
	case !p.Accepted:
		return "contract_unverified"
	}
	e := p.Expected
	for _, field := range []string{e.ReportID, e.TaskID, e.RunID, e.Destination, e.Digest, p.ReceiptID} {
		if strings.TrimSpace(field) == "" {
			return "missing_proof"
		}
	}
	if e.ReportID != r.ID || p.Published != e {
		return "receipt_mismatch"
	}
	if readback == nil {
		return "readback_unavailable"
	}
	got, err := readback(ctx, p.ReceiptID)
	if err != nil || ctx.Err() != nil {
		return "readback_unavailable"
	}
	if got != e {
		return "readback_mismatch"
	}
	return "eligible"
}
