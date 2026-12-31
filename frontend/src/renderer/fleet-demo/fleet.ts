import type { BoardSessionPresentation } from "@aoagents/product-ui";

export const projects = ["cedar-atlas", "lumen-tide", "amber-orbit", "mist-garden", "juniper-map"];
export const hosts = ["Mac", "Windows", "Dokku", "Linux VPS"];
const tasks = [
	"Index map tiles",
	"Refresh search cache",
	"Validate coordinates",
	"Export route data",
	"Polish legend spacing",
	"Add keyboard shortcuts",
	"Test empty states",
	"Sort saved views",
	"Compress thumbnails",
	"Update travel times",
	"Restore zoom level",
	"Align chart labels",
	"Check date ranges",
	"Simplify toolbar",
	"Preview new layers",
	"Fix marker overlap",
	"Format distances",
	"Improve color contrast",
	"Group nearby stops",
	"Trace missing paths",
];

// These are scripted captions, never transport receipts or readiness facts.
const phases = [
	["idle", "Queued"],
	["idle", "Received"],
	["working", "Started"],
	["needs_input", "Waiting for permission"],
	["working", "Working"],
	["waiting_for_ci", "Waiting for CI"],
	["review_pending", "Review pending"],
	["approved", "Report complete"],
] as const;

export const hostStates = ["Active", "Idle", "Offline"] as const;

// Each host works for 16 steps, idles for eight, then goes offline for eight.
// Stagger the clocks so every frame has two active hosts and one in each other state.
export function hostsAt(tick: number, seed: number) {
	return hosts.map((name, index) => {
		const clock = (tick + (index + seed - 1) * 8) % 32;
		const state = clock < 16 ? "Active" : clock < 24 ? "Idle" : "Offline";
		return { name, state, clock } as const;
	});
}

export function fleetAt(tick: number, seed: number) {
	const machines = hostsAt(tick, seed);
	return Array.from({ length: projects.length * tasks.length }, (_, index) => {
		const project = projects[index % projects.length];
		const { name: host, state: hostState, clock } = machines[index % machines.length];
		const id = `sim-${String(index + 1).padStart(3, "0")}`;
		// Only the active half of the cycle advances work. During downtime
		// retain the last event and its timestamp until the next active step.
		const work = Math.min(clock, 15);
		const offset = (Math.floor(index / machines.length) * 5 + seed * 7) % 16;
		const phase = Math.floor(((work + offset) % 16) / 2);
		const [status, displayStatus] = phases[phase];
		const age = clock - work + ((work + offset) % 2);
		return {
			id,
			project,
			host,
			hostState,
			status: hostState === "Active" ? status : hostState === "Idle" ? "idle" : "no_signal",
			displayStatus: hostState === "Active" ? displayStatus : `Host ${hostState.toLowerCase()}`,
			provider: "simulated",
			title: tasks[Math.floor(index / projects.length)],
			branch: `${id} · ${project} · ${host}`,
			updatedAt: new Date(Date.UTC(2025, 0, 1, 9, 0, tick - age)).toISOString(),
			events: phases.slice(0, phase + 1).map(([, label]) => label),
		} satisfies BoardSessionPresentation & {
			project: string;
			host: string;
			hostState: (typeof hostStates)[number];
			events: string[];
		};
	});
}
