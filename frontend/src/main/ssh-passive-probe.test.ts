import { afterEach, expect, it, vi } from "vitest";
import type { SshCatalogEntry, SshTarget } from "../shared/host-snapshot";
import { createSshBridge, readViaSsh } from "./ssh-read";

const a = { host: "a.example.invalid", port: 2222, user: "fixture", profile: "pilot" as const };
const b = { ...a, host: "b.example.invalid" };
const aid = "h_01234567-1234-1234-1234-123456789abc";
const bid = "h_22222222-2222-2222-2222-222222222222";
const grant = { session: "s1", generation: "g1", grantId: "grant1", expiresAt: "2099-01-02T00:00:00Z" };
const snapshot = (hostId: string, generation = grant.generation) => ({
	hostId, apiVersion: 1, projects: [{ id: "p", name: "fixture" }],
	sessions: [{ id: "s1", projectId: "p", isTerminated: false, activity: { state: "active" }, interactive: { ...grant, generation } }],
});
const deferred = <T>() => {
	let resolve!: (value: T) => void;
	const promise = new Promise<T>(res => { resolve = res; });
	return { promise, resolve };
};
function fixture() {
	let rows: SshCatalogEntry[] = [{ ...a, hostId: aid }, { ...b, hostId: bid }];
	const catalog = {
		list: vi.fn(async () => rows),
		register: vi.fn(async () => rows[0]),
		refresh: vi.fn(async (target: SshTarget) => rows.find(row => row.host === target.host)!),
		remove: vi.fn(async (id: string) => { rows = rows.filter(row => row.hostId !== id); return true; }),
	};
	return { catalog, rows: (next: SshCatalogEntry[]) => { rows = next; } };
}
afterEach(() => vi.unstubAllEnvs());

it("passive probe never adopts a different session/grant or writes catalog", async () => {
	const { catalog } = fixture();
	let raw = JSON.stringify(snapshot(aid));
	const run = vi.fn(async () => raw);
	const bridge = createSshBridge(run, catalog);
	expect(await bridge.read(a, aid)).toEqual(snapshot(aid));
	const selected = bridge.sessionFor(a, "s1");
	expect(selected?.interactive).toEqual(grant);
	raw = JSON.stringify({ ...snapshot(aid, "different-grant-generation"), sessions: [...snapshot(aid).sessions, { id: "foreign", projectId: "p" }] });
	expect(await bridge.probeKnown(a, aid)).toEqual({ kind: "verified", hostId: aid });
	expect(bridge.sessionFor(a, "s1")).toBe(selected);
	expect(bridge.sessionFor(a, "foreign")).toBeUndefined();
	expect(bridge.pin(a)).toBe(aid);
	expect(catalog.refresh).toHaveBeenCalledTimes(1);
	expect(catalog.register).not.toHaveBeenCalled();
	expect(catalog.remove).not.toHaveBeenCalled();
	expect(run).toHaveBeenCalledTimes(2);
});

it("passive probe does not run first connection, wrong expected pin/profile or no catalog", async () => {
	const { catalog } = fixture();
	const run = vi.fn(async () => JSON.stringify(snapshot(aid)));
	const bridge = createSshBridge(run, catalog);
	expect(await bridge.probeKnown(a, aid)).toBeNull();
	expect(run).not.toHaveBeenCalled();
	await bridge.read(a, aid);
	expect(await bridge.probeKnown(a, bid)).toBeNull();
	expect(await bridge.probeKnown({ ...a, profile: "windows-pilot" }, aid)).toBeNull();
	expect(await bridge.probeKnown({ ...a, host: "-o" }, aid)).toBeNull();
	expect(run).toHaveBeenCalledTimes(1);
	const ephemeral = createSshBridge(run);
	await ephemeral.read(a);
	expect(await ephemeral.probeKnown(a, aid)).toBeNull();
	expect(run).toHaveBeenCalledTimes(2);
});

