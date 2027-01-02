import { PassThrough } from "node:stream";
import { EventEmitter } from "node:events";
import type { IpcMain, WebContents } from "electron";
import { afterEach, expect, it, vi } from "vitest";
import type { SshCatalogEntry, SshTarget } from "../shared/host-snapshot";
import { createSshBridge, createSshTerminal, readViaSsh, registerSshRead } from "./ssh-read";

const a = { host: "a.example.invalid", port: 2222, user: "fixture", profile: "pilot" as const };
const b = { ...a, host: "b.example.invalid" };
const w = { ...a, profile: "windows-pilot" as const };
const local = { host: "127.0.0.1", port: 2222, user: "fixture" };
const aid = "h_01234567-1234-1234-1234-123456789abc";
const bid = "h_22222222-2222-2222-2222-222222222222";
const grant = { session: "s1", generation: "g1", grantId: "grant1", expiresAt: "2099-01-02T00:00:00Z" };
const alias = "qa-shell-" + "a".repeat(64);
const generation = "shell-input-" + "a".repeat(64);
const snapshot = (hostId: string) => ({
	hostId, apiVersion: 1, projects: [{ id: "p", name: "fixture" }],
	sessions: [{ id: "s1", projectId: "p", isTerminated: false, activity: { state: "active" }, interactive: grant }],
});
const deferred = <T>() => {
	let resolve!: (value: T) => void;
	const promise = new Promise<T>(res => { resolve = res; });
	return { promise, resolve };
};
const tick = () => new Promise<void>(resolve => setImmediate(resolve));
function fakeRelay() {
	const stdin = new PassThrough(), stdout = new PassThrough(), frames: string[] = [];
	stdin.on("data", data => frames.push(String(data)));
	return { stdin, stdout, frames, kill: vi.fn(), onExit: vi.fn() };
}
function fakeShell() {
	const handlers = new Map<string, (...args: any[]) => any>(), listeners = new Map<string, (...args: any[]) => any>();
	const ipc = { handle: (name: string, handler: (...args: any[]) => any) => { handlers.set(name, handler); },
		on: (name: string, listener: (...args: any[]) => any) => { listeners.set(name, listener); } } as unknown as IpcMain;
	const frame = {} as WebContents["mainFrame"];
	let visible = true, minimized = false, windowDestroyed = false, windowPresent = true;
	const owner = { isDestroyed: () => windowDestroyed, isVisible: () => visible, isMinimized: () => minimized };
	const sender = Object.assign(new EventEmitter(), { mainFrame: frame, isDestroyed: () => false, send: vi.fn() }) as unknown as WebContents;
	const event = { sender, senderFrame: frame };
	const bounds = new Map<string, { binding: unknown; hostId: string }>();
	const rawCall = (name: string, ...args: unknown[]) => handlers.get("local-ssh:" + name)!(event, ...args);
	const call = async (name: string, ...args: unknown[]) => {
		const [target, hostId] = args;
		if (name === "read") {
			const result = await rawCall("read-bound", ...args);
			if (result?.health) bounds.set(JSON.stringify(target), { binding: result.health.binding, hostId: result.snapshot.hostId });
			return result?.snapshot ?? null;
		}
		if (name === "health" || name === "health-check") {
			const bound = bounds.get(JSON.stringify(target));
			return rawCall(name, target, bound?.hostId === hostId ? bound?.binding : undefined);
		}
		if (name === "terminal") {
			const bound = bounds.get(JSON.stringify(target));
			return rawCall(name, args[0], args[1], args[2], bound?.binding);
		}
		return rawCall(name, ...args);
	};
	return { ipc, sender, event, rawCall, visibility: (next: boolean, mini = false) => { visible = next; minimized = mini; },
		windowState: (present: boolean, destroyed = false) => { windowPresent = present; windowDestroyed = destroyed; },
		ownerFor: (contents: WebContents) => contents === sender && windowPresent ? owner : null, call,
		send: (name: string, ...args: unknown[]) => listeners.get("local-ssh:" + name)!(event, ...args), handlers };
}
type Outcome = "soft" | "auth" | "ok";
function fixture(rows: SshCatalogEntry[] = [{ ...a, hostId: aid }, { ...b, hostId: bid }], confirm = async (_t: SshTarget) => true) {
	vi.stubEnv("SSH_AUTH_SOCK", "/synthetic-only");
	let now = 0, mode: Outcome = "ok", hold: ReturnType<typeof deferred<string>> | undefined;
	const catalog = {
		list: vi.fn(async () => rows),
		register: vi.fn(async () => rows[0]),
		refresh: vi.fn(async (target: SshTarget) => rows.find(row => row.host === target.host)!),
		remove: vi.fn(async (id: string) => { rows = rows.filter(row => row.hostId !== id); return true; }),
	};
	const run = vi.fn(async (target: SshTarget) => {
		if (hold) { const result = hold; hold = undefined; return result.promise; }
		if (mode === "ok" || target.host === b.host) {
			if (target.profile === "windows-pilot") return JSON.stringify({ ...snapshot(aid), sessions: [], shells: [{ id: alias, inputGeneration: generation }] });
			if (target.host === local.host) return JSON.stringify({ ...snapshot(aid), sessions: [], endpointAgent: "claude-code", taskProject: "p" });
			return JSON.stringify(snapshot(target.host === a.host ? aid : bid));
		}
		const invoke = vi.fn(async (file: string) => {
			if (file === "/usr/bin/ssh") throw { code: 255, stderr: mode === "auth" ? `${target.user}@${target.host}: Permission denied (publickey).` : `ssh: connect to host ${target.host} port ${target.port}: Connection refused` };
			return { stdout: "", stderr: "" };
		});
		return readViaSsh(target, invoke as unknown as Parameters<typeof readViaSsh>[1]);
	});
	const bridge = createSshBridge(run, catalog, undefined, undefined, () => now);
	const shell = fakeShell(), relays: ReturnType<typeof fakeRelay>[] = [];
	const launch = vi.fn(() => { const relay = fakeRelay(); relays.push(relay); return relay; });
	registerSshRead(shell.ipc, () => shell.sender, bridge, createSshTerminal(launch), confirm, shell.ownerFor);
	return { shell, bridge, catalog, launch, relays, run, mode: (next: Outcome) => { mode = next; },
		at: (at: number) => { now = at; }, hold: () => { const next = deferred<string>(); hold = next; return next; } };
}
const key = '{"ch":"terminal","id":"s1","type":"data","data":"bg=="}';
const opened = '{"ch":"terminal","id":"s1","type":"opened"}\n';
const data = '{"ch":"terminal","id":"s1","type":"data","data":"bg=="}\n';
afterEach(() => vi.unstubAllEnvs());

