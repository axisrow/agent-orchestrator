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

vi.mock("@tanstack/react-router", async (original) => ({
	...await original<typeof import("@tanstack/react-router")>(),
	useNavigate: () => vi.fn(),
}));

it("requires explicit SSH submission and reports failure without loading account hosts", async () => {
	const previous = window.ao;
	const readSshHost = vi.fn(async () => null);
	try {
		window.ao = { ...previous!, readSshHost };
		openSetup(false);
		expect(screen.getByLabelText("Host")).toHaveValue("127.0.0.1");
		expect(readSshHost).not.toHaveBeenCalled();
		fireEvent.change(screen.getByLabelText("Port"), { target: { value: "24817" } });
		fireEvent.change(screen.getByLabelText("User"), { target: { value: "fixture" } });
		fireEvent.click(screen.getByRole("button", { name: "Connect" }));
		expect(await screen.findByRole("alert")).toHaveTextContent("SSH");
		expect(readSshHost).toHaveBeenCalledWith({ host: "127.0.0.1", port: 24817, user: "fixture" });
		expect(remotes.list).not.toHaveBeenCalled();
	} finally {
		window.ao = previous;
	}
});


it("selects only the read-only pilot profile when a remote address is explicitly submitted", async () => {
	const previous = window.ao;
	const readSshHost = vi.fn(async () => null);
	try {
		window.ao = { ...previous!, readSshHost };
		openSetup(false);
		fireEvent.change(screen.getByLabelText("Host"), { target: { value: "qa.example.invalid" } });
		fireEvent.change(screen.getByLabelText("Port"), { target: { value: "2222" } });
		fireEvent.change(screen.getByLabelText("User"), { target: { value: "fixture" } });
		expect(readSshHost).not.toHaveBeenCalled();
		fireEvent.click(screen.getByRole("button", { name: "Connect" }));
		expect(await screen.findByRole("alert")).toHaveTextContent("SSH");
		expect(readSshHost).toHaveBeenCalledExactlyOnceWith({ host: "qa.example.invalid", port: 2222, user: "fixture", profile: "pilot" });
		expect(remotes.list).not.toHaveBeenCalled();
	} finally {
		window.ao = previous;
	}
});

it("selects the fixed Windows read-only pilot only when Windows is explicitly selected", async () => {
	const previous = window.ao;
	const readSshHost = vi.fn(async () => null);
	try {
		window.ao = { ...previous!, readSshHost };
		openSetup(false);
		fireEvent.change(screen.getByLabelText("Host"), { target: { value: "qa.example.invalid" } });
		fireEvent.change(screen.getByLabelText("Port"), { target: { value: "2222" } });
		fireEvent.change(screen.getByLabelText("User"), { target: { value: "fixture" } });
		fireEvent.click(screen.getByRole("radio", { name: "Windows" }));
		expect(readSshHost).not.toHaveBeenCalled();
		fireEvent.click(screen.getByRole("button", { name: "Connect" }));
		expect(await screen.findByRole("alert")).toHaveTextContent("SSH");
		expect(readSshHost).toHaveBeenCalledExactlyOnceWith({ host: "qa.example.invalid", port: 2222, user: "fixture", profile: "windows-pilot" });
		expect(remotes.list).not.toHaveBeenCalled();
	} finally {
		window.ao = previous;
	}
});


it("shows the original safe timeout detail in the actual SSH dialog and keeps generic fallback", async () => {
	const previous = window.ao;
	const details = "ssh: connect to host qa.example.invalid port 2222: Operation timed out";
	const readSshHost = vi.fn().mockResolvedValueOnce({ error: { stage: "ssh", exitCode: 255, details } }).mockResolvedValueOnce(null);
	try {
		window.ao = { ...previous!, readSshHost };
		openSetup(false);
		fireEvent.change(screen.getByLabelText("Host"), { target: { value: "qa.example.invalid" } });
		fireEvent.change(screen.getByLabelText("Port"), { target: { value: "2222" } });
		fireEvent.change(screen.getByLabelText("User"), { target: { value: "fixture" } });
		fireEvent.click(screen.getByRole("button", { name: "Connect" }));
		expect(await screen.findByText(details)).toBeVisible();
		expect(screen.getByRole("alert")).toHaveTextContent("SSH");
		fireEvent.click(screen.getByRole("button", { name: "Connect" }));
		await vi.waitFor(() => expect(screen.queryByText(details)).not.toBeInTheDocument());
		expect(await screen.findByRole("alert")).toHaveTextContent("SSH");
	} finally { window.ao = previous; }
});


it.each([
	[undefined, "SSH agent is unavailable (SSH_AUTH_SOCK is not set)."],
	[1, "SSH agent is running but has no loaded identities. Load your SSH key and try again."],
	[2, "Cannot contact the SSH agent. Check that it is running and accessible."],
])("shows a localized SSH agent diagnostic for exit %s", async (exitCode, message) => {
	const previous = window.ao;
	try {
		window.ao = { ...previous!, readSshHost: vi.fn().mockResolvedValue({ error: { stage: "agent", exitCode, details: "internal diagnostic" } }) };
		openSetup(false);
		fireEvent.change(screen.getByLabelText("User"), { target: { value: "fixture" } });
		fireEvent.click(screen.getByRole("button", { name: "Connect" }));
		expect(await screen.findByText(message)).toBeVisible();
		expect(screen.queryByText("internal diagnostic")).not.toBeInTheDocument();
	} finally { window.ao = previous; }
});
