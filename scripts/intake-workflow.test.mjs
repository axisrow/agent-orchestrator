import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

const script = fileURLToPath(new URL("./intake-report.mjs", import.meta.url));
const answers = {
	goal: "Build me a super app", users: "local editors", behavior: "preview notes",
	scale: "substantial", workers: 2, externalEffects: false, constraints: "offline",
	acceptance: "Open a saved note without a connection",
	research: { fork: { solution: "existing preview", fit: "renders local text" } },
};
const milestone = {
	id: "render", deliverable: "note preview", dependsOn: [], expectedPRs: 1,
	budget: "30 minutes", checkpoint: "demo", acceptance: "preview matches text",
};
const spec = {
	scope: "notes", nonGoals: "sync", verification: "offline fixture",
	milestones: [{ ...milestone, id: "open", dependsOn: ["render"], deliverable: "open notes" }, milestone],
};
const draft = { projectId: "example", answers, spec };

// Every command runs in a new process. All database files live in a disposable directory.
function client(t) {
	const dir = mkdtempSync(join(tmpdir(), "ao-intake-"));
	t.after(() => rmSync(dir, { recursive: true, force: true }));
	return (action, data = {}, error) => {
		const result = spawnSync(process.execPath, [script, action], {
			input: JSON.stringify({ id: "demo", ...data }), encoding: "utf8",
			env: { HOME: dir, AO_DATA_DIR: join(dir, "data") },
		});
		if (error) {
			assert.equal(result.status, 2);
			assert.equal(result.stdout, "");
			assert.match(result.stderr, error);
			return;
		}
		assert.equal(result.status, 0, result.stderr);
		return JSON.parse(result.stdout);
	};
}

test("clarifications survive restart and never authorize work", t => {
	const call = client(t);
	const first = call("save", { answers: { goal: answers.goal } });
	assert.deepEqual(first.question.schema.required, ["users"]);
	const next = call("save", { previous: first.hash, answers: { users: answers.users } });
	assert.equal(next.answers.goal, answers.goal);
	assert.deepEqual(next.question.schema.required, ["behavior"]);
	assert.deepEqual(call("status"), next);
	call("approve", { previous: next.hash, by: "owner" }, /incomplete/);
	call("export", { previous: next.hash }, /incomplete/);
	call("save", { previous: first.hash, answers }, /stale/);
});

test("only the exact approved version exports stable AO requests in dependency order", t => {
	const call = client(t);
	const first = call("save", draft);
	assert.equal(first.version, 1);
	assert.equal(first.workItems, undefined);
	call("export", { previous: first.hash }, /approval/);
	call("approve", { previous: first.hash, by: "owner", spec }, /unexpected/);
	const approved = call("approve", { previous: first.hash, by: "owner" });
	assert.equal(approved.approval.by, "owner");
	assert.deepEqual(call("status"), approved);
	const result = call("export", { previous: first.hash });
	assert.deepEqual(call("export", { previous: first.hash }), result);
	assert.deepEqual(result.workItems.map(item => item.id), ["render", "open"]);
	assert.deepEqual(result.workItems[1].dependsOn, ["render"]);
	const [a, b] = result.workItems.map(item => item.request);
	assert.deepEqual(Object.keys(a).sort(), ["brief", "clientRequestId", "projectId"]);
	assert.notEqual(a.clientRequestId, b.clientRequestId);
	assert.ok(a.clientRequestId.length <= 128);
	assert.equal(a.projectId, draft.projectId);
	const brief = JSON.parse(a.brief);
	assert.deepEqual(brief.item, milestone);
	assert.equal(brief.hash, first.hash);
	assert.equal(brief.reuse.finding.solution, "existing preview");
	assert.equal(brief.scope, spec.scope);
	const revised = call("save", {
		previous: first.hash, answers: { research: answers.research }, spec: { ...spec, scope: "notes and folders" },
	});
	assert.equal(revised.version, 2);
	assert.equal(revised.approval, null);
	call("approve", { previous: first.hash, by: "owner" }, /stale/);
	call("export", { previous: first.hash }, /stale/);
	call("export", { previous: revised.hash }, /approval/);
	call("approve", { previous: revised.hash, by: "owner" });
	const changed = call("save", { previous: revised.hash, answers: { users: "everyone" } });
	call("export", { previous: changed.hash }, /incomplete/);
});

