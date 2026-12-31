package stateaudit

import (
	"strings"
	"testing"
)

const screenRule = "──────────────────────────────────────────────────────────────────────"

const (
	activeStatus = "✻ Jitterbugging… (19m 47s · ↓ 63.4k tokens)"
	idleStatus   = "✻ Baked for 38m 46s · done 8:24 AM"
	activeFooter = "⏵⏵ auto mode on (shift+tab to cycle) · esc to interrupt · ← 2 agents"
	idleFooter   = "⏵⏵ auto mode on (shift+tab to cycle) · ← 2 agents"
)

// claudeViewport is the bottom of a Claude Code 2.1.x viewport as it renders
// with a statusline between the composer and the provider footer.
func claudeViewport(transcript, status, composer, footer string) string {
	var b strings.Builder
	for _, row := range strings.Split(transcript, "\n") {
		if row != "" {
			b.WriteString(row + "\n")
		}
	}
	b.WriteString(status + "\n" + screenRule + "\n" + composer + "\n" + screenRule + "\n")
	b.WriteString("  model max 229.2k CR:228.0k (99.5%) Tr:1 ↻0\n")
	b.WriteString("  ~/work/demo ⎇ main 𖠰 a I:230.5k O:63.4k T:7.6M\n")
	if footer != "" {
		b.WriteString("  " + footer + "\n")
	}
	return b.String()
}

func idleViewport(transcript string) string {
	return claudeViewport(transcript, idleStatus, "❯ ", idleFooter)
}

func activeViewport(transcript string) string {
	return claudeViewport(transcript, activeStatus, "❯ ", activeFooter)
}

// Limited-run banners as Claude Code prints them: the resend advice, and the
// usage limit a gateway reports with its own code and reset time.
const (
	resendBanner = "⏺ API Error: Request rejected (429) · Resend your message to try again"
	limitBanner  = "⏺ API Error: Request rejected (429) · [1308][Usage limit reached for 5 hour. Your limit will reset at 7:00 PM]"
	serverBanner = "⏺ API Error: 500 {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"Internal server error\"}}"
	loginBanner  = "⏺ Login expired · Please run /login"
	// quotedBanner is the same error inside a tool result row.
	quotedBanner = "  ⎿  API Error: Request rejected (429) · Resend your message to try again"
)

