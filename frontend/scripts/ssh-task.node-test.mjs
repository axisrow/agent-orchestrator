import assert from "node:assert/strict";
import { it } from "node:test";
import { readFileSync } from "node:fs";
import { stripTypeScriptTypes } from "node:module";

// Execute the actual source without the renderer dependency graph or a build.
// The two relative runtime imports are resolved to the exact source modules.
const source = path => stripTypeScriptTypes(readFileSync(new URL(path, import.meta.url), "utf8"));
const moduleUrl = code => "data:text/javascript;base64," + Buffer.from(code).toString("base64");
const host = moduleUrl(source("../src/shared/host-snapshot.ts"));
const invalidation = moduleUrl(source("../src/renderer/lib/remote-worker-terminal-invalidation.ts").replace("../../shared/host-snapshot", host));
const helper = moduleUrl(source("../src/renderer/lib/ssh-task.ts").replace("../../shared/host-snapshot", host).replace("./remote-worker-terminal-invalidation", invalidation));
const { createSshTask, createTaskRouteEpoch } = await import(helper);

let fixtureID = 0;
const held = () => {
	let resolve;
	const promise = new Promise(r => { resolve = r; });
	return { promise, resolve };
};
function fixture() {
	const hostId = "host-" + ++fixtureID, projectId = "p";
	const target = { host: "127.0.0.1", user: "fixture", port: 2222 };
	const worker = { id: "worker", projectId, isTerminated: false, activity: { state: "idle" }, manual: { worker: "worker", generation: "manual-claude-1", start: false } };
	const snapshot = { apiVersion: 1, hostId, taskProject: projectId, endpointAgent: "claude-code", projects: [{ id: projectId, name: "P" }], sessions: [worker] };
	let connection = { target, snapshot, checkedAt: 1 };
	const epochs = createTaskRouteEpoch();
	let epoch = epochs.enter();
	const calls = [], accepted = [], server = new Map();
	const bridge = {
		profile: async () => ({ hostId, endpoint: { configured: true, credentialMode: "session", credentialHeld: true } }),
		task: async (...args) => {
			calls.push(args);
			const key = args[3];
			if (!server.has(key)) server.set(key, { sessionId: worker.id });
			return server.get(key);
		},
		refresh: async () => {
			connection = { target, snapshot, checkedAt: connection.checkedAt + 1 };
			return snapshot;
		},
	};
	function submit() {
		const bound = connection, route = epoch;
		const selected = refreshed => epochs.isCurrent(route) && (refreshed ? connection.snapshot === refreshed : connection === bound) ? connection : undefined;
		return createSshTask(bound, hostId, projectId, {
			...bridge, selected,
			accept: (id, refreshed) => {
				if (!selected(refreshed)) return false;
				accepted.push(id);
				return true;
			},
		});
	}
	return { hostId, projectId, snapshot, worker, calls, accepted, server, bridge, submit,
		routeChange() { epochs.retire(epoch); epoch = epochs.enter(); },
		reconnect(next = snapshot, marker) { connection = { target, snapshot: next, checkedAt: connection.checkedAt + 1, ...(marker && { invalidatedTerminalWorkerIds: [worker.id] }) }; },
	};
}

it("suppresses a concurrent same tuple, accepts the verified row and rotates only after acceptance", async () => {
	const f = fixture(), gate = held(), task = f.bridge.task;
	f.bridge.task = async (...args) => { const result = await task(...args); await gate.promise; return result; };
	const first = f.submit();
	assert.ok((await f.submit()).code);
	gate.resolve();
	assert.equal((await first).sessionId, "worker");
	assert.deepEqual(f.accepted, ["worker"]);
	assert.equal(f.calls.length, 1);
	f.bridge.task = task;
	assert.equal((await f.submit()).sessionId, "worker");
	assert.notEqual(f.calls[0][3], f.calls[1][3]);
});

