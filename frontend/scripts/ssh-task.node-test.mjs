import assert from "node:assert/strict";
import { it } from "node:test";
import { createSshTask } from "../src/renderer/lib/ssh-task.ts";

function fixture() {
	const target = { host: "127.0.0.1", user: "fixture", port: 2222 };
	const snapshot = {
		hostId: "box", taskProject: "p", projects: [{ id: "p" }], endpointAgent: "claude-code",
		sessions: [{ id: "worker", projectId: "p", manual: { worker: "worker", start: false } }],
	};
	const calls = [];
	const bridge = {
		selected: () => true,
		profile: async () => ({ endpoint: { configured: true, credentialMode: "session", credentialHeld: true } }),
		task: async (...args) => { calls.push(args); return { sessionId: "worker" }; },
		refresh: async () => snapshot,
	};
	const submit = (host = "box", project = "p") => createSshTask({ target, snapshot }, host, project, bridge);
	return { target, snapshot, calls, bridge, submit };
}

it("submits only the pinned tuple and request ID, suppresses overlap and renews after visibility", async () => {
	const { submit, calls, target } = fixture();
	const first = submit();
	assert.ok((await submit()).code);
	assert.equal((await first).sessionId, "worker");
	assert.equal(calls.length, 1);
	assert.deepEqual(calls[0], [target, "box", "p", calls[0][3]]);
	assert.ok(calls[0][3]);
	await submit();
	assert.notEqual(calls[0][3], calls[1][3]);
});

it("refuses wrong scope, offline, unauthorized, missing profile/key or changed selection before dispatch", async () => {
	const { submit, calls, bridge } = fixture();
	assert.ok((await submit("other")).code);
	assert.ok((await submit("box", "other")).code);
	for (const result of [null, { code: "DENIED" }, { endpoint: { configured: false } },
		{ endpoint: { configured: true, credentialMode: "session", credentialHeld: false } }]) {
		bridge.profile = async () => result;
		assert.ok((await submit()).code);
	}
	const valid = fixture().bridge.profile;
	bridge.profile = () => { bridge.selected = () => false; return valid(); };
	assert.ok((await submit()).code);
	assert.equal(calls.length, 0);
});

it("reuses the durable ID after lost ack or invisible, wrong, exited or read-only worker", async () => {
	const { submit, calls, bridge, snapshot } = fixture();
	const task = bridge.task;
	bridge.task = async (...args) => { await task(...args); return null; };
	assert.ok((await submit()).code);
	bridge.task = task;
	const worker = snapshot.sessions[0];
	for (const result of [null, { ...snapshot, hostId: "other" }, { ...snapshot, taskProject: "other" },
		...[[], [{ ...worker, projectId: "other" }], [{ ...worker, manual: undefined }],
			[{ ...worker, manual: { worker: "worker", start: true } }]].map(sessions => ({ ...snapshot, sessions }))]) {
		bridge.refresh = async () => result;
		assert.ok((await submit()).code);
	}
	bridge.refresh = async () => snapshot;
	assert.equal((await submit()).sessionId, "worker");
	assert.equal(new Set(calls.map(call => call[3])).size, 1);
});

it("never opens after a disconnect during refresh or an explicit refusal", async () => {
	const { submit, bridge, snapshot } = fixture();
	bridge.selected = refreshed => refreshed !== snapshot;
	assert.ok((await submit()).code);
	bridge.selected = () => true;
	bridge.task = async () => ({ code: "MANUAL_TASK_REFUSED" });
	assert.deepEqual(await submit(), { code: "MANUAL_TASK_REFUSED" });
});