async function attachA(f: ReturnType<typeof fixture>) {
	await f.shell.call("read", a, aid);
	expect(await f.shell.call("terminal", a, "s1", "interactive")).toBe(1);
	const relay = f.relays[0];
	relay.stdout.write('{"ch":"system","type":"ready","generation":"g1"}\n');
	relay.stdout.write(opened);
	await tick();
	return relay;
}

it("passive soft health keeps existing relay, blocks silent data and all new open", async () => {
	const f = fixture();
	const relay = await attachA(f);
	f.shell.send("terminal:send", 1, key);
	expect(relay.frames.at(-1)).toBe(key + "\n");
	const before = relay.frames.length;
	f.at(10_000); f.mode("soft");
	const health = await f.shell.call("health-check", a, aid);
	expect(health.phase).toBe("reconnecting-silent");
	expect(health.needsFreshVerification).toBe(true);
	expect(relay.kill).not.toHaveBeenCalled();
	f.shell.send("terminal:send", 1, key);
	expect(relay.frames).toHaveLength(before);
	expect(await f.shell.call("terminal", a, "s1")).toBeNull();
	expect(f.launch).toHaveBeenCalledTimes(1);
	f.shell.send("terminal:send", 1, '{"ch":"system","type":"ping"}');
	expect(relay.frames.at(-1)).toBe('{"ch":"system","type":"ping"}\n');
	expect(f.catalog.refresh).toHaveBeenCalledTimes(1);
});