it.each([
	["replacement", JSON.stringify(snapshot(bid)), "identity-mismatch"],
	["malformed", "bad JSON", "unverified"],
	["duplicate worker", JSON.stringify({ ...snapshot(aid), sessions: [...snapshot(aid).sessions, ...snapshot(aid).sessions] }), "unverified"],
])("passive evidence %s returns typed refusal only, no mutation", async (_, raw, kind) => {
	const { catalog } = fixture();
	const run = vi.fn().mockResolvedValueOnce(JSON.stringify(snapshot(aid))).mockResolvedValueOnce(raw);
	const bridge = createSshBridge(run, catalog);
	await bridge.read(a, aid);
	const selected = bridge.sessionFor(a, "s1");
	expect(await bridge.probeKnown(a, aid)).toEqual({ kind });
	expect(bridge.sessionFor(a, "s1")).toBe(selected);
	expect(bridge.pin(a)).toBe(aid);
	expect(catalog.refresh).toHaveBeenCalledTimes(1);
	expect(catalog.register).not.toHaveBeenCalled();
});

it("held probe does not block B, duplicate A, or overwrite explicit new A selection", async () => {
	const { catalog } = fixture();
	const hold = deferred<string>(), entered = deferred<void>();
	let held = false;
	const run = vi.fn(async (target: SshTarget) => {
		if (target.host === a.host && held) {
			held = false; entered.resolve(); return hold.promise;
		}
		return JSON.stringify(snapshot(target.host === a.host ? aid : bid, "fresh"));
	});
	const bridge = createSshBridge(run, catalog);
	await bridge.read(a, aid); await bridge.read(b, bid);
	held = true;
	const oldProbe = bridge.probeKnown(a, aid);
	await entered.promise;
	expect(await bridge.probeKnown(a, aid)).toBeNull();
	expect(await bridge.probeKnown(b, bid)).toEqual({ kind: "verified", hostId: bid });
	// Explicit foreground read remains the existing path, not blocked by a
	// bounded read-only old probe. Old settlement cannot affect it.
	await bridge.read(a, aid);
	const newer = bridge.sessionFor(a, "s1");
	hold.resolve(JSON.stringify(snapshot(aid, "old")));
	expect(await oldProbe).toBeNull();
	expect(bridge.sessionFor(a, "s1")).toBe(newer);
	expect(newer?.interactive?.generation).toBe("fresh");
	expect(bridge.sessionFor(b, "s1")?.interactive?.generation).toBe("fresh");
});

it.each(["disconnect", "forget"])("held probe cannot revive %s", async action => {
	const { catalog } = fixture();
	const hold = deferred<string>(), entered = deferred<void>();
	const run = vi.fn().mockResolvedValueOnce(JSON.stringify(snapshot(aid))).mockImplementationOnce(() => { entered.resolve(); return hold.promise; });
	const bridge = createSshBridge(run, catalog);
	await bridge.read(a, aid);
	const pending = bridge.probeKnown(a, aid);
	await entered.promise;
	if (action === "forget") expect(await bridge.forget(a, aid)).toBe(true);
	else bridge.disconnect(a);
	hold.resolve(JSON.stringify(snapshot(aid)));
	expect(await pending).toBeNull();
	expect(bridge.sessionFor(a, "s1")).toBeUndefined();
	expect(await bridge.probeKnown(a, aid)).toBeNull();
	expect(catalog.refresh).toHaveBeenCalledTimes(1);
});

it("catalog changed during probe is not a valid recovery and is not recreated", async () => {
	const { catalog, rows } = fixture();
	const hold = deferred<string>(), entered = deferred<void>();
	const run = vi.fn().mockResolvedValueOnce(JSON.stringify(snapshot(aid))).mockImplementationOnce(() => { entered.resolve(); return hold.promise; });
	const bridge = createSshBridge(run, catalog);
	await bridge.read(a, aid);
	const pending = bridge.probeKnown(a, aid);
	await entered.promise;
	rows([{ ...a, hostId: bid }]);
	hold.resolve(JSON.stringify(snapshot(aid)));
	expect(await pending).toEqual({ kind: "identity-mismatch" });
	expect(catalog.refresh).toHaveBeenCalledTimes(1);
	expect(catalog.register).not.toHaveBeenCalled();
	expect(bridge.pin(a)).toBe(aid);
});

it("catalog unavailable before probe is local failure without SSH", async () => {
	const { catalog } = fixture();
	const run = vi.fn(async () => JSON.stringify(snapshot(aid)));
	const bridge = createSshBridge(run, catalog);
	await bridge.read(a, aid);
	catalog.list.mockRejectedValueOnce(new Error("synthetic catalog unavailable"));
	expect(await bridge.probeKnown(a, aid)).toEqual({ kind: "local-not-ready" });
	expect(run).toHaveBeenCalledTimes(1);
});

