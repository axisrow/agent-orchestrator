// Offline design probe for #602. All sources, including the remote, are synthetic.
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { test } from "node:test";
import { isDeepStrictEqual } from "node:util";

const digest = value => createHash("sha256").update(value).digest("hex");
const lastPrompt = 800;
const now = 1000; // logical seconds
const target = {
	project: "p", task: "t", session: "s", run: "r", generation: 3, workspace: "w",
};
const repo = "example/project";
const branch = "worker";
const head = "a".repeat(40);
const pr = "https://github.com/example/project/pull/1";
// Independent assignment contract: Git plus two artifacts. Never infer the
// expected set from the outputs that happened to arrive.
const expected = [1, 3].map(outputIndex => ({
	outputIndex, referenceSHA256: digest("ref-" + outputIndex),
	contentSHA256: digest("bytes-" + outputIndex),
}));

function snapshot(at) {
	return {
		at, owner: { ...target }, sessionRetained: true, runtimeReleased: true,
		activeOperations: 0, priorAttempt: "none", inventoryComplete: true,
		unstaged: 0, staged: 0, untracked: 0, unclassifiedIgnored: 0, uniqueCommits: 0,
		workspace: { originRepository: repo, branch, headSha: head, dirty: false, verifiedPrUrl: pr },
		remote: {
			source: "live", complete: true, openOrDraft: 0, url: pr, state: "merged",
			sourceBranch: branch, headSha: head, mergedAt: 900,
		},
		result: {
			state: "reported_done", reportId: "report", deliveryState: "acknowledged",
			artifactOutputs: expected.map(({ outputIndex, referenceSHA256 }) => ({ outputIndex, referenceSHA256 })),
		},
		receipts: expected.map(({ outputIndex }) => ({
			target: { ...target }, reportId: "report", outputIndex, store: "approved",
			accepted: true, bytes: "bytes-" + outputIndex,
		})),
	};
}

function inspect(s) {
	if (!Number.isSafeInteger(s?.at) || s.at > now || now - s.at > 30) return "unknown:freshness";
	if (!isDeepStrictEqual(s.owner, target) || s.sessionRetained !== true) return "unknown:ownership";
	if (s.priorAttempt !== "none") return "unknown:reconcile";
	if (s.runtimeReleased !== true || s.activeOperations !== 0) return "blocked:operations";
	if (s.inventoryComplete !== true || s.unclassifiedIgnored !== 0) return "unknown:inventory";
	const w = s.workspace;
	if (!w || typeof w.headSha !== "string" || w.originRepository !== repo || w.branch !== branch || !/^[a-f0-9]{40}$/.test(w.headSha)) {
		return "unknown:workspace";
	}
	const counts = [s.unstaged, s.staged, s.untracked, s.uniqueCommits];
	if (!counts.every(n => Number.isSafeInteger(n) && n >= 0)) return "unknown:inventory";
	if (w.dirty === true || s.unstaged || s.staged || s.untracked) return "blocked:dirty";
	if (w.dirty !== false) return "unknown:inventory";
	if (s.uniqueCommits) return "blocked:unpublished";

	const p = s.remote;
	if (p?.source !== "live" || p.complete !== true || p.openOrDraft !== 0 ||
		p.url !== pr || w.verifiedPrUrl !== pr || p.state !== "merged" ||
		p.sourceBranch !== w.branch || p.headSha !== w.headSha ||
		!Number.isSafeInteger(p.mergedAt) || p.mergedAt < lastPrompt || p.mergedAt > s.at) {
		return "unknown:git";
	}

	const r = s.result;
	if (r?.state !== "reported_done" || r.reportId !== "report" ||
		r.deliveryState !== "acknowledged") return "blocked:report";
	if (![r.artifactOutputs, s.receipts].every(a => Array.isArray(a) && a.length === expected.length)) {
		return "unknown:manifest";
	}
	for (const { outputIndex, referenceSHA256, contentSHA256 } of expected) {
		const output = r.artifactOutputs.find(o => o?.outputIndex === outputIndex);
		const receipt = s.receipts.find(o => o?.outputIndex === outputIndex);
		if (output?.referenceSHA256 !== referenceSHA256 || receipt?.reportId !== r.reportId ||
			!isDeepStrictEqual(receipt.target, target) || receipt.store !== "approved" ||
			receipt.accepted !== true || typeof receipt.bytes !== "string" ||
			digest(receipt.bytes) !== contentSHA256) return "unknown:artifact";
	}
}

