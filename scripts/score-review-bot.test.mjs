import { test } from "node:test";
import assert from "node:assert/strict";
import { score } from "./score-review-bot.mjs";

const truth = ["a", "b", "c"].map((id) => ({
	id,
	inputSha256: id.repeat(64),
	defects: id === "b" ? [] : ["defect"],
	issueChecks: ["intent"],
}));
const run = {
	system: "synthetic",
	cases: truth.map(({ id, inputSha256 }) => ({
		id,
		inputSha256,
		status: id === "c" ? "blocked" : "complete",
		matched: id === "a" ? ["defect"] : [],
		issueChecksCovered: id === "c" ? [] : ["intent"],
		falsePositives: id === "b" ? 1 : 0,
		latencyMs: id === "a" ? 11 : 15,
		tokens: 10,
		quotaUnits: 1,
		duplicateComments: 1,
		interventions: 0,
	})),
};
test("includes blocked misses, clean noise and unknown cost", () => {
	const r = score(truth, run);
	assert.equal(r.precision, 0.5);
	assert.equal(r.recall, 0.5);
	assert.equal(r.cleanNoise, 1);
	assert.equal(r.p95Ms, 15);
	assert.equal(r.issueCoverage, 2 / 3);
	assert.deepEqual(r.missed, [["c", "defect"]]);
	assert.equal(r.duplicateComments, 3);
	assert.equal(r.tokens, 30);
	assert.equal(r.providerCostMicros, null);
	assert.equal(r.blocked, 1);
});
test("rejects mismatched or cherry-picked inputs and unadjudicated matches", () => {
	for (const edit of [
		{ inputSha256: "f".repeat(64) },
		{ matched: ["unknown"] },
		{ matched: ["defect", "defect"] },
		{ id: "b" },
	]) {
		const bad = structuredClone(run);
		Object.assign(bad.cases[0], edit);
		assert.throws(() => score(truth, bad));
	}
	assert.throws(() => score(truth, { ...run, cases: run.cases.slice(1) }));
});
