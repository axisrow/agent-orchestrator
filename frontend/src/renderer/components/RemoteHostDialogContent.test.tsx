import { fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { useUiStore } from "../stores/ui-store";
import { Dialog } from "./ui/dialog";
import { RemoteHostDialogContent } from "./RemoteHostDialogContent";
import { SshProjects } from "./SshRead";
import { useSshRead } from "../stores/ssh-read";
import type { HostSnapshot, SshTarget } from "../../shared/host-snapshot";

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


it("defaults to Auto, then permits an explicit Unix retry without an automatic fallback", async () => {
	const previous = window.ao;
	const readSshHost = vi.fn(async () => null);
	const readSshAuto = vi.fn(async () => ({ failure: "auto-platform" as const }));
	try {
		window.ao = { ...previous!, readSshHost, readSshAuto };
		openSetup(false);
		fireEvent.change(screen.getByLabelText("Host"), { target: { value: "qa.example.invalid" } });
		fireEvent.change(screen.getByLabelText("Port"), { target: { value: "2222" } });
		fireEvent.change(screen.getByLabelText("User"), { target: { value: "fixture" } });
		expect(screen.getByRole("radio", { name: /Auto/ })).toBeChecked();
		expect(readSshAuto).not.toHaveBeenCalled();
		fireEvent.click(screen.getByRole("button", { name: "Connect" }));
		expect(await screen.findByText(/Select the OS manually/)).toBeVisible();
		expect(readSshAuto).toHaveBeenCalledExactlyOnceWith({ host: "qa.example.invalid", port: 2222, user: "fixture", profile: "auto" }, undefined, undefined);
		expect(readSshHost).not.toHaveBeenCalled();
		fireEvent.click(screen.getByRole("radio", { name: "Linux / macOS" }));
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

it("shows a CLI-registered SSH host and selects its exact identity explicitly", async () => {
	const previous = window.ao;
	const hostId = "h_11111111-1111-1111-1111-111111111111";
	const target = { host: "127.0.0.1", port: 24817, user: "fixture" };
	const listSshHosts = vi.fn(async () => [{ ...target, hostId, label: "CLI QA" }]);
	const readSshHost = vi.fn(async () => null);
	try {
		window.ao = { ...previous!, listSshHosts, readSshHost };
		openSetup(false);
		const saved = await screen.findByRole("button", { name: /CLI QA/ });
		expect(readSshHost).not.toHaveBeenCalled();
		fireEvent.click(saved);
		expect(await screen.findByRole("alert")).toHaveTextContent("SSH");
		expect(readSshHost).toHaveBeenCalledWith(target, hostId);
	} finally { window.ao = previous; }
});

it("shows the exact recognized banner timeout once, then clears it on a generic retry",async()=>{
 const previous=window.ao;
 const details="Connection timed out during banner exchange\nConnection to 192.0.2.10 port 22 timed out";
 const diagnostic={kind:"diagnostic",stage:"ssh",exitCode:255,details} as const;
 const readSshHost=vi.fn(async()=>null),sshHostFailure=vi.fn().mockResolvedValueOnce(diagnostic).mockResolvedValueOnce("unverified");
 try {
  window.ao={...previous!,readSshHost,sshHostFailure};
  openSetup(false);
  fireEvent.change(screen.getByLabelText("Host"),{target:{value:"192.0.2.10"}});
  fireEvent.change(screen.getByLabelText("User"),{target:{value:"fixture"}});
  fireEvent.click(screen.getByRole("radio",{name:"Windows"}));
  expect(sshHostFailure).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button",{name:"Connect"}));
  expect(await screen.findByText(/Connection timed out during banner exchange/)).toBeVisible();
  expect(screen.getByRole("alert")).toHaveTextContent("Connection to 192.0.2.10 port 22 timed out");
  expect(screen.getByRole("alert")).not.toHaveTextContent(/trusted host key/i);
  expect(sshHostFailure).toHaveBeenCalledTimes(1);
  fireEvent.click(screen.getByRole("button",{name:"Connect"}));
  await vi.waitFor(()=>expect(screen.queryByText(/Connection timed out during banner exchange/)).not.toBeInTheDocument());
  expect(await screen.findByRole("alert")).toHaveTextContent("SSH");
  expect(sshHostFailure).toHaveBeenCalledTimes(2);
 } finally {window.ao=previous;}
});

it.each([
	["windows-pilot", "windows", "Windows"],
	["pilot", "unix", "Linux / macOS"],
	["windows-pilot", undefined, "Windows"],
	["pilot", undefined, "Linux / macOS"],
	[undefined, undefined, undefined],
] as const)("shows only the concrete verified family in host details: %s %s", (profile, osFamily, label) => {
	const hostId = "h_11111111-1111-1111-1111-111111111111";
	const target: SshTarget = { host: profile ? "fixture.example.invalid" : "127.0.0.1", port: 2222, user: "fixture", ...(profile && { profile }) };
	const snapshot: HostSnapshot = { hostId, apiVersion: 1, projects: [], sessions: [], ...(osFamily && { osFamily }) };
	useSshRead.setState({ current: { target, snapshot, checkedAt: 1 }, saved: [], connections: {}, failures: {}, stale: {} });
	try {
		render(<SshProjects hostId={hostId} />);
		const details = screen.getByText(new RegExp(hostId));
		if (label) expect(details).toHaveTextContent(label);
		else expect(details).not.toHaveTextContent(/Windows|Linux \/ macOS/);
		expect(details).not.toHaveTextContent(/Auto \(detect OS\)/);
	} finally { useSshRead.setState({ current: null, saved: [], connections: {}, failures: {}, stale: {} }); }
});
