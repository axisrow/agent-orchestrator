import { describe, expect, it } from "vitest";
import {
	attentionZone,
	getAgentActivityView,
	getAttentionZoneView,
	getDisplayStatusLabel,
	getSessionStatusView,
	getSessionTimelinePillView,
	getKanbanColumnView,
	sessionStatusTooltip,
	toKanbanColumn,
	isAgentActivityWorking,
	isSessionIdle,
} from "./session-presentation";
import { DISPLAY_STATUSES, isDisplayStatus } from "./session-models";

describe("session presentation", () => {
	it.each([
		["active", "Working", true, "bg-status-working animate-status-pulse"],
		["idle", "Idle", false, "bg-status-idle"],
		["waiting_input", "Input Needed", false, "bg-status-needs-you"],
		["blocked", "Awaiting Decision", false, "bg-status-needs-you"],
		["exited", "Exited", false, "bg-status-exited"],
		["unknown", "Unknown", false, "bg-status-unknown"],
	] as const)("maps %s activity without app state", (state, label, breathe, indicatorClassName) => {
		expect(getAgentActivityView({ state, lastActivityAt: "" })).toMatchObject({
			label,
			breathe,
			indicatorClassName,
		});
	});

	it("accepts injected labels", () => {
		expect(getSessionStatusView("working", (key) => `translated:${key}`).label).toBe(
			"translated:status.working",
		);
		expect(getAttentionZoneView("approved", (key) => `translated:${key}`).label).toBe(
			"translated:zone.merge",
		);
	});

	it.each([
		["approved", "merge"],
		["needs_input", "action"],
		["commented", "pending"],
		["review_pending", "pending"],
		["merge_blocked", "pending"],
		["working", "working"],
		["terminated", "done"],
	] as const)("maps %s to the %s attention zone", (status, zone) => {
		expect(attentionZone(status)).toBe(zone);
	});

	it.each([
		["working", "text-status-working", "bg-status-working"],
		["idle", "text-status-idle", "bg-status-idle"],
		["needs_input", "text-status-needs-you", "bg-status-needs-you"],
		["exited", "text-status-exited", "bg-status-exited"],
		["no_signal", "text-status-unknown", "bg-status-unknown"],
		["ci_failed", "text-status-exited", "bg-status-exited"],
		["changes_requested", "text-status-needs-you", "bg-status-needs-you"],
		["review_pending", "text-status-in-review", "bg-status-in-review"],
		// Merge gated keeps its own tone: never the ready green a bare
		// `mergeable` provider fact would have painted before (#272).
		["merge_blocked", "text-status-blocked", "bg-status-blocked"],
		["draft", "text-status-in-review", "bg-status-in-review"],
		["pr_open", "text-status-in-review", "bg-status-in-review"],
		["approved", "text-status-ready", "bg-status-ready"],
		["mergeable", "text-status-ready", "bg-status-ready"],
		["merged", "text-status-merged", "bg-status-merged"],
		["unknown", "text-status-unknown", "bg-status-unknown"],
	] as const)("pairs the %s text tone with a matching dot tone", (status, className, dotClassName) => {
		expect(getSessionStatusView(status)).toMatchObject({ className, dotClassName });
	});

	it("labels the merge-blocked status for hover text", () => {
		expect(getSessionStatusView("merge_blocked").label).toBe("Merge blocked");
	});

	it("presents a known failure with an unknown cause distinctly from unrecognized statuses", () => {
		expect(getSessionStatusView("unknown_error")).toMatchObject({
			label: "Unknown error",
			dotClassName: "bg-status-exited",
		});
		expect(attentionZone("unknown_error")).toBe("action");
	});

	it("falls back to the unknown tone for an unrecognized status", () => {
		expect(getSessionStatusView("nonsense" as never)).toMatchObject({
			className: "text-status-unknown",
			dotClassName: "bg-status-unknown",
		});
	});

	it.each([
		["building", "Building", "bg-status-working"],
		["validating", "Validating", "bg-status-validating"],
		["needs_review", "In review", "bg-status-in-review"],
		["ready", "Ready", "bg-status-ready"],
		["archive", "Archive", "bg-status-terminated"],
	] as const)("gives the %s column its own label and palette", (column, label, dotClassName) => {
		expect(getKanbanColumnView(column)).toMatchObject({ column, label, dotClassName });
	});

	it("accepts injected labels for Kanban columns", () => {
		expect(getKanbanColumnView("needs_review", (key) => `translated:${key}`).label).toBe(
			"translated:column.needs_review",
		);
	});

	it("has exactly one translation key for every daemon display status", () => {
		for (const status of DISPLAY_STATUSES) {
			expect(getDisplayStatusLabel(status)).toBe(status);
			expect(getDisplayStatusLabel(status, (key) => `translated:${key}`)).toMatch(/^translated:displayStatus\./);
		}
	});

	it("translates the daemon's Waiting for CI phrase instead of printing raw English", () => {
		// The backend's new phrase must be a known display status: an unknown
		// phrase falls back to raw English on every locale's board card.
		expect(isDisplayStatus("Waiting for CI")).toBe(true);
		expect(getDisplayStatusLabel("Waiting for CI", (key) => `translated:${key}`)).toBe(
			"translated:displayStatus.waitingForCi",
		);
	});

	it("shows an unrecognized display status as raw text instead of a translation key", () => {
		expect(getDisplayStatusLabel("Rebasing onto main", (key) => `translated:${key}`)).toBe(
			"Rebasing onto main",
		);
	});

	it("prefers the daemon's column over anything derived from status", () => {
		// A validating session can read "mergeable" on the card; the column wins.
		expect(toKanbanColumn("validating", "mergeable")).toBe("validating");
		expect(toKanbanColumn("building", "changes_requested")).toBe("building");
	});

	// A daemon that predates kanbanColumn still sends status, so the fallback
	// must land each session in the lane the board gave it before the column
	// existed rather than collapsing every live session into the first lane.
	// The statuses landing in needs_review are the whole review-feedback loop
	// as seen from a person's turn -- awaiting review, feedback to answer, a
	// failing check to decide about -- not only PRs awaiting a first review.
	it.each([
		["mergeable", "ready"],
		["approved", "ready"],
		["merged", "ready"],
		["changes_requested", "needs_review"],
		["needs_input", "needs_review"],
		["ci_failed", "needs_review"],
		["commented", "validating"],
		["review_pending", "validating"],
		["draft", "validating"],
		["pr_open", "validating"],
		["working", "building"],
		["idle", "building"],
		["terminated", "archive"],
	] as const)("places a %s session from an older daemon in %s", (status, column) => {
		expect(toKanbanColumn(undefined, status)).toBe(column);
		expect(toKanbanColumn("", status)).toBe(column);
		// An unrecognized column (newer daemon, unknown lane) takes the same path.
		expect(toKanbanColumn("bogus", status)).toBe(column);
	});

	it("keeps lifecycle predicates independent of presentation labels", () => {
		expect(isAgentActivityWorking({ state: "active", lastActivityAt: "" })).toBe(true);
		expect(isAgentActivityWorking({ state: "active", lastActivityAt: "", turnStalled: true })).toBe(false);
		expect(isAgentActivityWorking(undefined)).toBe(false);
		expect(isSessionIdle({ status: "idle" })).toBe(true);
		expect(isSessionIdle({ status: "working" })).toBe(false);
	});

	it("glues the tone label with the live activity label for hover text", () => {
		expect(sessionStatusTooltip("In review", { state: "active", lastActivityAt: "" })).toBe("In review · Working");
		expect(sessionStatusTooltip("Needs you", { state: "waiting_input", lastActivityAt: "" })).toBe(
			"Needs you · Input Needed",
		);
	});

	it("keeps the tone label alone when activity is unknown, absent, or repeats it", () => {
		expect(sessionStatusTooltip("Working", { state: "active", lastActivityAt: "" })).toBe("Working");
		expect(sessionStatusTooltip("Needs you")).toBe("Needs you");
		expect(sessionStatusTooltip("Needs you", { state: "unknown", lastActivityAt: "" })).toBe("Needs you");
	});

	it("accepts injected labels for the hover text", () => {
		expect(
			sessionStatusTooltip("translated:zone.pending", { state: "active", lastActivityAt: "" }, (key) => `t:${key}`),
		).toBe("translated:zone.pending · t:activity.active");
	});

	// Issue #281: the silence leads. Issue #361: the stalled hook claim of
	// "active" is exactly what the silence puts in doubt, so the hover keeps
	// the tone label alone and never appends a "Working" nothing confirms.
	it("leads a stalled turn's hover text with the silence and its duration", () => {
		expect(
			sessionStatusTooltip("Working", {
				state: "active",
				lastActivityAt: "",
				turnStalled: true,
				turnSilentForMs: 12 * 60 * 1000,
			}),
		).toBe("No signs of life 12m · Working");
		expect(
			sessionStatusTooltip("In review", { state: "active", lastActivityAt: "", turnStalled: true }),
		).toBe("No signs of life 0s · In review");
		expect(
			sessionStatusTooltip("Merged", {
				state: "active",
				lastActivityAt: "",
				turnStalled: true,
				turnSilentForMs: 15 * 60 * 1000,
			}),
		).toBe("No signs of life 15m · Merged");
	});

	// Issue #361: a stale active fact — the agent finished, the hooks never
	// downgraded — presents as idle, gray, unbreathing, on every pill surface.
	it("presents a stalled active fact as idle, not Working", () => {
		const stale = { state: "active", lastActivityAt: "", turnStalled: true, turnSilentForMs: 15 * 60 * 1000 } as const;
		expect(getAgentActivityView(stale)).toMatchObject({
			state: "idle",
			label: "Idle",
			dotClassName: "bg-status-idle",
			indicatorClassName: "bg-status-idle",
		});
		// A live active fact — no stall flag — still reads Working with its pulse.
		expect(getAgentActivityView({ state: "active", lastActivityAt: "" })).toMatchObject({
			state: "active",
			label: "Working",
			indicatorClassName: "bg-status-working animate-status-pulse",
		});
	});

	// Issue #344: a tool call still in flight is the opposite of silence. The
	// hover names the call and its elapsed time, never "no signs of life".
	it("names an in-flight tool call instead of a silence warning", () => {
		expect(
			sessionStatusTooltip("Working", {
				state: "active",
				lastActivityAt: "",
				turnToolInflightName: "Bash",
				turnToolInflightForMs: 43 * 60 * 1000 + 6000,
			}),
		).toBe("Working on Bash 43m");
		expect(
			sessionStatusTooltip("In review", {
				state: "active",
				lastActivityAt: "",
				turnToolInflightName: "Bash",
				turnToolInflightForMs: 60 * 1000,
			}),
		).toBe("Working on Bash 1m · In review");
	});

	it("centralizes timeline status treatment", () => {
		expect(getSessionTimelinePillView("ci_failed")).toEqual({
			label: "CI Failed",
			tone: "var(--color-status-exited)",
			breathe: false,
		});
	});
});
