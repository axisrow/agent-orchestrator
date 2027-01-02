package pr

import (
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestOrdinaryRecordedPolicyIsExplicitAndNeverFallsBack(t *testing.T) {
	for _, name := range []string{"exact", "missing policy", "disabled policy", "foreign grant", "strict mode", "review label absent", "QA label absent"} {
		t.Run(name, func(t *testing.T) {
			f := newAutomaticTestFixture()
			c := f.controller(t)
			snapshot, err := f.source(t.Context(), f.input.Scope, f.now)
			if err != nil {
				t.Fatal(err)
			}
			binding := snapshot.Bindings[f.first.Revision]
			c.recordedQA = &ordinaryStoredQAPolicy{Enabled: true, InternalReview: true, Grant: *binding.Grant}
			switch name {
			case "missing policy":
				c.recordedQA = nil
			case "disabled policy":
				c.recordedQA.Enabled = false
			case "foreign grant":
				c.recordedQA.Grant.Revision = "different-policy"
			case "strict mode":
				c.mode = automaticMergeStrictIntegration
			}
			f.editCheck = func(set *domain.WorkflowCheckSet, _ int32) {
				for i := range set.Checks {
					switch set.Checks[i].Kind {
					case checkReview:
						if name != "review label absent" {
							set.Checks[i].Reason = "ao_review_recorded_operational"
							set.Checks[i].EvidenceIDs = []string{"review-1", "recorded-review:fixture"}
						}
					case checkQA:
						if name != "QA label absent" {
							set.Checks[i].Reason = "qa_pass_recorded_operational"
							set.Checks[i].EvidenceIDs = []string{"qa-1", "recorded-qa:fixture"}
						}
					}
				}
			}
			got, err := c.run(t.Context(), f.input.Scope, "ordinary-policy")
			if name == "exact" {
				if err != nil || !got.Attempted || f.writes.Load() != 1 || f.journal.pending == nil {
					t.Fatalf("explicit exact grant refused: %+v %v", got, err)
				}
				again, err := c.run(t.Context(), f.input.Scope, "duplicate")
				if err != nil || again.Attempted || f.writes.Load() != 1 {
					t.Fatalf("duplicate recorded event wrote: %+v %v", again, err)
				}
			} else if err != nil || got.Attempted || f.writes.Load() != 0 || f.journal.reservations != 0 {
				t.Fatalf("unconfigured recorded evidence passed: %+v %v", got, err)
			}
		})
	}
}
