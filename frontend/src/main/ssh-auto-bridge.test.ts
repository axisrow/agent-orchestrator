import { EventEmitter } from "node:events";
import type { IpcMain, WebContents } from "electron";
import { expect, it, vi } from "vitest";
import type { SshAutoRequest, SshCatalogEntry, SshTarget } from "../shared/host-snapshot";
import { autoSnapshotInvocation, createSshBridge, createSshTerminal, registerSshRead, isTrustedSshTarget, isTrustedSshAutoRequest, snapshotInvocation } from "./ssh-read";

const request: SshAutoRequest = { host: "fixture.example.invalid", port: 2222, user: "fixture", profile: "auto" };
const unix: SshTarget = { ...request, profile: "pilot" };
const windows: SshTarget = { ...request, profile: "windows-pilot" };
const hostId = "h_01234567-1234-1234-1234-123456789abc";
const otherId = "h_22222222-2222-2222-2222-222222222222";
const base = { hostId, apiVersion: 1 as const, projects: [{ id: "p", name: "Fixture" }], sessions: [{ id: "same-worker", projectId: "p" }] };
const raw = (extra: object = {}) => JSON.stringify({ ...base, ...extra });
function fixture(entries: SshCatalogEntry[] = []) {
	const rows = [...entries];
	const catalog = {
		list: vi.fn(async () => [...rows]),
		register: vi.fn(async (target: SshTarget, id: string, label?: string, _expectedOSFamily?: "unix" | "windows") => {
			const entry = { ...target, hostId: id, ...(label !== undefined && { label }) };
			rows.push(entry); return entry;
		}),
		refresh: vi.fn(async (target: SshTarget, id: string, _expectedOSFamily?: "unix" | "windows") => {
			const existing = rows.find(row => row.hostId === id && row.profile === target.profile && row.host === target.host);
			if (!existing) throw new Error("not registered");
			return existing;
		}),
		remove: vi.fn(async (id: string) => { const i = rows.findIndex(row => row.hostId === id); if (i < 0) return false; rows.splice(i, 1); return true; }),
	};
	return { catalog, rows };
}

it("keeps the existing strict SSH trust options for a single literal read-only Auto probe", () => {
	const concrete = snapshotInvocation(unix), discovery = autoSnapshotInvocation(request);
	expect(discovery.keyCheck).toEqual(concrete.keyCheck);
	expect(discovery.options).toEqual(concrete.options);
	expect(discovery.args.slice(0, -1)).toEqual(concrete.args.slice(0, -1));
	expect(discovery.args.at(-1)).toBe('"./.local/bin/superao-qa" remote-host snapshot');
	expect(isTrustedSshTarget(request)).toBe(false);
	expect(isTrustedSshAutoRequest(request)).toBe(true);
	for (const bad of [{ ...request, host: "127.0.0.1" }, { ...request, user: "-o" }, { ...request, command: "fixture" }]) {
		expect(isTrustedSshAutoRequest(bad)).toBe(false);
		expect(() => autoSnapshotInvocation(bad)).toThrow();
	}
});

it.each([["unix", unix], ["windows", windows]] as const)("persists only verified concrete %s and never the discovery snapshot", async (osFamily, target) => {
	const {catalog, rows} = fixture();
	const discovery = vi.fn(async () => raw({ osFamily, sessions: [{ id: "discovery-only", projectId: "p" }], private: "PRIVATE" }));
	const run = vi.fn(async () => raw({ osFamily }));
	const bridge = createSshBridge(run, catalog, undefined, discovery);
	expect(await bridge.read(request)).toBeNull();
	const reply = await bridge.readAuto(request, undefined, "Fixture");
	expect(reply).toEqual({ target, snapshot: { ...base, osFamily } });
	expect(discovery).toHaveBeenCalledExactlyOnceWith(request);
	expect(run).toHaveBeenCalledExactlyOnceWith(target);
	expect(catalog.register).toHaveBeenCalledExactlyOnceWith(target, hostId, "Fixture", osFamily);
	expect(rows).toEqual([{ ...target, hostId, label: "Fixture" }]);
	expect(bridge.pin(request)).toBeNull();
	expect(bridge.sessionFor(target, "discovery-only")).toBeUndefined();
	expect(bridge.sessionFor(target, "same-worker")?.id).toBe("same-worker");
	expect(snapshotInvocation(target).args.at(-1)).toBe(osFamily === "unix" ? "~/.local/bin/superao-qa remote-host snapshot" : 'cmd.exe /d /c call "%USERPROFILE%\\.local\\bin\\superao-qa.cmd" remote-host snapshot');
});

