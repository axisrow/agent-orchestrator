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
		register: vi.fn(async (target: SshTarget, id: string, label?: string, expectedOSFamily?: "unix" | "windows") => {
			const entry = { ...target, hostId: id, ...(label !== undefined && { label }), ...(expectedOSFamily !== undefined && { autoOSFamily: expectedOSFamily }) };
			rows.push(entry); return entry;
		}),
		refresh: vi.fn(async (target: SshTarget, id: string, expectedOSFamily?: "unix" | "windows") => {
			const index = rows.findIndex(row => row.hostId === id && row.profile === target.profile && row.host === target.host);
			if (index < 0) throw new Error("not registered");
			const existing = rows[index];
			if (expectedOSFamily !== undefined && existing.autoOSFamily !== undefined && existing.autoOSFamily !== expectedOSFamily) throw new Error("family changed");
			if (expectedOSFamily !== undefined && existing.autoOSFamily === undefined) rows[index] = { ...existing, autoOSFamily: expectedOSFamily };
			return rows[index];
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
	expect(rows).toEqual([{ ...target, hostId, label: "Fixture", autoOSFamily: osFamily }]);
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

it("explicit Auto strengthens a saved manual profile without discovery, and all later reads enforce the durable family", async () => {
	const saved = { ...windows, hostId };
	const {catalog, rows} = fixture([saved]);
	const discovery = vi.fn(async () => raw({ osFamily: "unix" }));
	const run = vi.fn().mockResolvedValueOnce(raw({ osFamily: "windows" })).mockResolvedValueOnce(raw({ osFamily: "unix" })).mockResolvedValueOnce(raw({ hostId: otherId, osFamily: "windows" })).mockResolvedValueOnce(raw()).mockResolvedValueOnce(raw({ osFamily: "windows" }));
	const bridge = createSshBridge(run, catalog, undefined, discovery);
	expect(await bridge.readAuto(request, hostId)).toHaveProperty("target", windows);
	expect(await bridge.readAuto(request, hostId)).toEqual({ failure: "auto-platform" });
	expect(bridge.sessionFor(windows, "same-worker")).toBeUndefined();
	expect(await bridge.readAuto(request, hostId)).toEqual({ failure: "identity-mismatch" });
	expect(await bridge.read(windows, hostId)).toBeNull();
	expect(bridge.getFailure(windows)).toBe("auto-platform");
	expect(await bridge.read(windows, hostId)).toEqual({ ...base, osFamily: "windows" });
	expect(discovery).not.toHaveBeenCalled();
	expect(run.mock.calls.every(([target]) => target.profile === "windows-pilot")).toBe(true);
	expect(catalog.register).not.toHaveBeenCalled();
	expect(catalog.refresh).toHaveBeenNthCalledWith(1, windows, hostId, "windows");
	expect(catalog.refresh).toHaveBeenNthCalledWith(2, windows, hostId, "windows");
	expect(rows).toEqual([{ ...saved, autoOSFamily: "windows" }]);
});

it.each([["unix", unix], ["windows", windows]] as const)("normal refresh and new bridge reconnect refuse missing durable Auto family for %s", async (osFamily, target) => {
	const {catalog, rows} = fixture();
	const discovery = vi.fn(async () => raw({ osFamily }));
	const run = vi.fn().mockResolvedValueOnce(raw({ osFamily })).mockResolvedValueOnce(raw()).mockResolvedValueOnce(raw({ osFamily })).mockResolvedValueOnce(raw());
	const bridge = createSshBridge(run, catalog, undefined, discovery);
	expect(await bridge.readAuto(request)).toHaveProperty("target", target);
	expect(rows).toEqual([{ ...target, hostId, autoOSFamily: osFamily }]);
	expect(await bridge.read(target, hostId)).toBeNull();
	expect(bridge.getFailure(target)).toBe("auto-platform");
	expect(bridge.sessionFor(target, "same-worker")).toBeUndefined();
	expect(catalog.refresh).not.toHaveBeenCalled();
	expect(await bridge.read(target, hostId)).toEqual({ ...base, osFamily });
	expect(catalog.refresh).toHaveBeenCalledExactlyOnceWith(target, hostId, osFamily);
	const reopened = createSshBridge(run, catalog, undefined, discovery);
	expect(await reopened.read(target, hostId)).toBeNull();
	expect(reopened.getFailure(target)).toBe("auto-platform");
	expect(reopened.sessionFor(target, "same-worker")).toBeUndefined();
	expect(catalog.refresh).toHaveBeenCalledTimes(1);
	expect(discovery).toHaveBeenCalledTimes(1);
});

it("keeps explicitly manual and legacy saved rows unpinned even with positive family observed", async () => {
	const saved = { ...unix, hostId };
	const {catalog, rows} = fixture([saved]);
	const run = vi.fn().mockResolvedValueOnce(raw()).mockResolvedValueOnce(raw({ osFamily: "unix" })).mockResolvedValueOnce(raw());
	const bridge = createSshBridge(run, catalog);
	expect(await bridge.read(unix, hostId)).toEqual(base);
	expect(await bridge.read(unix, hostId)).toEqual({ ...base, osFamily: "unix" });
	expect(await createSshBridge(run, catalog).read(unix, hostId)).toEqual(base);
	expect(rows).toEqual([saved]);
	expect(catalog.refresh.mock.calls).toEqual([[unix, hostId], [unix, hostId], [unix, hostId]]);
});

it("refuses an older daemon that does not confirm the stored Auto pin", async () => {
	const {catalog} = fixture();
	catalog.register.mockResolvedValueOnce({ ...unix, hostId });
	const bridge = createSshBridge(vi.fn(async () => raw({ osFamily: "unix" })), catalog, undefined, vi.fn(async () => raw({ osFamily: "unix" })));
	expect(await bridge.readAuto(request)).toEqual({ failure: "unverified" });
	expect(bridge.pin(unix)).toBeNull();
	expect(bridge.sessionFor(unix, "same-worker")).toBeUndefined();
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

it.each([["unix", unix], ["windows", windows]] as const)("retires only the cached selection and local relay after another client pins %s", async (osFamily, target) => {
	const other: SshTarget = { ...unix, host: "other.example.invalid" };
	const { catalog, rows } = fixture([{ ...target, hostId }, { ...other, hostId: otherId }]);
	const run = vi.fn(async (selected: SshTarget) => raw(selected.host === other.host ? { hostId: otherId } : {}));
	const bridge = createSshBridge(run, catalog);
	const second = createSshBridge(vi.fn(async () => raw({ osFamily })), catalog);
	const handlers = new Map<string, (...args: any[]) => any>();
	const ipc = { handle: (name: string, handler: (...args: any[]) => any) => handlers.set(name, handler), on: vi.fn() } as unknown as IpcMain;
	const frame = {};
	const sender = Object.assign(new EventEmitter(), { isDestroyed: () => false, mainFrame: frame, send: vi.fn() }) as unknown as WebContents;
	const terminal = createSshTerminal(vi.fn());
	const closed = vi.spyOn(terminal, "closeConnection");
	registerSshRead(ipc, () => sender, bridge, terminal);
	const event = { sender, senderFrame: frame };
	const list = handlers.get("local-ssh:catalog")!;
	expect(await bridge.read(target, hostId)).toEqual(base);
	expect(await bridge.read(other, otherId)).not.toBeNull();
	await list(event);
	expect(closed).not.toHaveBeenCalled();
	expect(await second.readAuto(request, hostId)).toHaveProperty("target", target);
	expect(rows.find(row => row.hostId === hostId)?.autoOSFamily).toBe(osFamily);
	await list(event);
	expect(bridge.sessionFor(target, "same-worker")).toBeUndefined();
	expect(bridge.sessionFor(other, "same-worker")?.id).toBe("same-worker");
	expect(closed).toHaveBeenCalledExactlyOnceWith(target);
	expect(await handlers.get("local-ssh:terminal")!(event, target, "same-worker")).toBeNull();
	expect(await bridge.read(target, hostId)).toBeNull();
	expect(bridge.getFailure(target)).toBe("auto-platform");
	run.mockResolvedValueOnce(raw({ osFamily }));
	expect(await bridge.read(target, hostId)).toEqual({ ...base, osFamily });
	await list(event);
	expect(bridge.sessionFor(target, "same-worker")?.id).toBe("same-worker");
	expect(closed).toHaveBeenCalledTimes(1);
});
