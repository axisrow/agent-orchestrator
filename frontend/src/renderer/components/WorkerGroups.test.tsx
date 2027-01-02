import { fireEvent, render, screen, within } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import type { RemoteHost } from "../hooks/useRemoteHosts";
import { CLOUD_PROJECT_KIND, type WorkspaceSummary } from "../types/workspace";
import { WorkerGroups } from "./WorkerGroups";

const host: RemoteHost = { hostId: "local", label: "Lab", status: "connected", url: "https://lab.invalid" };

function project(id: string, hostId?: string, count = 1): WorkspaceSummary {
	return {
		id, hostId, name: "Example", path: "",
		sessions: Array.from({ length: count }, (_, index) => ({
			id: String(index), hostId, workspaceId: id, workspaceName: "Example",
			title: `${hostId ?? "desktop"}-${id}-${index}`, status: "working", provider: "fake",
			kind: "worker", updatedAt: "2026-01-01T00:00:00Z", prs: [],
		})),
	};
}

const props = {
	workspaces: [project("same")], remoteWorkspaces: [project("same", host.hostId)],
	hosts: [host], failedHostIds: [], daemonState: "ready" as const, localError: false,
};

function openWorkers() {
	fireEvent.click(screen.getByRole("button", { name: "Workers" }));
	return within(screen.getByRole("dialog"));
}

describe("WorkerGroups", () => {
	it("regroups 100 workers without collapsing equal local and remote IDs or repeating snapshots", () => {
		const remote = project("same", host.hostId, 50);
		render(<WorkerGroups {...props} workspaces={[project("same", undefined, 49), project("other")]} remoteWorkspaces={[remote, remote]} />);
		const dialog = openWorkers();
		const rows = () => dialog.getAllByRole("listitem").map(row => row.firstElementChild?.textContent).sort();
		const initial = rows();
		expect(new Set(initial).size).toBe(100);
		expect(initial).toHaveLength(100);
		expect(dialog.getAllByRole("heading", { level: 3 })).toHaveLength(3);
		fireEvent.click(dialog.getByRole("button", { name: "By host" }));
		expect(rows()).toEqual(initial);
		expect(dialog.getAllByRole("heading", { level: 3 })).toHaveLength(2);
		expect(dialog.getByRole("heading", { name: "This computer" }).parentElement).toHaveTextContent("desktop-same-0");
		expect(dialog.getByRole("heading", { name: "Lab" }).parentElement).toHaveTextContent("local-same-0");
		expect(dialog.queryByText("Lab (local)")).toBeNull();
		expect(dialog.queryByText("Example (same)")).toBeNull();
		fireEvent.click(dialog.getByRole("button", { name: "By project" }));
		expect(rows()).toEqual(initial);
	});

	it("keeps supplied offline rows stale, distinguishes failed reads, and drops unavailable data", () => {
		const offline = [{ ...host, status: "offline" as const }];
		const { rerender } = render(<WorkerGroups {...props} />);
		const dialog = openWorkers();
		const remoteRow = () => dialog.getByText(/local-same-0/).closest("li");
		expect(remoteRow()).toHaveTextContent("Connected");
		rerender(<WorkerGroups {...props} hosts={offline} />);
		expect(remoteRow()).toHaveTextContent("Working");
		expect(remoteRow()).toHaveTextContent("Offline · stale");
		rerender(<WorkerGroups {...props} hosts={offline} remoteWorkspaces={[]} />);
		expect(dialog.getByText(/Lab .*Offline/)).toBeInTheDocument();
		expect(dialog.getAllByRole("listitem")).toHaveLength(1);
		rerender(<WorkerGroups {...props} failedHostIds={[host.hostId]} />);
		expect(remoteRow()).toHaveTextContent("Connected · stale");
		rerender(<WorkerGroups {...props} />);
		expect(dialog.queryByText(/stale/)).toBeNull();
		expect(dialog.getAllByRole("listitem")).toHaveLength(2);
	});

	it("excludes cloud, unpaired, mismatched, archived and orchestrator sessions", () => {
		const local = project("same", undefined, 3);
		local.sessions[0].kind = "orchestrator";
		local.sessions[1].isTerminated = true;
		local.sessions[2].hostId = host.hostId;
		render(<WorkerGroups {...props} workspaces={[local, { ...project("cloud"), kind: CLOUD_PROJECT_KIND }]}
			remoteWorkspaces={[project("other", "unknown")]} />);
		expect(openWorkers().queryAllByRole("listitem")).toHaveLength(0);
	});
});