test("lightweight export requires reuse evidence or an explicit greenfield decision", t => {
	const call = client(t);
	const first = call("save", { projectId: "calc", answers: {
		...answers, goal: "calculator", behavior: "add integers", acceptance: "2 + 3 = 5",
		scale: "small", workers: 1, research: {},
	} });
	call("export", { previous: first.hash }, /reuse/);
	const next = call("save", { previous: first.hash, answers: { greenfieldReason: "exercise" } });
	const result = call("export", { previous: next.hash });
	assert.equal(result.workItems.length, 1);
	assert.equal(JSON.parse(result.workItems[0].request.brief).reuse.reason, "exercise");
});

test("invalid dependencies, missing criteria and oversized UTF-8 briefs fail before approval", t => {
	const call = client(t);
	for (const milestones of [
		[milestone, milestone], [{ ...milestone, dependsOn: ["unknown"] }],
		[{ ...milestone, dependsOn: ["open"] }, spec.milestones[0]],
		[{ ...milestone, acceptance: "" }], [{ ...milestone, expectedPRs: -1 }],
		[{ ...milestone, deliverable: "字".repeat(6000) }], [],
	]) {
		call("save", { ...draft, spec: { ...spec, milestones } }, /milestone|dependency|brief/);
	}
	assert.equal(call("save", draft).version, 1);
});

test("changing the project or risk cannot bypass an approved spec", t => {
	const call = client(t);
	const first = call("save", draft);
	call("approve", { previous: first.hash, by: "owner" });
	const revised = call("save", {
		previous: first.hash, projectId: "other", answers: { workers: 1, scale: "small" },
	});
	assert.equal(revised.mode, "spec_required");
	assert.equal(revised.spec, undefined);
	call("export", { previous: revised.hash }, /incomplete/);
	call("save", { previous: revised.hash, spec: null }, /Invalid/);
	call("export", { previous: revised.hash, approved: true }, /unexpected/);
	assert.deepEqual(call("status"), revised);
});

test("an explicit change from greenfield back to OSS carries only a qualified selection", t => {
	const call = client(t);
	const first = call("save", { ...draft, answers: { ...answers, greenfieldReason: "learning" } });
	const research = {
		fork: { gap: "no renderer" }, upstream: { gap: "no renderer" },
		oss: {
			solution: "fixture-renderer", fit: "text preview", license: "MIT", stars: 0,
			inactiveDays: 3, maintenance: "weekly", compatibility: "offline",
			maintainers: "renderer authors", alternatives: "platform renderer",
		},
	};
	const second = call("save", { previous: first.hash, answers: { greenfieldReason: null, research } });
	call("approve", { previous: second.hash, by: "owner" }, /reuse/);
	research.oss.stars = 4;
	const third = call("save", { previous: second.hash, answers: { research } });
	call("approve", { previous: third.hash, by: "owner" });
	for (const { request } of call("export", { previous: third.hash }).workItems) {
		const { reuse } = JSON.parse(request.brief);
		assert.equal(reuse.source, "oss");
		assert.deepEqual(reuse.finding, research.oss);
		assert.equal(reuse.gaps.fork, research.fork.gap);
	}
});

const calculator = {
	projectId: "A", answers: {
		...answers, goal: "calculator", behavior: "add", acceptance: "2+2=4",
		scale: "small", workers: 1, research: { fork: { solution: "A/add", fit: "addition" } },
	},
};
const calculatorSpec = {
	...spec, scope: "arithmetic", nonGoals: "notes",
	milestones: [{ ...milestone, deliverable: "calculator", acceptance: "2+2=4" }],
};

