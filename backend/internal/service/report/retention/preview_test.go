package retention

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/cdc"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

const window = 90 * 24 * time.Hour

func fixture(now time.Time) Candidate {
	at := now.Add(-window - time.Hour)
	pub := Publication{"report", "task", "run", "repo/issues/7", "digest"}
	return Candidate{
		Report: domain.ReportRecord{
			ID: pub.ReportID, SessionID: "worker", ProjectID: "project", Message: "result", RepeatCount: 1,
			CreatedAt: at, AvailableAt: at, ClaimToken: "batch", ClaimedAt: at,
			AcknowledgedAt: at, DeliveryState: domain.ReportAcknowledged,
		},
		Proof: Evidence{Accepted: true, Read: true, ReferencesClear: true, Expected: pub, ReceiptID: "comment-9", Published: pub},
	}
}

func TestPreviewProtectsUnverifiedResults(t *testing.T) {
	now := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, want string
		change     func(*Candidate)
	}{
		{"pending", "not_acknowledged", func(c *Candidate) {
			c.Report.DeliveryState = domain.ReportPending
			c.Report.ClaimToken = ""
			c.Report.ClaimedAt = time.Time{}
			c.Report.AcknowledgedAt = time.Time{}
		}},
		{"claimed", "not_acknowledged", func(c *Candidate) {
			c.Report.DeliveryState = domain.ReportClaimed
			c.Report.AcknowledgedAt = time.Time{}
		}},
		{"stale", "not_acknowledged", func(c *Candidate) { c.Report.DeliveryState = domain.ReportStale }},
		{"unknown state", "not_acknowledged", func(c *Candidate) { c.Report.DeliveryState = "unknown" }},
		{"missing ack", "invalid_report", func(c *Candidate) { c.Report.AcknowledgedAt = time.Time{} }},
		{"exact cutoff", "within_retention", func(c *Candidate) { c.Report.AcknowledgedAt = now.Add(-window) }},
		{"recent ack", "within_retention", func(c *Candidate) { c.Report.AcknowledgedAt = now }},
		{"unread", "read_unverified", func(c *Candidate) { c.Proof.Read = false }},
		{"live follow-up", "references_unresolved", func(c *Candidate) { c.Proof.ReferencesClear = false }},
		{"unknown contract", "contract_unverified", func(c *Candidate) { c.Proof.Accepted = false }},
		{"missing receipt", "missing_proof", func(c *Candidate) { c.Proof.ReceiptID = " " }},
		{"other report", "receipt_mismatch", func(c *Candidate) { c.Report.ID = "another" }},
		{"stale run", "receipt_mismatch", func(c *Candidate) { c.Proof.Published.RunID = "old" }},
		{"wrong issue", "receipt_mismatch", func(c *Candidate) { c.Proof.Published.Destination = "repo/issues/8" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := fixture(now)
			tc.change(&c)
			got := Preview(t.Context(), []Candidate{c}, now, window, func(context.Context, string) (Publication, error) {
				t.Fatal("unexpected readback")
				return Publication{}, nil
			})
			if len(got) != 1 || got[0].Reason != tc.want {
				t.Fatalf("got %v, want %s", got, tc.want)
			}
		})
	}
}

func TestPreviewRechecksPublicationWithoutMutation(t *testing.T) {
	now := time.Now()
	input := []Candidate{fixture(now)}
	pub := input[0].Proof.Published
	var err error
	calls := 0
	read := func(_ context.Context, id string) (Publication, error) {
		calls++
		if id != "comment-9" {
			t.Fatal(id)
		}
		return pub, err
	}
	check := func(keep time.Duration, fn Readback, want string) {
		t.Helper()
		got := Preview(t.Context(), input, now, keep, fn)
		if !slices.Equal(got, []Decision{{"report", want}}) {
			t.Fatalf("got %v, want %s", got, want)
		}
	}
	check(0, read, "policy_unknown")
	check(window, nil, "readback_unavailable")
	check(window, read, "eligible")
	check(window, read, "eligible")
	err = errors.New("offline")
	check(window, read, "readback_unavailable")
	err = nil
	pub.Digest = "changed"
	check(window, read, "readback_mismatch")
	if calls != 4 || !reflect.DeepEqual(input, []Candidate{fixture(now)}) {
		t.Fatalf("readbacks=%d or input modified", calls)
	}
}

func TestPreviewBoundsWork(t *testing.T) {
	in := make([]Candidate, cdc.DefaultRetentionBatch+1)
	now := time.Now()
	got := Preview(t.Context(), in, now, window, nil)
	if len(got) != len(in)-1 || len(Preview(t.Context(), in[len(got):], now, window, nil)) != 1 {
		t.Fatal("batch bound or resume failed")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if len(Preview(ctx, in, now, window, nil)) != 0 {
		t.Fatal("processed after cancellation")
	}
}