it.each([undefined, null, "other", { os: "unix" }] as const)("refuses missing or malformed family %j without a fallback or write", async osFamily => {
	const {catalog, rows} = fixture();
	const run = vi.fn(async () => raw({ osFamily: "unix" }));
	const bridge = createSshBridge(run, catalog, undefined, vi.fn(async () => raw({ osFamily })));
	expect(await bridge.readAuto(request)).toEqual({ failure: "auto-platform" });
	expect(run).not.toHaveBeenCalled();
	expect(catalog.register).not.toHaveBeenCalled();
	expect(rows).toEqual([]);
});

it.each([{ hostId: otherId }, { osFamily: "windows" }, { osFamily: undefined }, { apiVersion: 2 }])("rechecks the concrete wrapper before registration: %j", async changed => {
	const {catalog, rows} = fixture();
	const bridge = createSshBridge(vi.fn(async () => raw({ osFamily: "unix", ...changed })), catalog, undefined, vi.fn(async () => raw({ osFamily: "unix" })));
	expect(await bridge.readAuto(request)).toHaveProperty("failure");
	expect(catalog.register).not.toHaveBeenCalled();
	expect(rows).toEqual([]);
	expect(bridge.pin(unix)).toBeNull();
	expect(bridge.sessionFor(unix, "same-worker")).toBeUndefined();
});

it("uses the saved concrete profile without probing Auto again, refuses changed family or identity, keeps explicit old snapshots", async () => {
	const saved = { ...windows, hostId };
	const {catalog, rows} = fixture([saved]);
	const discovery = vi.fn(async () => raw({ osFamily: "unix" }));
	const run = vi.fn().mockResolvedValueOnce(raw({ osFamily: "windows" })).mockResolvedValueOnce(raw({ osFamily: "unix" })).mockResolvedValueOnce(raw({ hostId: otherId, osFamily: "windows" })).mockResolvedValueOnce(raw());
	const bridge = createSshBridge(run, catalog, undefined, discovery);
	expect(await bridge.readAuto(request, hostId)).toHaveProperty("target", windows);
	expect(await bridge.readAuto(request, hostId)).toEqual({ failure: "auto-platform" });
	expect(bridge.sessionFor(windows, "same-worker")).toBeUndefined();
	expect(await bridge.readAuto(request, hostId)).toEqual({ failure: "identity-mismatch" });
	expect(await bridge.read(windows, hostId)).toEqual(base);
	expect(discovery).not.toHaveBeenCalled();
	expect(run.mock.calls.every(([target]) => target.profile === "windows-pilot")).toBe(true);
	expect(catalog.register).not.toHaveBeenCalled();
	expect(catalog.refresh).toHaveBeenNthCalledWith(1, windows, hostId, "windows");
	expect(catalog.refresh).toHaveBeenNthCalledWith(2, windows, hostId);
	expect(rows).toEqual([saved]);
});

it("cancellation during discovery, including concrete disconnect, never starts the concrete probe or writes a pin", async () => {
	for (const cancel of ["cancel", "disconnect"] as const) {
		const {catalog, rows} = fixture();
		const pending = Promise.withResolvers<string>();
		const discovery = vi.fn(() => pending.promise);
		const run = vi.fn(async () => raw({ osFamily: "unix" }));
		const bridge = createSshBridge(run, catalog, undefined, discovery);
		const connecting = bridge.readAuto(request);
		await vi.waitFor(() => expect(discovery).toHaveBeenCalledTimes(1));
		if (cancel === "cancel") bridge.cancelAuto(request); else bridge.disconnect(unix);
		pending.resolve(raw({ osFamily: "unix" }));
		expect(await connecting).toBeNull();
		expect(run).not.toHaveBeenCalled();
		expect(catalog.register).not.toHaveBeenCalled();
		expect(rows).toHaveLength(0);
	}
});