function dryRun(first, second) {
	const reason = inspect(first) ?? inspect(second);
	if (reason) return reason;
	const { at, ...before } = first;
	const { at: rechecked, ...after } = second;
	return rechecked > at && isDeepStrictEqual(before, after) ? "proposed" : "unknown:changed";
}

const cases = [
	["unstaged", "blocked:dirty", s => s.unstaged++],
	["staged", "blocked:dirty", s => s.staged++],
	["untracked", "blocked:dirty", s => s.untracked++],
	["ignored", "unknown:inventory", s => s.unclassifiedIgnored++],
	["unpublished", "blocked:unpublished", s => s.uniqueCommits++],
	["report only", "unknown:git", s => delete s.remote],
	["tracking ref", "unknown:git", s => s.remote.source = "tracking"],
	["pending", "blocked:report", s => s.result.deliveryState = "pending"],
	["missing receipt", "unknown:manifest", s => s.receipts.pop()],
	["confirmed", "proposed", () => {}],
];

for (const [name, verdict, change] of cases) {
	test(name, () => {
		const pair = [snapshot(990), snapshot(999)];
		pair.forEach(change);
		const saved = structuredClone(pair);
		assert.equal(dryRun(...pair), verdict);
		assert.deepEqual(pair, saved);
	});
}

for (const [name, verdict, change] of [
	["offline", "unknown:git", s => s.remote.complete = false],
	["open sibling PR", "unknown:git", s => s.remote.openOrDraft++],
	["foreign origin", "unknown:workspace", s => s.workspace.originRepository = "other/project"],
	["wrong reference", "unknown:artifact", s => s.result.artifactOutputs[0].referenceSHA256 = digest("other")],
	["missing required output", "unknown:manifest", s => s.result.artifactOutputs.pop()],
	["old merge", "unknown:git", s => s.remote.mergedAt = 799],
	["different head", "unknown:git", s => s.remote.headSha = "b".repeat(40)],
	["new merged head", "unknown:changed", s => s.remote.headSha = s.workspace.headSha = "b".repeat(40)],
	["late edit", "blocked:dirty", s => s.workspace.dirty = true],
	["missing count", "unknown:inventory", s => delete s.untracked],
	["ownership changed", "unknown:ownership", s => s.owner.generation++],
	["session missing", "unknown:ownership", s => s.sessionRetained = false],
	["writer", "blocked:operations", s => s.activeOperations++],
	["runtime", "blocked:operations", s => s.runtimeReleased = false],
	["partial cleanup", "unknown:reconcile", s => s.priorAttempt = "partial"],
	["lost response", "unknown:reconcile", s => s.priorAttempt = "pending"],
	["duplicate receipt", "unknown:artifact", s => s.receipts[1] = s.receipts[0]],
	["wrong run", "unknown:artifact", s => s.receipts[1].target.run = "other"],
	["wrong report", "unknown:artifact", s => s.receipts[1].reportId = "other"],
	["unapproved store", "unknown:artifact", s => s.receipts[1].store = "local"],
	["unaccepted", "unknown:artifact", s => s.receipts[1].accepted = false],
	["same reference, changed bytes", "unknown:artifact", s => s.receipts[1].bytes += "!"],
	["future", "unknown:freshness", s => s.at = now + 1],
	["replayed read", "unknown:changed", s => s.at = 990],
]) {
	test("recheck: " + name, () => {
		const fresh = snapshot(999);
		change(fresh);
		assert.equal(dryRun(snapshot(990), fresh), verdict);
	});
}

test("restart discards stale evidence and replay yields one proposal per identity", () => {
	assert.equal(dryRun(snapshot(969), snapshot(999)), "unknown:freshness");
	assert.equal(dryRun(snapshot(990), null), "unknown:freshness");
	const key = JSON.stringify(target);
	let latest = new Map();
	function refresh(pair) {
		latest.set(key, dryRun(...pair));
	}
	refresh([snapshot(990), snapshot(999)]);
	latest = structuredClone(latest);
	refresh([snapshot(998), snapshot(1000)]);
	assert.deepEqual([...latest], [[key, "proposed"]]);
	refresh([snapshot(998), null]);
	assert.deepEqual([...latest], [[key, "unknown:freshness"]]);
});
