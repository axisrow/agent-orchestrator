import { test } from "vitest";
import assert from "node:assert/strict";
import {
	SSH_CONNECTED_CHECK_MS, SSH_MISSED_CHECK_RETRY_MS,
	verifiedSshHealth, beginPassiveSshCheck, acknowledgeExistingSshTraffic,
	settlePassiveSshCheck, disconnectPassiveSsh,
	passiveSshBlocksNewAction, passiveSshBlocksExistingHumanInput,
} from "./ssh-host-health.ts";

const binding = (hostId, epoch = 1, targetKey = "pilot:" + hostId) => ({ hostId, targetKey, epoch });
const verified = (id = "A") => verifiedSshHealth(binding(id), 0);
const begin = (h, at, visible = true) => {
	const started = beginPassiveSshCheck(h, at, visible);
	assert.ok(started);
	return started;
};
const observed = (h, at, result = { kind: "unanswered" }) => {
	const { health, ticket } = begin(h, at);
	return settlePassiveSshCheck(health, ticket, result, at);
};

test("actual donor timings: count AND elapsed threshold; no timer-only drop", () => {
	let a = verified();
	assert.equal(a.nextCheckAt, SSH_CONNECTED_CHECK_MS);
	for (const at of [10_000, 13_000, 16_000, 19_000]) {
		const r = observed(a, at);
		a = r.health;
		assert.equal(a.phase, "reconnecting-silent");
		assert.equal(a.nextCheckAt, at + SSH_MISSED_CHECK_RETRY_MS);
		assert.equal(r.closeLocalRelay, false);
	}
	const r = observed(a, 40_000);
	assert.equal(r.health.phase, "unreachable");
	assert.equal(r.closeLocalRelay, true);
	assert.equal(observed(r.health, 43_000).closeLocalRelay, false);
});

test("four distinct failures over 30 s drop A only, not healthy B", () => {
	let a = verified(), b = verified("B");
	for (const at of [10_000, 20_000, 30_000, 40_000]) {
		const r = observed(a, at);
		a = r.health;
		assert.equal(r.closeLocalRelay, at === 40_000);
	}
	assert.equal(a.phase, "unreachable");
	assert.equal(b.phase, "connected");
	assert.equal(passiveSshBlocksNewAction(b), false);
});

test("two failed checks across sleep never close the relay", () => {
	let a = observed(verified(), 10_000).health;
	const r = observed(a, 600_000);
	assert.equal(r.health.failed.checks, 2);
	assert.equal(r.health.phase, "reconnecting-silent");
	assert.equal(r.closeLocalRelay, false);
});

test("exact existing inbound traffic suppresses silent failure count", () => {
	let a = observed(verified(), 10_000).health;
	const stale = acknowledgeExistingSshTraffic(a, binding("B"), 11_000);
	assert.strictEqual(stale, a);
	a = acknowledgeExistingSshTraffic(a, a.binding, 12_000);
	const r = observed(a, 23_000);
	assert.equal(r.health.phase, "reconnecting-answering");
	assert.equal(r.health.failed, undefined);
	assert.equal(passiveSshBlocksNewAction(r.health), true);
	// A false blocker is NOT main-process authorization to type.
	assert.equal(passiveSshBlocksExistingHumanInput(r.health), false);
	const silent = observed(r.health, 27_000);
	assert.equal(silent.health.phase, "reconnecting-silent");
	assert.equal(passiveSshBlocksExistingHumanInput(silent.health), true);
});

test("silent failure keeps draft intact without automatic send or buffering", () => {
	const a = observed(verified(), 10_000).health;
	const draft = "not yet sent";
	const writes = [];
	if (!passiveSshBlocksNewAction(a)) writes.push(draft);
	if (!passiveSshBlocksExistingHumanInput(a)) writes.push("input");
	assert.deepEqual(writes, []);
	assert.equal(draft, "not yet sent");
});

test("same-pin passive recovery clears failures but cannot restore authority", () => {
	let a = observed(verified(), 10_000).health;
	const r = observed(a, 13_000, { kind: "verified", hostId: "A" });
	assert.equal(r.health.phase, "reachable-needs-verification");
	assert.equal(r.health.failed, undefined);
	assert.equal(passiveSshBlocksNewAction(r.health), true);
	assert.equal(passiveSshBlocksExistingHumanInput(r.health), true);
	const independentlyVerified = verifiedSshHealth(binding("A", 2), 14_000);
	assert.equal(passiveSshBlocksNewAction(independentlyVerified), false);
});

