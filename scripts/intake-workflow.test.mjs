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
	const revised = call("save", { previous: first.hash, spec: { ...spec, scope: "notes and folders" } });
	assert.equal(revised.version, 2);
	assert.equal(revised.approval, null);
	call("approve", { previous: first.hash, by: "owner" }, /stale/);
	call("export", { previous: first.hash }, /stale/);
	call("export", { previous: revised.hash }, /approval/);
	call("approve", { previous: revised.hash, by: "owner" });
	const changed = call("save", { previous: revised.hash, answers: { users: "everyone" } });
	call("export", { previous: changed.hash }, /approval/);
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
	call("export", { previous: revised.hash }, /approval/);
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
