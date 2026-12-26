import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

const script = fileURLToPath(new URL("./intake-report.mjs", import.meta.url));
const calculator = {
	goal: "Make me a small personal calculator", users: "me", behavior: "add integers",
	acceptance: "2 + 3 returns 5", scale: "small", workers: 1, externalEffects: false,
	constraints: "offline",
};

function run(input) {
	return spawnSync(process.execPath, [script], { input: JSON.stringify(input), encoding: "utf8" });
}

function report(input) {
	const result = run(input);
	assert.equal(result.status, 0, result.stderr);
	const output = JSON.parse(result.stdout);
	assert.equal(output.reportOnly, true);
	assert.equal(output.workItems, undefined);
	return output;
}

test("a small, clear goal needs only a deliverable and check", () => {
	assert.deepEqual(report(calculator), {
		reportOnly: true, goal: calculator.goal, mode: "lightweight",
		deliverable: calculator.behavior, acceptance: calculator.acceptance,
		reuse: { status: "research", source: "fork", gaps: {} },
	});
});

test("replaying answers asks only the next missing question", () => {
	const input = { goal: "Build me a super app" };
	for (const field of ["users", "behavior", "acceptance", "scale", "workers", "externalEffects", "constraints"]) {
		const result = report(input);
		assert.equal(result.mode, "clarify");
		assert.equal(result.question.mode, "form");
		assert.deepEqual(result.question.schema.required, [field]);
		input[field] = field === "scale" ? "substantial" : calculator[field];
	}
	assert.equal(report(input).mode, "spec_required");
});

test("each risk independently requires specification and approval", () => {
	for (const risk of [{ workers: 2 }, { externalEffects: true }, { scale: "substantial" }]) {
		const result = report({ ...calculator, ...risk });
		assert.equal(result.mode, "spec_required");
		assert.equal(result.approvalRequired, true);
	}
});

test("recommend existing capabilities first and require evidence before suggesting OSS", () => {
	const oss = {
		solution: "example-lib", fit: "integer addition", license: "MIT", stars: 1, inactiveDays: 30,
		compatibility: "offline", maintenance: "monthly updates", maintainers: "math library authors",
		alternatives: "built-in arithmetic",
	};
	const research = { oss };
	const check = () => report({ ...calculator, research }).reuse;
	assert.equal(check().source, "fork");
	research.fork = { solution: "existing tool", fit: "adds integers" };
	assert.equal(check().status, "recommend");
	assert.equal(check().source, "fork");
	research.fork = { gap: "no calculator" };
	assert.equal(check().source, "upstream");
	research.upstream = { gap: "no calculator" };
	assert.equal(check().status, "recommend");
	assert.deepEqual(check().finding, oss);
	for (const invalid of [{ stars: 0 }, { inactiveDays: 31 }, { license: "unknown" }, { compatibility: "" }]) {
		research.oss = { ...oss, ...invalid };
		assert.equal(check().status, "research");
	}
});

test("exhausted options never silently select greenfield", () => {
	const research = Object.fromEntries(["fork", "upstream", "oss", "platform"].map(key => [key, { gap: "missing" }]));
	assert.equal(report({ ...calculator, research }).reuse.status, "needs_greenfield_reason");
	const reason = "Owner requested a from-scratch exercise";
	assert.deepEqual(report({ ...calculator, greenfieldReason: reason }).reuse, { status: "greenfield", reason });
});

test("invalid inputs and injected execution flags fail without a report", () => {
	for (const bad of [{ workers: 0 }, { externalEffects: "false" }, { goal: " " }, { greenfieldReason: "" }, { approved: true }]) {
		const result = run({ ...calculator, ...bad });
		assert.equal(result.status, 2);
		assert.equal(result.stdout, "");
	}
});