test("passive success after actual relay drop cannot reopen the relay", () => {
	let a = verified();
	for (const at of [10_000, 20_000, 30_000, 40_000]) a = observed(a, at).health;
	const r = observed(a, 43_000, { kind: "verified", hostId: "A" });
	assert.equal(r.health.phase, "reachable-needs-verification");
	assert.equal(r.health.relayMayRemain, false);
	assert.equal(r.closeLocalRelay, false);
	assert.equal(passiveSshBlocksNewAction(r.health), true);
});

for (const kind of ["host-key-rejected", "auth-rejected", "identity-mismatch", "unverified", "unknown-future-failure"]) {
	test("hard refusal: " + kind + " closes immediately without retry", () => {
		const r = observed(verified(), 10_000, { kind });
		assert.equal(r.health.phase, "refused");
		assert.equal(r.closeLocalRelay, true);
		assert.equal(beginPassiveSshCheck(r.health, 100_000, true), undefined);
		assert.equal(passiveSshBlocksExistingHumanInput(r.health), true);
		assert.equal(r.health.binding.hostId, "A");
	});
}

test("wrong pinned identity presented as success is immediate refusal", () => {
	const r = observed(verified(), 10_000, { kind: "verified", hostId: "B" });
	assert.equal(r.health.phase, "refused");
	assert.equal(r.health.binding.hostId, "A");
	assert.equal(r.closeLocalRelay, true);
});

test("local readiness failure is not a remote silent failure", () => {
	const first = observed(verified(), 10_000).health;
	const r = observed(first, 13_000, { kind: "local-not-ready" });
	assert.equal(r.health.phase, "local-not-ready");
	assert.equal(r.health.failed, undefined);
	assert.equal(r.closeLocalRelay, false);
	assert.equal(passiveSshBlocksNewAction(r.health), true);
});

test("one in-flight exact target; B can independently complete", () => {
	const a = begin(verified(), 10_000);
	assert.equal(beginPassiveSshCheck(a.health, 10_001, true), undefined);
	const b = begin(verified("B"), 10_000);
	const r = settlePassiveSshCheck(b.health, b.ticket, { kind: "verified", hostId: "B" }, 10_010);
	assert.equal(r.health.phase, "connected");
	assert.strictEqual(a.health.inFlight, a.ticket);
});

test("Disconnect and Forget discard late settlement and stop retry", () => {
	for (const action of ["Disconnect", "Forget"]) {
		const a = begin(verified(), 10_000);
		const disconnected = disconnectPassiveSsh(a.health);
		assert.equal(disconnected.closeLocalRelay, true, action);
		const late = settlePassiveSshCheck(disconnected.health, a.ticket, { kind: "verified", hostId: "A" }, 10_010);
		assert.strictEqual(late.health, disconnected.health);
		assert.equal(beginPassiveSshCheck(late.health, 100_000, true), undefined);
	}
});

test("old profile or connection epoch cannot settle new current attempt", () => {
	const a = begin(verified(), 10_000);
	const b = begin(verifiedSshHealth(binding("A", 2, "windows-pilot:A"), 0), 10_000);
	const stale = settlePassiveSshCheck(b.health, a.ticket, { kind: "auth-rejected" }, 10_001);
	assert.strictEqual(stale.health, b.health);
	assert.equal(stale.closeLocalRelay, false);
	const fresh = settlePassiveSshCheck(b.health, b.ticket, { kind: "verified", hostId: "A" }, 10_002);
	assert.equal(fresh.health.phase, "connected");
});

test("same-epoch stale ticket cannot overwrite a newer successful attempt", () => {
	const a = begin(verified(), 10_000);
	const first = settlePassiveSshCheck(a.health, a.ticket, { kind: "verified", hostId: "A" }, 10_001);
	const b = begin(first.health, 20_001);
	const second = settlePassiveSshCheck(b.health, b.ticket, { kind: "verified", hostId: "A" }, 20_002);
	const late = settlePassiveSshCheck(second.health, a.ticket, { kind: "unanswered" }, 30_000);
	assert.strictEqual(late.health, second.health);
});

test("no health probe while hidden or before due time", () => {
	const a = verified();
	assert.equal(beginPassiveSshCheck(a, 9_999, true), undefined);
	assert.equal(beginPassiveSshCheck(a, 20_000, false), undefined);
	assert.ok(beginPassiveSshCheck(a, 20_000, true));
});

test("invalid binding or clock cannot start a probe", () => {
	assert.equal(verifiedSshHealth(binding("", 1), 0), undefined);
	assert.equal(verifiedSshHealth(binding("A"), Number.NaN), undefined);
	const a = verified();
	assert.equal(beginPassiveSshCheck(a, -1, true), undefined);
	assert.equal(beginPassiveSshCheck(a, Infinity, true), undefined);
});