it("local self identity change or unknown never grants passive recovery", async () => {
	const { catalog } = fixture();
	let local: string | null = bid;
	const bridge = createSshBridge(async () => JSON.stringify(snapshot(aid)), catalog, async () => local);
	await bridge.read(a, aid);
	local = null;
	expect(await bridge.probeKnown(a, aid)).toEqual({ kind: "local-not-ready" });
	local = aid;
	expect(await bridge.probeKnown(a, aid)).toEqual({ kind: "identity-mismatch" });
});

it.each([
	["ssh", 255, "ssh: connect to host a.example.invalid port 2222: Connection refused", "unanswered"],
	["ssh", 255, "Connection timed out during banner exchange\nConnection to a.example.invalid port 2222 timed out", "unanswered"],
	["ssh", 255, "ssh: Could not resolve hostname a.example.invalid: Temporary failure in name resolution", "unanswered"],
	["ssh", 255, "a fixture unrecognized stderr", "unverified"],
	["ssh", 255, "ssh: connect to host a.example.invalid port 2222: Operation not permitted", "unverified"],
	["ssh", 255, "Host key verification failed.", "host-key-rejected"],
	["ssh", 255, "fixture@a.example.invalid: Permission denied (publickey).", "auth-rejected"],
	["ssh-keygen", 1, "", "host-key-rejected"],
])("strict recognized local diagnostic %s classified without exposing details", async (stage, code, stderr, kind) => {
	vi.stubEnv("SSH_AUTH_SOCK", "/synthetic-only");
	const { catalog } = fixture();
	const invoke = vi.fn(async (file: string) => {
		if (file === "/usr/bin/" + stage) throw { code, stderr };
		return { stdout: "", stderr: "" };
	});
	let first = true;
	const run = async (target: SshTarget) => {
		if (first) { first = false; return JSON.stringify(snapshot(aid)); }
		return readViaSsh(target, invoke as unknown as Parameters<typeof readViaSsh>[1]);
	};
	const bridge = createSshBridge(run, catalog);
	await bridge.read(a, aid);
	expect(await bridge.probeKnown(a, aid)).toEqual({ kind });
	expect(invoke).toHaveBeenCalled();
	expect(catalog.refresh).toHaveBeenCalledTimes(1);
});

it("no system SSH agent is local not-ready (no fake executable calls)", async () => {
	vi.stubEnv("SSH_AUTH_SOCK", "");
	const { catalog } = fixture();
	const invoke = vi.fn();
	let first = true;
	const run = async (target: SshTarget) => {
		if (first) { first = false; return JSON.stringify(snapshot(aid)); }
		return readViaSsh(target, invoke as unknown as Parameters<typeof readViaSsh>[1]);
	};
	const bridge = createSshBridge(run, catalog);
	await bridge.read(a, aid);
	expect(await bridge.probeKnown(a, aid)).toEqual({ kind: "local-not-ready" });
	expect(invoke).not.toHaveBeenCalled();
});

it("Auto-pinned passive probe requires positive same family and never refreshes pin", async () => {
	const saved = { ...a, hostId: aid, autoOSFamily: "unix" as const };
	const { catalog, rows } = fixture();
	rows([saved]);
	let raw = JSON.stringify({ ...snapshot(aid), osFamily: "unix" });
	const run = vi.fn(async () => raw);
	const bridge = createSshBridge(run, catalog);
	expect(await bridge.read(a, aid)).not.toBeNull();
	const selected = bridge.sessionFor(a, "s1");
	expect(await bridge.probeKnown(a, aid)).toEqual({ kind: "verified", hostId: aid });
	raw = JSON.stringify(snapshot(aid));
	expect(await bridge.probeKnown(a, aid)).toEqual({ kind: "identity-mismatch" });
	raw = JSON.stringify({ ...snapshot(aid), osFamily: "windows" });
	expect(await bridge.probeKnown(a, aid)).toEqual({ kind: "identity-mismatch" });
	const count = run.mock.calls.length;
	rows([{ ...a, hostId: aid }]);
	expect(await bridge.probeKnown(a, aid)).toEqual({ kind: "identity-mismatch" });
	expect(run).toHaveBeenCalledTimes(count);
	expect(bridge.sessionFor(a, "s1")).toBe(selected);
	expect(catalog.refresh).toHaveBeenCalledTimes(1);
	expect(catalog.register).not.toHaveBeenCalled();
});