test("lightweight export cannot reuse a different project's or goal's recommendation", t => {
	const call = client(t);
	for (const [id, edit] of Object.entries({
		both: { projectId: "B", answers: { goal: "notes", behavior: "open", acceptance: "read hello" } },
		project: { projectId: "B" }, goal: { answers: { goal: "notes", behavior: calculator.answers.behavior, acceptance: calculator.answers.acceptance } },
	})) {
		const first = call("save", { id, ...calculator });
		const next = call("save", { id, previous: first.hash, ...edit });
		call("export", { id, previous: next.hash }, /reuse/);
		assert.equal(call("status", { id }).answers.research, undefined);
	}
});

test("a new goal cannot reapprove an inherited spec even with fresh research", t => {
	const call = client(t);
	const first = call("save", { ...calculator, spec: calculatorSpec });
	call("approve", { previous: first.hash, by: "owner" });
	const goalOnly = call("save", { previous: first.hash, answers: { goal: "notes" } });
	call("approve", { previous: goalOnly.hash, by: "owner" }, /incomplete/);
	assert.equal(goalOnly.answers.research, undefined);
	const next = call("save", { previous: goalOnly.hash, answers: {
		goal: "notes", behavior: answers.behavior, acceptance: answers.acceptance, research: answers.research,
	} });
	call("approve", { previous: next.hash, by: "owner" }, /incomplete/);
	call("export", { previous: next.hash }, /incomplete/);
	assert.equal(call("status").spec, undefined);
	const fixed = call("save", { previous: next.hash, spec, answers: { research: answers.research } });
	call("approve", { previous: fixed.hash, by: "owner" });
	const brief = JSON.parse(call("export", { previous: fixed.hash }).workItems[0].request.brief);
	assert.equal(brief.goal, "notes");
	assert.equal(brief.nonGoals, "sync");
	assert.equal(brief.item.deliverable, "note preview");
});

test("explicit specs cannot exclude their own goal or deliverable", t => {
	const call = client(t);
	for (const nonGoals of [" CALCULATOR ", "arithmetic", "preview"]) {
		call("save", { ...calculator, spec: {
			...calculatorSpec, nonGoals, milestones: [{ ...milestone, deliverable: "preview" }],
		} }, /nonGoals/);
	}
});

test("new scope clears a previous greenfield decision", t => {
	const call = client(t);
	const first = call("save", { ...draft, answers: { ...answers, greenfieldReason: "exercise" } });
	const next = call("save", { previous: first.hash, spec: { ...spec, scope: "folders" } });
	call("approve", { previous: next.hash, by: "owner" }, /reuse/);
	assert.equal(next.answers.greenfieldReason, undefined);
	assert.equal(next.answers.research, undefined);
});

test("nonGoals checks normalized lines without matching substrings", t => {
	const call = client(t);
	const save = (nonGoals, error) => call("save", { ...calculator, spec: {
		...calculatorSpec, nonGoals, milestones: [{ ...milestone, deliverable: "integer addition" }],
	} }, error);
	const control = "sync\ninteger addition history";
	for (const value of ["sync\ninteger addition", "integer  addition", "sync\r\n INTEGER\tAddition \n"]) {
		save(value, /nonGoals/);
	}
	const { hash: previous } = save(control);
	call("approve", { previous, by: "owner" });
	assert.equal(call("export", { previous }).workItems[0].deliverable, "integer addition");
});

test("changing a lightweight goal requires both behavior and acceptance again", t => {
	const call = client(t);
	const first = call("save", { ...calculator, answers: { ...calculator.answers, behavior: "add integers" } });
	const research = { fork: { solution: "B/docs", fit: "renders text" } };
	const next = call("save", { previous: first.hash, answers: { goal: "notes", research } });
	call("export", { previous: next.hash }, /incomplete/);
	assert.deepEqual(next.question.schema.required, ["behavior"]);
	const partial = call("save", { previous: next.hash, answers: { behavior: "open notes" } });
	assert.deepEqual(partial.question.schema.required, ["acceptance"]);
	call("export", { previous: partial.hash }, /incomplete/);
	const ready = call("save", { previous: partial.hash, answers: { acceptance: "read hello", research } });
	const [item] = call("export", { previous: ready.hash }).workItems;
	assert.equal(item.deliverable, "open notes");
	assert.equal(item.acceptance, "read hello");
});
