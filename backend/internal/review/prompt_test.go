package review

import (
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestReviewTextsIncludesMultiPRQueue(t *testing.T) {
	spec := launchSpec()
	spec.ReviewSessionID = "review-1"
	spec.LaunchID = "launch-1"
	spec.RunID = "run-2"
	spec.PRURL = "https://github.com/o/r/pull/2"
	spec.TargetSHA = "sha2"
	spec.ReviewIndex = 1
	spec.ReviewQueue = []ports.ReviewTask{
		{RunID: "run-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1"},
		{RunID: "run-2", PRURL: "https://github.com/o/r/pull/2", TargetSHA: "sha2"},
	}

	prompt, _ := reviewTexts(spec)
	for _, want := range []string{
		"AO created 2 review tasks",
		"--run <run-id> --started --review-session review-1 --launch launch-1",
		"Review every queued PR, submitting each result with its own run id",
		"Complete every review task in the queue autonomously",
		"Do not ask the user whether to continue to the next PR",
		"* 1. https://github.com/o/r/pull/1 (head commit sha1, run run-1)",
		"* 2. https://github.com/o/r/pull/2 (head commit sha2, run run-2)",
		"ao review submit",
		"--body -",
		"--comment-path",
		"one command per queued PR",
		"Never post to GitHub yourself",
		"Never use a heredoc",
		"single-line finding",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
	for _, legacy := range []string{"gh api", "--reviews -", "githubReviewId"} {
		if strings.Contains(prompt, legacy) {
			t.Fatalf("prompt still references legacy contract %q:\n%s", legacy, prompt)
		}
	}
}

func TestReviewSystemPromptOverridesInheritedHygieneRules(t *testing.T) {
	system := reviewSystemPrompt()
	for _, want := range []string{
		"there is no human in this session to approve anything",
		"those rules do not apply in this sandbox",
		"emit it exactly as the task shows",
		"it is the only channel that can deliver the review",
	} {
		if !strings.Contains(system, want) {
			t.Fatalf("system prompt missing %q:\n%s", want, system)
		}
	}
}

// The worker hears about a review only through the reviewer's inline GitHub
// comments, each forwarded as a required change. Required findings must be
// inline, and optional suggestions must not be.
func TestReviewPromptRequiresInlineCommentsForRequiredChanges(t *testing.T) {
	prompt, system := reviewTexts(LaunchSpec{WorkerID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", RunID: "run-1"})
	if !strings.Contains(prompt, "implementation pull request(s) owned by worker session mer-1") || !strings.Contains(system, "implementation PRs owned by an AO worker") {
		t.Fatalf("native review prompts must identify their owned implementation scope:\n%s\n%s", prompt, system)
	}
	for _, want := range []string{
		"The worker receives only your inline findings, never the summary",
		"Put every finding that requires a change in an inline finding",
		"including design-level findings",
		"Leave optional or nice-to-have suggestions out of the inline findings",
		"Omit the `--comment-*` flags entirely when nothing needs to change.",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("review prompt missing %q:\n%s", want, prompt)
		}
	}
	if !strings.Contains(system, "Every finding that requires a change must be its own inline finding") {
		t.Fatalf("reviewer system prompt must require inline findings:\n%s", system)
	}
	if strings.Contains(prompt, "omit the field for a review with no inline comments") {
		t.Fatalf("review prompt still makes inline comments optional:\n%s", prompt)
	}
}

// The reviewer must verify candidates before posting them (port of upstream
// #6477 evidence rules) and must stay on the native submit channel: the old
// direct GitHub publication path must not come back.
func TestReviewPromptRequiresEvidenceRulesAndNativeSubmit(t *testing.T) {
	prompt, system := reviewTexts(LaunchSpec{WorkerID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "sha1", RunID: "run-1"})
	for _, want := range []string{
		"use its queued head commit as the review target",
		"do not substitute the working tree, local HEAD, or a newer PR head for the queued commit",
		"git diff <base-sha>...<head-commit-from-queue>",
		"[P1] for an urgent defect, [P2] for a defect that should be fixed, or [P0] only for an unconditional critical failure",
		"trigger, observed code path, and consequence",
		"In the summary body, name the reviewed commit",
		"Never claim to have run tests, or treat passing CI as proof that no bugs remain",
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("review prompt missing evidence rule %q:\n%s", want, prompt)
		}
	}
	for _, want := range []string{
		"An empty findings list after inspecting the change is a valid result.",
		"Before posting each candidate, verify all of these:",
		"The change causes the issue.",
		"A concrete input or condition reaches it.",
		"The consequence matters to correctness, security, reliability, or performance.",
		"Look for a counterexample to your claim and discard candidates that the evidence contradicts.",
		"Merge candidates with the same root cause into one finding per review.",
		"Recheck available earlier findings against the current task's target; conversation history is not proof.",
		"Do not report a pre-existing issue unless the change makes it worse",
	} {
		if !strings.Contains(system, want) {
			t.Fatalf("reviewer system prompt missing evidence rule %q:\n%s", want, system)
		}
	}
	if !strings.Contains(prompt, "ao review submit") || !strings.Contains(prompt, "Never post to GitHub yourself") {
		t.Fatalf("review prompt must keep the native submit channel:\n%s", prompt)
	}
	for _, banned := range []string{"gh api --method POST repos", "commit_id", `\"event\": \"COMMENT\"`} {
		if strings.Contains(prompt, banned) {
			t.Fatalf("review prompt resurrects the direct GitHub publication path (%q):\n%s", banned, prompt)
		}
	}
}

// Both standalone surfaces — plain and bot — share the same evidence
// discipline, keep the native submit channel and the exact supplied
// head/base, and neither asks for a checkout the diff-only surface lacks.
func TestReviewStandaloneAndBotPromptsCarryEvidenceRules(t *testing.T) {
	base := "b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0"
	diffOnly := LaunchSpec{WorkerID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1", RunID: "run-1", Standalone: &StandaloneTarget{BaseSHA: base, Diff: "+fmt.Println(x)"}}
	prompt, system := reviewTexts(diffOnly)
	if !strings.Contains(prompt, "at head a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1 against base "+base) || !strings.Contains(prompt, "There is no checkout") {
		t.Fatalf("standalone prompt must pin the exact supplied head/base and stay diff-only:\n%s", prompt)
	}
	if !strings.Contains(prompt, "ao review submit") {
		t.Fatalf("standalone prompt must keep the native submit channel:\n%s", prompt)
	}
	for _, want := range []string{
		"Before posting each candidate, verify all of these:",
		"Look for a counterexample to your claim and discard candidates that the evidence contradicts.",
		"Merge candidates with the same root cause into one finding per review.",
		"Recheck available earlier findings against the current task's target; conversation history is not proof.",
		"style preferences, speculative hardening, conventions, and mechanical checks already enforced by CI alone are not required changes",
		"Do not report a pre-existing issue unless the change makes it worse and you can explain how.",
	} {
		if !strings.Contains(system, want) {
			t.Fatalf("standalone system prompt missing evidence rule %q:\n%s", want, system)
		}
	}
	if strings.Contains(system, "Read the changed code in context") {
		t.Fatalf("diff-only system prompt must not require a checkout:\n%s", system)
	}

	bot := LaunchSpec{WorkerID: "mer-1", PRURL: "https://github.com/o/r/pull/1", TargetSHA: "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1", RunID: "run-1", Standalone: &StandaloneTarget{BaseSHA: base, Diff: "+fmt.Println(x)", Bot: true}}
	botPrompt, botSystem := reviewTexts(bot)
	for _, want := range []string{
		`coverage "incomplete"`,
		"Severity must be critical, high or medium",
		"Never invent evidence.",
		"--comment-body",
		"ao review submit",
	} {
		if !strings.Contains(botPrompt, want) {
			t.Fatalf("bot prompt lost its strict JSON contract piece %q:\n%s", want, botPrompt)
		}
	}
	for _, want := range []string{
		"Before posting each candidate, verify all of these:",
		"Look for a counterexample to your claim",
		"Recheck available earlier findings",
		"conversation history is not proof",
	} {
		if !strings.Contains(botSystem, want) {
			t.Fatalf("bot system prompt missing evidence rule %q:\n%s", want, botSystem)
		}
	}
}