it("retains the request across lost ACK and explicit reconnect, one server record in the idempotent fixture", async () => {
	const f = fixture(), task = f.bridge.task;
	f.bridge.task = async (...args) => { await task(...args); return null; };
	assert.ok((await f.submit()).code);
	f.routeChange();
	f.reconnect();
	f.bridge.task = task;
	assert.equal((await f.submit()).sessionId, "worker");
	assert.equal(f.calls.length, 2);
	assert.equal(f.calls[0][3], f.calls[1][3]);
	assert.equal(f.server.size, 1);
	assert.deepEqual(f.accepted, ["worker"]);
});

it("A→B→A retires an old route even when its host and saved connection return unchanged", async () => {
	const f = fixture(), gate = held(), entered = held(), task = f.bridge.task;
	f.bridge.task = async (...args) => { const result = await task(...args); entered.resolve(); await gate.promise; return result; };
	const first = f.submit();
	await entered.promise;
	f.routeChange(); // A to B
	f.routeChange(); // B back to A
	gate.resolve();
	assert.ok((await first).code);
	assert.deepEqual(f.accepted, []);
	f.bridge.task = task;
	assert.equal((await f.submit()).sessionId, "worker");
	assert.equal(f.calls[0][3], f.calls[1][3]);
	assert.equal(f.server.size, 1);
});

it("A/p→A/q during refresh cannot open the old project's worker", async () => {
	const f = fixture(), gate = held(), entered = held(), refresh = f.bridge.refresh;
	f.bridge.refresh = async (...args) => { entered.resolve(); await gate.promise; return refresh(...args); };
	const first = f.submit();
	await entered.promise;
	f.routeChange(); // same host, another project
	gate.resolve();
	assert.ok((await first).code);
	assert.deepEqual(f.accepted, []);
	f.routeChange(); // explicit return to original project
	f.bridge.refresh = refresh;
	assert.equal((await f.submit()).sessionId, "worker");
	assert.equal(f.calls[0][3], f.calls[1][3]);
	assert.equal(f.server.size, 1);
});

it("rejects replaced connection after profile or ACK, retaining a possibly committed ID", async () => {
	const f = fixture(), profile = f.bridge.profile, task = f.bridge.task;
	f.bridge.profile = async () => { const result = await profile(); f.reconnect(); return result; };
	assert.ok((await f.submit()).code);
	assert.equal(f.calls.length, 0);
	f.bridge.profile = profile;
	f.bridge.task = async (...args) => { const result = await task(...args); f.reconnect(); return result; };
	assert.ok((await f.submit()).code);
	assert.deepEqual(f.accepted, []);
	f.bridge.task = task;
	assert.equal((await f.submit()).sessionId, "worker");
	assert.equal(f.calls[0][3], f.calls[1][3]);
	assert.equal(f.server.size, 1);
});

it("refuses profiles without existing scoped credentials and invalidated, ended or start-required workers", async () => {
	const f = fixture(), profile = f.bridge.profile, refresh = f.bridge.refresh;
	for (const result of [null, { hostId: "foreign", endpoint: { configured: true, credentialMode: "hostEnv" } }, { hostId: f.hostId, endpoint: { configured: true, credentialMode: "session", credentialHeld: false } }]) {
		f.bridge.profile = async () => result;
		assert.ok((await f.submit()).code);
	}
	assert.equal(f.calls.length, 0);
	f.bridge.profile = profile;
	const w = f.worker;
	for (const worker of [{ ...w, projectId: "q" }, { ...w, isTerminated: true }, { ...w, activity: { state: "unknown" } }, { ...w, activity: { state: "exited" } }, { ...w, manual: { ...w.manual, start: true } }, { ...w, manual: undefined }]) {
		f.bridge.refresh = async () => {
			const snapshot = { ...f.snapshot, sessions: [worker] };
			f.reconnect(snapshot);
			return snapshot;
		};
		assert.ok((await f.submit()).code);
	}
	f.bridge.refresh = async () => { f.reconnect(f.snapshot, true); return f.snapshot; };
	assert.ok((await f.submit()).code);
	assert.deepEqual(f.accepted, []);
	f.bridge.refresh = refresh;
	assert.equal((await f.submit()).sessionId, "worker");
	assert.equal(new Set(f.calls.map(c => c[3])).size, 1);
	assert.equal(f.server.size, 1);
});
