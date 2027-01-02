import { retainSshRelayOnHealth } from "./ssh-health-view.ts";
import { isExactRetainedSshRelay } from "./ssh-health-view.ts";
import { test } from "vitest";
import assert from "node:assert/strict";
import {
	readSshHealthView, adoptFreshSshHealthBinding, matchSshHealthView,
	boundSshHealthBlocksNewAction,
} from "./ssh-health-view.ts";

const A = "h_01234567-1234-1234-1234-123456789abc";
const B = "h_22222222-2222-2222-2222-222222222222";
const binding = (hostId = A, epoch = 5, targetKey = "pilot:fixture@a.example.invalid:2222") => ({ hostId, targetKey, epoch });
const fresh = (b = binding()) => ({ binding: b, phase: "connected", needsFreshVerification: false });
const stale = (b = binding()) => ({ binding: b, phase: "reconnecting-silent", needsFreshVerification: true, failure: "unanswered" });

test("exact bound normal read adopts only fresh snapshot's host identity", () => {
	assert.deepEqual(adoptFreshSshHealthBinding(A, fresh()), binding());
	assert.equal(adoptFreshSshHealthBinding(B, fresh()), undefined);
	assert.equal(adoptFreshSshHealthBinding(A, stale()), undefined);
	assert.equal(adoptFreshSshHealthBinding(A, { ...fresh(), phase: "reachable-needs-verification", needsFreshVerification: true }), undefined);
});

test("old bound read response cannot replace newer same-host binding", () => {
	const current = binding(A, 7);
	assert.equal(adoptFreshSshHealthBinding(A, fresh(binding(A, 6)), current), undefined);
	assert.equal(adoptFreshSshHealthBinding(A, fresh(binding(A, 7)), current), undefined);
	assert.deepEqual(adoptFreshSshHealthBinding(A, fresh(binding(A, 8)), current), binding(A, 8));
});

test("self-consistent older annotation cannot relabel independent current binding", () => {
	const current = binding(A, 7);
	assert.equal(matchSshHealthView(current, stale(binding(A, 6))), undefined);
	assert.equal(matchSshHealthView(current, stale(binding(B, 7))), undefined);
	assert.equal(matchSshHealthView(current, stale(binding(A, 7, "windows-pilot:fixture@a.example.invalid:2222"))), undefined);
	assert.deepEqual(matchSshHealthView(current, stale(current)), stale(current));
});

test("bound feature present fail closes if missing/malformed/newer unrelated view", () => {
	const current = binding(A, 7);
	for (const value of [undefined, null, {}, fresh(binding(A, 8)), fresh(binding(B, 7)), stale(current)]) {
		assert.equal(boundSshHealthBlocksNewAction(true, current, value), true);
	}
	assert.equal(boundSshHealthBlocksNewAction(true, undefined, fresh()), true);
	assert.equal(boundSshHealthBlocksNewAction(true, current, fresh(current)), false);
	assert.equal(boundSshHealthBlocksNewAction(false, undefined, undefined), false, "legacy absence is explicit");
});

test("same-pin passive success is reachable but still blocks new authority", () => {
	const view = { ...fresh(), phase: "reachable-needs-verification", needsFreshVerification: true };
	assert.ok(matchSshHealthView(binding(), view));
	assert.equal(boundSshHealthBlocksNewAction(true, binding(), view), true);
	assert.equal(adoptFreshSshHealthBinding(A, view), undefined);
});

test("unknown/extra/raw fields and malformed epoch fail closed", () => {
	for (const value of [
		{ ...fresh(), raw: "synthetic path or credential" },
		{ ...fresh(), binding: { ...binding(), token: "synthetic" } },
		fresh(binding(A, Number.NaN)),
		fresh(binding(A, -1)),
		fresh(binding(A, 1.5)),
		fresh(binding(A, 5, "auto:fixture@a.example.invalid:2222")),
		fresh(binding(A, 5, "pilot:bad\n")),
		{ ...fresh(), phase: "unknown" },
		{ ...fresh(), needsFreshVerification: true },
		{ ...fresh(), failure: "unanswered" },
		{ ...stale(), failure: "arbitrary error prose" },
		{ ...stale(), needsFreshVerification: false },
	]) assert.equal(readSshHealthView(value), undefined);
});

test("all exact main result variants retain typed reasons only", () => {
	for (const [phase, failure] of [
		["local-not-ready", "local-not-ready"], ["reconnecting-silent", "unanswered"],
		["reconnecting-answering", "unanswered"], ["unreachable", "unanswered"],
		["refused", "auth-rejected"], ["refused", "host-key-rejected"],
		["refused", "identity-mismatch"], ["refused", "unverified"],
	]) {
		const view = { binding: binding(), phase, needsFreshVerification: true, failure };
		assert.deepEqual(readSshHealthView(view), view);
		assert.equal(boundSshHealthBlocksNewAction(true, binding(), view), true);
	}
});

test("output is a fresh redacted object without exposing caller references", () => {
	const raw = fresh();
	const view = readSshHealthView(raw);
	assert.deepEqual(view, raw);
	assert.notStrictEqual(view, raw);
	assert.notStrictEqual(view.binding, raw.binding);
});

test("natural local EOF retires only exact current mount for every SSH terminal mode", () => {
	const old = Symbol("old"), fresh = Symbol("fresh"), connection = {};
	for (const mode of ["worker", "manual", "shell", "interactive", "shell-input"]) {
		const current = { key: mode, connection, token: fresh };
		assert.equal(isExactRetainedSshRelay(current, mode, connection, fresh), true);
		assert.equal(isExactRetainedSshRelay(current, mode, connection, old), false);
		assert.equal(isExactRetainedSshRelay(current, mode, {}, fresh), false);
		assert.equal(isExactRetainedSshRelay(current, "foreign", connection, fresh), false);
		assert.equal(isExactRetainedSshRelay(undefined, mode, connection, fresh), false);
	}
});

test("hard retirement destroys exact pane eligibility across subsequent passive recovery", () => {
 const connection = {};
 const binding = { hostId: "h_01234567-1234-1234-1234-123456789abc", targetKey: "pilot:fixture@host.invalid:22", epoch: 5 };
 const current = { connection, key:"shell", token:Symbol() };
 const soft = { binding, phase:"reconnecting-silent", needsFreshVerification:true, failure:"unanswered" };
 const recovery = { binding, phase:"reachable-needs-verification", needsFreshVerification:true };
 assert.equal(retainSshRelayOnHealth(current,"shell",connection,soft),current);
 assert.equal(retainSshRelayOnHealth(current,"other",connection,soft),undefined);
 assert.equal(retainSshRelayOnHealth(current,"shell",{},soft),undefined);
 for (const phase of ["unreachable","refused","disconnected"]) {
  const retired=retainSshRelayOnHealth(current,"shell",connection,{binding,phase,needsFreshVerification:true});
  assert.equal(retired,undefined);
  assert.equal(retainSshRelayOnHealth(retired,"shell",connection,recovery),undefined);
 }
});
