package domain

import (
	"strings"
	"testing"
	"time"
)

func TestReportDeliveryEnvelopeRoundTrip(t *testing.T) {
	message := WrapReportDelivery("report-batch:abc_123", "Reports since your previous turn:\ncomplete")
	if got, ok := ReportDeliveryID(message); !ok || got != "report-batch:abc_123" {
		t.Fatalf("ReportDeliveryID() = %q, %v", got, ok)
	}
	for _, invalid := range []string{
		`<ao-report-delivery id="bad value">x`,
		`<ao-report-delivery id="bad\"value">x`,
		"ordinary prompt",
	} {
		if got, ok := ReportDeliveryID(invalid); ok {
			t.Fatalf("ReportDeliveryID(%q) = %q, true", invalid, got)
		}
	}
}

func TestValidateReportContent(t *testing.T) {
	pr := "https://github.com/owner/repo/pull/42"
	tests := []struct {
		name          string
		state         ReportState
		note, message string
		outputs       []ReportOutput
		wantErr       bool
	}{
		{name: "free form", message: strings.Repeat("界", 1000)},
		{name: "output only", outputs: []ReportOutput{{Kind: ReportOutputArtifact, Reference: "opaque://anything"}, {Kind: ReportOutputPRCreated, Reference: pr}, {Kind: ReportOutputPRReviewed, Reference: pr}}},
		{name: "state only", state: ReportCheckpoint, note: "checkpoint"},
		{name: "state and outputs", state: ReportDone, note: "finished", outputs: []ReportOutput{{Kind: ReportOutputArtifact, Reference: "result"}}},
		{name: "empty", wantErr: true},
		{name: "message with artifact output", message: "message", outputs: []ReportOutput{{Kind: ReportOutputArtifact, Reference: "result"}}},
		{name: "message with created PR output", message: "message", outputs: []ReportOutput{{Kind: ReportOutputPRCreated, Reference: pr}}, wantErr: true},
		{name: "note without state", note: "note", outputs: []ReportOutput{{Kind: ReportOutputArtifact, Reference: "result"}}, wantErr: true},
		{name: "state missing note", state: ReportDone, wantErr: true},
		{name: "unknown state", state: "working", note: "note", wantErr: true},
		{name: "long message", message: strings.Repeat("x", 1001), wantErr: true},
		{name: "long note", state: ReportStuck, note: strings.Repeat("x", 1001), wantErr: true},
		{name: "empty artifact", outputs: []ReportOutput{{Kind: ReportOutputArtifact}}, wantErr: true},
		{name: "invalid created PR", outputs: []ReportOutput{{Kind: ReportOutputPRCreated, Reference: "https://example.com/o/r/pull/1"}}, wantErr: true},
		{name: "invalid reviewed PR", outputs: []ReportOutput{{Kind: ReportOutputPRReviewed, Reference: "git://github.com/o/r/pull/1"}}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateReportContent(tc.state, tc.note, tc.message, tc.outputs)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
		})
	}
}

func TestReportRecordValidatesSettlementDeadline(t *testing.T) {
	now := time.Date(2026, 9, 7, 1, 2, 3, 0, time.UTC)
	rec := ReportRecord{ID: "rpt_1", SessionID: "worker", ProjectID: "ao", State: ReportDone, Note: "done", CreatedAt: now, DeliveryState: ReportPending, AvailableAt: now.Add(ReportSettlementWindow), SettlementDeadline: now.Add(ReportSettlementWindow), RepeatCount: 1}
	if err := rec.Validate(); err != nil {
		t.Fatal(err)
	}
	rec.SettlementDeadline = time.Time{}
	if err := rec.Validate(); err == nil {
		t.Fatal("expected missing settlement deadline to fail")
	}
}

func TestCoordinationDeliveryIDInsidePasteEnvelope(t *testing.T) {
	batch := "report-batch:rpt_2eb7cf6b-eda1-41e5-af37-79d7db88f3ec"
	wrapped := "  <pasted_content id=\"a656\"> " + WrapReportDelivery(batch, "body") + " </pasted_content>"
	id, ok := CoordinationDeliveryID(wrapped)
	if !ok || id != batch {
		t.Fatalf("CoordinationDeliveryID(wrapped) = %q, %v; want %q", id, ok, batch)
	}

	// A marker beyond the scan head is quoted prompt content, not a delivery.
	deep := "intro " + strings.Repeat("x", reportDeliveryScanHead) + WrapReportDelivery(batch, "body")
	if got, ok := CoordinationDeliveryID(deep); ok {
		t.Fatalf("deep marker parsed as %q, want refusal", got)
	}

	// Forbidden id characters stay rejected wherever the marker sits.
	hostile := "<pasted_content> " + WrapReportDelivery("bad id;drop table", "body")
	if got, ok := CoordinationDeliveryID(hostile); ok {
		t.Fatalf("hostile id parsed as %q, want refusal", got)
	}

	if !IsAOCoordinationPrompt(wrapped) {
		t.Fatal("wrapped report prompt not classified as coordination")
	}
	if !IsAOCoordinationPrompt("<pasted_content id=\"a1\"> <ao-handoff-request switch-id=\"s\">") {
		t.Fatal("wrapped handoff prompt not classified as coordination")
	}
	if IsAOCoordinationPrompt("plain user question about <ao-report-delivery> internals") {
		t.Fatal("ordinary question classified as coordination")
	}
}

func TestCoordinationDeliveryIDUsesOuterEnvelope(t *testing.T) {
	for _, message := range []string{
		WrapSessionDelivery("current", WrapReportDelivery("old", "quoted")),
		WrapReportDelivery("current", WrapSessionDelivery("old", "quoted")),
	} {
		wrapped := `<pasted_content id="a656">` + message + "</pasted_content>"
		if id, ok := CoordinationDeliveryID(wrapped); !ok || id != "current" {
			t.Errorf("outer delivery = %q, %v for %q", id, ok, wrapped)
		}
	}
}

func TestCoordinationDeliveryIDRejectsQuotedMarkers(t *testing.T) {
	for _, envelope := range []string{WrapSessionDelivery("old", "body"), WrapReportDelivery("old", "body")} {
		if id, ok := CoordinationDeliveryID("<pasted_content>\n" + envelope + "</pasted_content>"); !ok || id != "old" {
			t.Fatalf("bare paste header lost delivery: %q, %v", id, ok)
		}
		for _, prompt := range []string{
			"Цитата: " + envelope,
			`<pasted_content id="a656">Цитата: ` + envelope + "</pasted_content>",
			"quote: <pasted_content>" + envelope + "</pasted_content>",
			"<pasted_content_extra>" + envelope,
		} {
			if id, ok := CoordinationDeliveryID(prompt); ok || id != "" || IsAOCoordinationPrompt(prompt) {
				t.Errorf("quoted prompt %q classified as delivery %q", prompt, id)
			}
		}
	}
}
