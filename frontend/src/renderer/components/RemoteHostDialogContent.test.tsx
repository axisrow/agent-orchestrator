import { fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { useUiStore } from "../stores/ui-store";
import { Dialog } from "./ui/dialog";
import { RemoteHostDialogContent } from "./RemoteHostDialogContent";

const remotes = vi.hoisted(() => ({
	list: vi.fn(async () => []),
	add: vi.fn(),
	connect: vi.fn(),
}));
vi.mock("../lib/bridge", () => ({ aoBridge: { remotes } }));
vi.mock("../lib/cloud-session", () => ({
	useCloudSession: () => ({ status: "authenticated", session: { user: { id: "fixture" } } }),
}));
vi.mock("../hooks/useCloudLocalAuth", () => ({ useCloudLocalAuth: () => ({ available: false }) }));
vi.mock("../hooks/useSettings", () => ({ useSettings: () => ({ settings: { cloudControlPlaneUrl: "" } }) }));

function openSetup(developerMode = true) {
	useUiStore.setState({ developerMode, remoteHosts: false });
	render(<QueryClientProvider client={new QueryClient()}><Dialog open><RemoteHostDialogContent /></Dialog></QueryClientProvider>);
}

afterEach(() => {
	vi.clearAllMocks();
	useUiStore.setState({ developerMode: false });
});

it("does not silently enable Developer mode or load hosts", () => {
	openSetup(false);
	expect(screen.getByRole("status")).toHaveTextContent("Developer mode");
	expect(remotes.list).not.toHaveBeenCalled();
	expect(useUiStore.getState().developerMode).toBe(false);
});

it("shows unavailable desktop support without opening the pairing form", () => {
	const bridge = window.ao;
	try {
		window.ao = undefined;
		openSetup();
		expect(screen.getByRole("alert")).toHaveTextContent("aren’t supported");
		expect(remotes.list).not.toHaveBeenCalled();
	} finally {
		window.ao = bridge;
	}
});

it.each([
	["offline", "Host is offline"],
	["not-a-daemon", "not an AO host"],
	["incompatible", "versions are incompatible"],
	["unauthorized", "rejected the password"],
	["unknown", "Unknown status"],
])("reports %s from the existing form without connecting", async (health, message) => {
	remotes.add.mockResolvedValueOnce(health);
	openSetup();
	await screen.findByText(/No hosts yet/);
	expect(remotes.add).not.toHaveBeenCalled();
	fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Example" } });
	fireEvent.change(screen.getByLabelText("Address"), { target: { value: "https://example.invalid" } });
	fireEvent.change(screen.getByLabelText("Connection password"), { target: { value: "fixture" } });
	fireEvent.click(screen.getByRole("button", { name: "Add host" }));
	expect(await screen.findByRole("alert")).toHaveTextContent(message);
	expect(remotes.connect).not.toHaveBeenCalled();
	expect(useUiStore.getState().remoteHosts).toBe(false);
});