it("Forget invalidates a held saved Auto read, without restoring forgotten identity or disturbing another host", async () => {
	const b: SshTarget = { host: "other.example.invalid", port: 2222, user: "fixture", profile: "pilot" };
	const {catalog, rows} = fixture([{ ...unix, hostId }, { ...b, hostId: otherId }]);
	const pending = Promise.withResolvers<string>();
	const run = vi.fn((target: SshTarget) => target.host === b.host ? Promise.resolve(raw({ hostId: otherId, osFamily: "unix" })) : pending.promise);
	const bridge = createSshBridge(run, catalog, undefined, vi.fn());
	expect(await bridge.read(b, otherId)).not.toBeNull();
	const connecting = bridge.readAuto(request, hostId);
	await vi.waitFor(() => expect(run).toHaveBeenLastCalledWith(unix));
	expect(await bridge.forget(unix, hostId)).toBe(true);
	pending.resolve(raw({ osFamily: "unix" }));
	expect(await connecting).toBeNull();
	expect(bridge.pin(unix)).toBeNull();
	expect(bridge.sessionFor(unix, "same-worker")).toBeUndefined();
	expect(bridge.sessionFor(b, "same-worker")?.id).toBe("same-worker");
	expect(rows).toEqual([{ ...b, hostId: otherId }]);
});

it("register refusal leaves no local selection, pin or capability", async () => {
	const {catalog} = fixture();
	catalog.register.mockRejectedValueOnce(new Error("PRIVATE"));
	const bridge = createSshBridge(vi.fn(async () => raw({ osFamily: "windows" })), catalog, undefined, vi.fn(async () => raw({ osFamily: "windows" })));
	expect(await bridge.readAuto(request)).toEqual({ failure: "unverified" });
	expect(bridge.pin(windows)).toBeNull();
	expect(bridge.sessionFor(windows, "same-worker")).toBeUndefined();
});

it("Auto IPC is shell-main-frame only; reload retires an in-flight discovery without granting access", async () => {
	const {catalog} = fixture();
	const pending = Promise.withResolvers<string>();
	const discovery = vi.fn(() => pending.promise);
	const run = vi.fn(async () => raw({ osFamily: "unix" }));
	const bridge = createSshBridge(run, catalog, undefined, discovery);
	const handlers = new Map<string, (...args: any[]) => any>();
	const ipc = { handle: (name: string, handler: (...args: any[]) => any) => handlers.set(name, handler), on: vi.fn() } as unknown as IpcMain;
	const frame = {};
	const sender = Object.assign(new EventEmitter(), { isDestroyed: () => false, mainFrame: frame, send: vi.fn() }) as unknown as WebContents;
	const launch = vi.fn();
	registerSshRead(ipc, () => sender, bridge, createSshTerminal(launch));
	const event = { sender, senderFrame: frame };
	const readAuto = handlers.get("local-ssh:read-auto")!;
	expect(await readAuto({ sender, senderFrame: {} }, request)).toBeNull();
	expect(await readAuto(event, { ...request, command: "fixture" })).toBeNull();
	expect(await handlers.get("local-ssh:terminal")!(event, request, "same-worker")).toBeNull();
	expect(discovery).not.toHaveBeenCalled();
	const reading = readAuto(event, request);
	await vi.waitFor(() => expect(discovery).toHaveBeenCalledTimes(1));
	(sender as unknown as EventEmitter).emit("did-start-navigation");
	pending.resolve(raw({ osFamily: "unix" }));
	expect(await reading).toBeNull();
	expect(catalog.register).not.toHaveBeenCalled();
	expect(run).not.toHaveBeenCalled();
	expect(launch).not.toHaveBeenCalled();
});
