package claudecode

import (
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// DetectTerminalActivity reports idle only when Claude's rendered surface
// positively shows an idle composer: no active spinner/interrupt chrome and no
// pending provider decision frame. Anything else is not authoritative.
//
// Claude Code's durable activity is hook-driven, and a turn that dies without
// emitting its Stop hook (auth expiry, CLI crash, network loss) leaves the
// session stuck active forever. This capability is what opts the adapter into
// the activity observer's stale-active reconciliation, which screen-proves
// idle after the hook state has been quiet past its staleness limit. Claude
// intentionally does not implement ContinuousTerminalActivityDetector: hooks
// stay authoritative while they flow, and the composer draft state must never
// promote or demote sticky states on its own.
func (p *Plugin) DetectTerminalActivity(output string) (domain.ActivityState, bool) {
	plain := strings.ToLower(output)
	if strings.Contains(plain, "login expired") &&
		strings.Contains(plain, "run /login") {
		return domain.ActivityWaitingInput, true
	}
	// A turn that died on a rate or usage limit shows Claude's API-error banner
	// asking the user to resend (#475): the agent waits for the user, like the
	// expired-login prompt above. Checked before the composer proof, which the
	// empty composer under the banner would otherwise pass.
	// ponytail: the banner words also linger in a captured transcript tail
	// after the user resends; hooks stay authoritative, this backstop only
	// screens stale-active or delivery probes.
	if strings.Contains(plain, "api error") && strings.Contains(plain, "resend your message") {
		return domain.ActivityWaitingInput, true
	}
	if p.InspectTerminalSurface(output).Work == ports.TerminalSurfaceWorkIdle {
		return domain.ActivityIdle, true
	}
	return "", false
}