// screenFixtures is the audit's own labeled screen set. It is deliberately not
// shared with the detector's tests: a fixture here is what a person would see
// in the terminal, labeled with what it means, not what any matcher returns.
var screenFixtures = []struct {
	label   string
	harness string
	screen  string
	want    Observed
}{
	{
		label:  "active turn: interrupt hint in the footer under statusline rows",
		screen: activeViewport("⏺ Bash(go test ./...)\n  ⎿  Running…"),
		want:   Observed{State: StateWorking, Code: codeActiveTurn},
	},
	{
		label:  "active turn: interrupt hint in the spinner row",
		screen: "✻ Generating… (esc to interrupt · 2s)\n" + screenRule + "\n❯\n" + screenRule,
		want:   Observed{State: StateWorking, Code: codeActiveTurn},
	},
	{
		label: "active turn: footer hint wrapped on a narrow pane",
		screen: claudeViewport("", activeStatus, "❯ ", "") +
			"  ⏵⏵ auto mode on (shift+tab to cycle) · esc to\n  interrupt · ← 2 agents",
		want: Observed{State: StateWorking, Code: codeActiveTurn},
	},
	{
		label:  "active turn printing synthetic 429 test text in tool output",
		screen: activeViewport("⏺ Bash(go test -run 429)\n" + quotedBanner + "\n  ⎿  --- PASS: TestLimitBanner (0.00s)"),
		want:   Observed{State: StateWorking, Code: codeActiveTurn},
	},
	{
		label:  "historical 429 banner cleared by a new running turn",
		screen: limitBanner + "\n❯ quota is back, continue\n⏺ Checking the mergeability again.\n✻ Resending… (esc to interrupt · 2s)\n" + screenRule + "\n❯\n" + screenRule,
		want:   Observed{State: StateWorking, Code: codeActiveTurn},
	},
	{
		label:  "idle after a finished turn that delivered its report",
		screen: idleViewport("❯ audit the states\n⏺ Report sent. Two terminals could not be read.\n  1. One host is gone\n  2. One screen was empty"),
		want:   Observed{State: StateIdle, Code: codeIdleComposer},
	},
	{
		label:  "historical 429 banner cleared by a new finished turn",
		screen: idleViewport(limitBanner + "\n❯ quota is back, continue\n⏺ Done — the remaining tests pass."),
		want:   Observed{State: StateIdle, Code: codeIdleComposer},
	},
	{
		label:  "finished turn whose earlier tool output quotes a 429 banner",
		screen: idleViewport("⏺ Bash(go test)\n" + quotedBanner + "\n  ⎿  ok  \texample.com/demo/pkg\t0.5s\n⏺ All fixtures pass."),
		want:   Observed{State: StateIdle, Code: codeIdleComposer},
	},
	{
		label:  "finished turn whose summary only mentions the banner",
		screen: idleViewport("❯ continue\n⏺ Added a fixture for the 429 banner.\n  It asserts the resend advice is not required."),
		want:   Observed{State: StateIdle, Code: codeIdleComposer},
	},
	{
		label:  "idle with an unsent draft in the composer",
		screen: claudeViewport("⏺ Ready when you are.", idleStatus, "❯ yes, take 500 and 495", idleFooter),
		want:   Observed{State: StateIdle, Code: codeIdleDraft},
	},
	{
		label:  "idle composer holding a dim placeholder suggestion",
		screen: claudeViewport("⏺ Ready.", idleStatus, "❯ \x1b[2mTry \"run the tests\"\x1b[22m", idleFooter),
		want:   Observed{State: StateIdle, Code: codeIdleComposer},
	},
	{
		label:  "current 429 usage-limit banner without the resend advice",
		screen: idleViewport("❯ finish the migration and open the PR\n" + limitBanner),
		want:   Observed{State: StateNeedsInput, Code: codeLimitBanner},
	},
	{
		label:  "current 429 banner with the resend advice",
		screen: idleViewport("❯ merge the stack\n" + resendBanner),
		want:   Observed{State: StateNeedsInput, Code: codeLimitBanner},
	},
	{
		label: "current 429 banner wrapped on a narrow pane",
		screen: idleViewport("❯ finish the migration\n⏺ API Error: Request\n" +
			"  rejected (429) · [1308][Usage limit reached for 5 hour. Your limit will reset at 7:00 PM]"),
		want: Observed{State: StateNeedsInput, Code: codeLimitBanner},
	},
	{
		label:  "current 429 banner with a staged draft under it",
		screen: claudeViewport(resendBanner, "✻ Worked for 12s", "❯ continue the review", idleFooter),
		want:   Observed{State: StateNeedsInput, Code: codeLimitBanner},
	},
	{
		label:  "current API error that is not a limit",
		screen: idleViewport("❯ summarize the diff\n" + serverBanner),
		want:   Observed{State: StateUnknown, Code: codeErrorBanner},
	},
	{
		label:  "current expired-login banner",
		screen: idleViewport(loginBanner),
		want:   Observed{State: StateNeedsInput, Code: codeAuthBanner},
	},
	{
		label:  "permission menu waiting for a decision",
		screen: "Do you want to proceed?\n❯ 1. Yes\n  2. No\nPress enter to confirm",
		want:   Observed{State: StateNeedsInput, Code: codeDecisionFrame},
	},
	{
		label:  "plain output with no composer",
		screen: "build output\nwithout any provider chrome\n",
		want:   Observed{State: StateUnknown, Code: codeNoComposer},
	},
	{
		label:  "empty screen",
		screen: "",
		want:   Observed{State: StateUnknown, Code: codeNoComposer},
	},
	{
		label:   "harness without a reader",
		harness: "codex",
		screen:  activeViewport(""),
		want:    Observed{State: StateUnknown, Code: codeReaderUnsupported},
	},
}

func TestReadScreen(t *testing.T) {
	for _, fixture := range screenFixtures {
		t.Run(fixture.label, func(t *testing.T) {
			harness := fixture.harness
			if harness == "" {
				harness = "claude-code"
			}
			if got := ReadScreen(harness, fixture.screen); got != fixture.want {
				t.Fatalf("ReadScreen = %+v, want %+v", got, fixture.want)
			}
		})
	}
}

// TestScreenFixtureSetIsComplete fails when a fixture is removed or renamed
// without this list following, so a case cannot silently drop out of CI.
func TestScreenFixtureSetIsComplete(t *testing.T) {
	want := []string{
		"active turn: interrupt hint in the footer under statusline rows",
		"active turn: interrupt hint in the spinner row",
		"active turn: footer hint wrapped on a narrow pane",
		"active turn printing synthetic 429 test text in tool output",
		"historical 429 banner cleared by a new running turn",
		"idle after a finished turn that delivered its report",
		"historical 429 banner cleared by a new finished turn",
		"finished turn whose earlier tool output quotes a 429 banner",
		"finished turn whose summary only mentions the banner",
		"idle with an unsent draft in the composer",
		"idle composer holding a dim placeholder suggestion",
		"current 429 usage-limit banner without the resend advice",
		"current 429 banner with the resend advice",
		"current 429 banner wrapped on a narrow pane",
		"current 429 banner with a staged draft under it",
		"current API error that is not a limit",
		"current expired-login banner",
		"permission menu waiting for a decision",
		"plain output with no composer",
		"empty screen",
		"harness without a reader",
	}
	var got []string
	for _, fixture := range screenFixtures {
		got = append(got, fixture.label)
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("screen fixture labels changed:\n got  %q\n want %q", got, want)
	}
}

// TestReadScreenCeiling pins the reader's known limit: a finished reply whose
// only visible row is shaped exactly like the provider's banner is
// indistinguishable from a real stop, so it is reported as one for triage.
func TestReadScreenCeiling(t *testing.T) {
	screen := idleViewport("❯ print a sample banner\n" + resendBanner)
	if got := ReadScreen("claude-code", screen); got.Code != codeLimitBanner {
		t.Fatalf("a reply shaped exactly like the banner should read as a banner, got %+v", got)
	}
}
