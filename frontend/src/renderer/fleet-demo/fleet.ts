import type { BoardSessionPresentation } from "@aoagents/product-ui";

export const projects = ["cedar-atlas", "lumen-tide", "amber-orbit", "mist-garden", "juniper-map"];
export const hosts = ["sim-east", "sim-west", "sim-north", "sim-south"];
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

export function fleetAt(tick: number, seed: number) {
	return Array.from({ length: projects.length * tasks.length }, (_, index) => {
		const project = projects[index % projects.length];
		const host = hosts[index % hosts.length];
		const id = `sim-${String(index + 1).padStart(3, "0")}`;
		// Advance a quarter of the fleet per tick. The fixed epoch keeps
		// board ordering repeatable and independent of the machine clock.
		const offset = (index * 13 + seed * 7) % (phases.length * 4);
		const phase = Math.floor((tick + offset) / 4) % phases.length;
		const [status, displayStatus] = phases[phase];
		const age = (tick + offset) % 4;
		return {
			id,
			project,
			host,
			status,
			displayStatus,
			provider: "simulated",
			title: tasks[Math.floor(index / projects.length)],
			branch: `${project} / ${id}`,
			updatedAt: new Date(Date.UTC(2025, 0, 1, 9, 0, tick - age)).toISOString(),
			events: phases.slice(0, phase + 1).map(([, label]) => label),
		} satisfies BoardSessionPresentation & { project: string; host: string; events: string[] };
	});
}