it("bound ready/open actual inbound data counts, never admits new action", async () => {
	const f = fixture(), relay = await attachA(f);
	f.at(8_000); relay.stdout.write(data); await tick();
	f.at(10_000); f.mode("soft");
	expect((await f.shell.call("health-check", a, aid)).phase).toBe("reconnecting-answering");
	const before = relay.frames.length;
	f.shell.send("terminal:send", 1, key);
	expect(relay.frames).toHaveLength(before + 1);
	expect(await f.shell.call("terminal", a, "s1")).toBeNull();
	expect(relay.kill).not.toHaveBeenCalled();
});

it("answering grace expires at send time without waiting for another probe", async () => {
	const f = fixture(), relay = await attachA(f);
	f.at(8_000); relay.stdout.write(data); await tick();
	f.at(10_000); f.mode("soft");
	expect((await f.shell.call("health-check", a, aid)).phase).toBe("reconnecting-answering");
	// No second health check/timer is needed for the cutoff.
	f.at(22_999);
	const before = relay.frames.length;
	f.shell.send("terminal:send", 1, key);
	expect(relay.frames).toHaveLength(before + 1);
	f.at(23_000);
	f.shell.send("terminal:send", 1, key);
	expect(relay.frames).toHaveLength(before + 1);
	f.at(24_000); relay.stdout.write(data); await tick();
	f.shell.send("terminal:send", 1, key);
	expect(relay.frames).toHaveLength(before + 2);
	expect(await f.shell.call("terminal", a, "s1")).toBeNull();
	expect(relay.kill).not.toHaveBeenCalled();
});

it("trusted window absent, destroyed, hidden or minimized cannot start passive SSH", async () => {
	const f = fixture();
	await f.shell.call("read", a, aid);
	f.at(10_000); f.mode("soft");
	f.shell.windowState(false);
	expect((await f.shell.call("health-check", a, aid)).phase).toBe("connected");
	f.shell.windowState(true, true);
	expect((await f.shell.call("health-check", a, aid)).phase).toBe("connected");
	f.shell.windowState(true);
	f.shell.visibility(false);
	expect((await f.shell.call("health-check", a, aid)).phase).toBe("connected");
	f.shell.visibility(true, true);
	expect((await f.shell.call("health-check", a, aid)).phase).toBe("connected");
	expect(f.run).toHaveBeenCalledTimes(1);
	f.shell.visibility(true);
	expect((await f.shell.call("health-check", a, aid)).phase).toBe("reconnecting-silent");
	expect(f.run).toHaveBeenCalledTimes(2);
});

it("wrong terminal ID and arbitrary output cannot suppress silent failure", async () => {
	const f = fixture(), relay = await attachA(f);
	f.at(8_000); relay.stdout.write(data.replace('"s1"', '"other"')); relay.stdout.write("noise\n"); await tick();
	f.at(10_000); f.mode("soft");
	expect((await f.shell.call("health-check", a, aid)).phase).toBe("reconnecting-silent");
	expect(relay.kill).not.toHaveBeenCalled();
});

it("four checks and 30 s close only existing local relay, same-pin recovery is not authority", async () => {
	const f = fixture(), relay = await attachA(f);
	await f.shell.call("read", b, bid);
	f.mode("soft");
	for (const at of [10_000,20_000,30_000,40_000]) {
		f.at(at);
		const health = await f.shell.call("health-check", a, aid);
		expect(health.phase).toBe(at === 40_000 ? "unreachable" : "reconnecting-silent");
	}
	expect(relay.kill).toHaveBeenCalledTimes(1);
	expect((await f.shell.call("health", b, bid)).phase).toBe("connected");
	expect(f.bridge.pin(a)).toBe(aid);
	f.at(43_000); f.mode("ok");
	expect((await f.shell.call("health-check", a, aid)).phase).toBe("reachable-needs-verification");
	expect(await f.shell.call("terminal", a, "s1")).toBeNull();
	expect(f.launch).toHaveBeenCalledTimes(1);
	// A person's explicit normal read is the only renewal path.
	await f.shell.call("read", a, aid);
	expect((await f.shell.call("health", a, aid)).phase).toBe("connected");
	expect(await f.shell.call("terminal", a, "s1")).toBe(2);
});

