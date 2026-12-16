import { beforeEach, expect, it, vi } from "vitest";
import { openRemoteOrchestrator } from "./remote-orchestrator";
import type { WorkspaceSession } from "../types/workspace";

const mocks = vi.hoisted(() => ({ post: vi.fn(), selectedHosts: [] as string[] }));
vi.mock("./host-clients", () => ({
	clientForSessionHost: (hostId: string) => {
		mocks.selectedHosts.push(hostId);
		return { POST: mocks.post };
	},
}));

beforeEach(() => {
	mocks.post.mockReset();
	mocks.selectedHosts.length = 0;
});

it("deduplicates concurrent spawns for one host and project", async () => {
	let finish!: (value: unknown) => void;
	mocks.post.mockReturnValue(new Promise((resolve) => { finish = resolve; }));
	const first = openRemoteOrchestrator("box-b", "shared");
	const second = openRemoteOrchestrator("box-b", "shared");
	expect(first).toBe(second);
	expect(mocks.selectedHosts).toEqual(["box-b"]);
	expect(mocks.post).toHaveBeenCalledWith("/api/v1/orchestrators", { body: { projectId: "shared", clean: false } });
	finish({ data: { orchestrator: { id: "orch-b" } } });
	await expect(first).resolves.toBe("orch-b");
});

it("gives a signal caller its own spawn instead of a cached unbounded one (#449)", async () => {
	let finishDialog!: (value: unknown) => void;
	mocks.post.mockImplementation((_path: string, init?: { signal?: AbortSignal }) =>
		init?.signal
			? new Promise((_resolve, reject) => {
					init.signal!.addEventListener("abort", () => reject(init.signal!.reason), { once: true });
				})
			: new Promise((resolve) => { finishDialog = resolve; }));
	// The restore dialog shares the clean dedup key and spawns without a
	// signal; the settings save must not inherit that unbounded wait.
	const dialogSpawn = openRemoteOrchestrator("box-b", "shared", undefined, undefined, true, "restore_dialog");
	const controller = new AbortController();
	const settingsSpawn = openRemoteOrchestrator("box-b", "shared", undefined, undefined, true, "settings", controller.signal);
	expect(settingsSpawn).not.toBe(dialogSpawn);
	expect(mocks.post).toHaveBeenCalledTimes(2);
	expect(mocks.post).toHaveBeenLastCalledWith("/api/v1/orchestrators", { body: { projectId: "shared", clean: true }, signal: controller.signal });
	// Signal-less callers still share the cached unbounded request.
	expect(openRemoteOrchestrator("box-b", "shared", undefined, undefined, true, "restore_dialog")).toBe(dialogSpawn);
	// Aborting the bounded call rejects only that request.
	controller.abort(new DOMException("Aborted", "AbortError"));
	await expect(settingsSpawn).rejects.toBe(controller.signal.reason);
	finishDialog({ data: { orchestrator: { id: "orch-dialog" } } });
	await expect(dialogSpawn).resolves.toBe("orch-dialog");
});

it("resumes an exited orchestrator on its owning host", async () => {
	const orchestrator: WorkspaceSession = {
		hostId: "box-a", id: "orch-a", workspaceId: "shared", workspaceName: "Todo App",
		title: "Orchestrator", provider: "opencode-v2", kind: "orchestrator", status: "working",
		updatedAt: "2026-09-28T00:00:00Z", prs: [], activity: { state: "exited", lastActivityAt: "2026-09-28T00:00:00Z" },
	};
	mocks.post.mockResolvedValue({ data: { resumeMode: "native" } });
	await expect(openRemoteOrchestrator("box-a", "shared", orchestrator)).resolves.toBe("orch-a");
	expect(mocks.selectedHosts).toEqual(["box-a"]);
	expect(mocks.post).toHaveBeenCalledWith("/api/v1/sessions/{sessionId}/resume-agent", {
		params: { path: { sessionId: "orch-a" } },
	});
});

it("replaces an active orchestrator when the project agent changed", async () => {
	const orchestrator: WorkspaceSession = {
		hostId: "box-a", id: "orch-old", workspaceId: "shared", workspaceName: "Todo App",
		title: "Orchestrator", provider: "codex", kind: "orchestrator", status: "working",
		updatedAt: "2026-09-28T00:00:00Z", prs: [],
	};
	mocks.post.mockResolvedValue({ data: { orchestrator: { id: "orch-new" } } });
	await expect(openRemoteOrchestrator("box-a", "shared", orchestrator, undefined, true)).resolves.toBe("orch-new");
	expect(mocks.post).toHaveBeenCalledWith("/api/v1/orchestrators", { body: { projectId: "shared", clean: true } });
});