it("auth refusal closes immediately, B remains fresh; no auto retry", async () => {
	const f = fixture(), relay = await attachA(f);
	await f.shell.call("read", b, bid);
	f.at(10_000); f.mode("auth");
	const h = await f.shell.call("health-check", a, aid);
	expect(h).toMatchObject({ phase: "refused", failure: "auth-rejected" });
	expect(relay.kill).toHaveBeenCalledTimes(1);
	expect((await f.shell.call("health", b, bid)).phase).toBe("connected");
	const count = f.run.mock.calls.length;
	f.at(60_000);
	expect((await f.shell.call("health-check", a, aid)).phase).toBe("refused");
	expect(f.run).toHaveBeenCalledTimes(count);
});

it("one explicit read supersedes an old held health result without closing new relay", async () => {
	const f = fixture(), oldRelay = await attachA(f);
	f.at(10_000);
	const held = f.hold();
	const check = f.shell.call("health-check", a, aid);
	await tick();
	await f.shell.call("read", a, aid);
	expect(oldRelay.kill).toHaveBeenCalled();
	expect(await f.shell.call("terminal", a, "s1", "interactive")).toBe(2);
	const newRelay = f.relays[1];
	held.resolve(JSON.stringify(snapshot(bid)));
	await check;
	expect(newRelay.kill).not.toHaveBeenCalled();
	expect((await f.shell.call("health", a, aid)).phase).toBe("connected");
});

it("manual Disconnect cancels held check and late result cannot reconnect", async () => {
	const f = fixture(), relay = await attachA(f);
	f.at(10_000);
	const held = f.hold();
	const check = f.shell.call("health-check", a, aid);
	await tick();
	f.shell.send("disconnect", a);
	held.resolve(JSON.stringify(snapshot(aid)));
	expect(await check).toBeNull();
	expect(relay.kill).toHaveBeenCalledTimes(1);
	expect(await f.shell.call("health", a, aid)).toBeNull();
	expect(await f.shell.call("terminal", a, "s1")).toBeNull();
});

it("predicate denies pending consent after a missed health check without starting shell", async () => {
	const waiting = deferred<boolean>();
	const f = fixture([{ ...w, hostId: aid }], () => waiting.promise);
	await f.shell.call("read", w, aid);
	const pending = f.shell.call("shell-input-authorize", w, alias);
	f.at(10_000); f.mode("soft");
	expect((await f.shell.call("health-check", w, aid)).phase).toBe("reconnecting-silent");
	waiting.resolve(true);
	expect(await pending).toBe(false);
	expect(await f.shell.call("terminal", w, alias, "shell-input")).toBeNull();
	expect(f.launch).not.toHaveBeenCalled();
});

it("stale main gate denies endpoint and task even with old exact local snapshot", async () => {
	const f = fixture([{ ...local, hostId: aid }]);
	await f.shell.call("read", local, aid);
	expect(f.bridge.newActionAllowed(local)).toBe(true);
	f.at(10_000); f.mode("soft");
	expect((await f.shell.call("health-check", local, aid)).phase).toBe("reconnecting-silent");
	expect(f.bridge.newActionAllowed(local)).toBe(false);
	expect(await f.bridge.task(local, aid, "p", "nonce", f.launch)).toBeNull();
	expect(await f.bridge.endpoint(local, aid, { action: "get" }, f.launch)).toBeNull();
	expect(f.launch).not.toHaveBeenCalled();
});

it("IPC health cannot run unsaved, unpinned, foreign renderer or before due time", async () => {
	const f = fixture();
	expect(await f.shell.call("health-check", a, aid)).toBeNull();
	expect(f.run).not.toHaveBeenCalled();
	await f.shell.call("read", a, aid);
	const h = await f.shell.call("health-check", a, aid);
	expect(h.phase).toBe("connected");
	expect(await f.shell.call("health-check", a, bid)).toBeNull();
	const foreign = f.shell.handlers.get("local-ssh:health-check")!;
	f.at(10_000);
	expect(await foreign({ sender: {}, senderFrame: {} }, a, aid)).toBeNull();
	// A normalized lookup alias cannot trigger a hard refusal on the exact accepted target.
	expect(await f.shell.call("health-check", { ...a, host: a.host.toUpperCase() }, aid)).toBeNull();
	expect((await f.shell.call("health", a, aid)).phase).toBe("connected");
	expect(f.run).toHaveBeenCalledTimes(1);
	expect(f.catalog.refresh).toHaveBeenCalledTimes(1);
});

it("health retirement emits exact owner+attachment notice once, never remote exit", async () => {
	const f = fixture(), relay = await attachA(f);
	const initial = await f.shell.call("health", a, aid);
	vi.mocked(f.shell.sender.send).mockClear();
	f.at(10_000); f.mode("auth");
	expect((await f.shell.call("health-check", a, aid)).phase).toBe("refused");
	expect(relay.kill).toHaveBeenCalledTimes(1);
	expect(f.shell.sender.send).toHaveBeenCalledExactlyOnceWith("local-ssh:terminal:1", null, false, {
		kind: "local-health-retired", binding: initial.binding, attachmentId: 1, reason: "refused",
	});
	// A late listener can read the single metadata receipt after open returned.
	expect(await f.shell.call("terminal-retirement", 1)).toEqual({ kind: "local-health-retired", binding: initial.binding, attachmentId: 1, reason: "refused" });
	expect(await f.shell.call("terminal-retirement", 2)).toBeNull();
	const readReceipt = f.shell.handlers.get("local-ssh:terminal-retirement")!;
	expect(await readReceipt({ sender: {}, senderFrame: {} }, 1)).toBeNull();
	// Local retirement has already removed live ownership. Late EOF and
	// process exit cannot masquerade as an actual remote worker exit.
	relay.stdout.end();
	relay.onExit.mock.calls[0][0](255);
	await tick();
	expect(f.shell.sender.send).toHaveBeenCalledTimes(1);
	f.shell.send("terminal:send", 1, key);
	expect(relay.kill).toHaveBeenCalledTimes(1);
	f.at(20_000); f.mode("ok");
	await f.shell.call("read", a, aid);
	expect(await f.shell.call("terminal", a, "s1", "interactive")).toBe(2);
	expect(await f.shell.call("terminal-retirement", 1)).toBeNull();
});

it("health retirement cannot reach a new renderer epoch or another host relay", async () => {
	const f = fixture(), relay = await attachA(f);
	vi.mocked(f.shell.sender.send).mockClear();
	(f.shell.sender as unknown as EventEmitter).emit("did-start-navigation");
	f.at(10_000); f.mode("auth");
	await f.shell.call("health-check", a, aid);
	expect(relay.kill).toHaveBeenCalledTimes(1);
	expect(f.shell.sender.send).not.toHaveBeenCalled();
	const g = fixture();
	await attachA(g);
	await g.shell.call("read", b, bid);
	expect(await g.shell.call("terminal", b, "s1", "interactive")).toBe(2);
	const otherRelay = g.relays[1];
	vi.mocked(g.shell.sender.send).mockClear();
	g.at(10_000); g.mode("auth");
	await g.shell.call("health-check", a, aid);
	expect(otherRelay.kill).not.toHaveBeenCalled();
	expect(g.shell.sender.send).not.toHaveBeenCalled();
});

it("bound read rejects old epoch and wrong owner after a fresh explicit read", async () => {
	const f = fixture();
	const first = await f.shell.rawCall("read-bound", a, aid);
	expect(first.health.binding.hostId).toBe(aid);
	const next = await f.shell.rawCall("read-bound", a, aid);
	expect(next.health.binding.epoch).toBeGreaterThan(first.health.binding.epoch);
	f.at(10_000);
	expect(await f.shell.rawCall("health-check", a, first.health.binding)).toBeNull();
	expect(f.run).toHaveBeenCalledTimes(2);
	expect(await f.shell.rawCall("terminal", a, "s1", undefined, first.health.binding)).toBeNull();
	expect(await f.shell.rawCall("terminal", a, "s1")).toBeNull();
	expect((await f.shell.rawCall("health", a, next.health.binding)).phase).toBe("connected");
	f.shell.sender.emit("did-start-navigation");
	expect(await f.shell.rawCall("health-check", a, next.health.binding)).toBeNull();
	expect(f.run).toHaveBeenCalledTimes(2);
});
