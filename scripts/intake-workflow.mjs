// Local planning only. Keep this prototype separate from the daemon's database.
import { createHash } from "node:crypto";
import { mkdirSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";
import { isDeepStrictEqual } from "node:util";
import { DatabaseSync } from "node:sqlite";

const present = value => typeof value === "string" && value.trim() !== "";
const record = value => value !== null && typeof value === "object" && !Array.isArray(value);
const digest = value => createHash("sha256").update(JSON.stringify(value)).digest("hex");

function fields(value, allowed) {
	if (!record(value) || Object.keys(value).some(key => !allowed.includes(key))) {
		throw Error("Invalid object or unexpected field");
	}
}

function orderedMilestones(spec) {
	fields(spec, ["scope", "nonGoals", "verification", "milestones"]);
	const { scope, nonGoals, verification, milestones } = spec;
	if (![scope, nonGoals, verification].every(present)) throw Error("Incomplete spec");
	if (!Array.isArray(milestones) || !milestones.length) throw Error("Missing milestones");
	const pending = new Map();
	for (const item of milestones) {
		fields(item, ["id", "deliverable", "dependsOn", "expectedPRs", "budget", "checkpoint", "acceptance"]);
		const { id, deliverable, dependsOn, expectedPRs, budget, checkpoint, acceptance } = item;
		if (![id, deliverable, budget, checkpoint, acceptance].every(present) || pending.has(id) ||
			!Array.isArray(dependsOn) || new Set(dependsOn).size !== dependsOn.length ||
			(expectedPRs !== undefined && (!Number.isSafeInteger(expectedPRs) || expectedPRs < 0))) {
			throw Error("Invalid or duplicate milestone");
		}
		pending.set(id, item);
	}
	const ordered = new Map();
	while (pending.size) {
		const before = pending.size;
		for (const [id, item] of pending) {
			if (item.dependsOn.every(key => ordered.has(key))) {
				ordered.set(id, item);
				pending.delete(id);
			}
		}
		if (before === pending.size) throw Error("Unknown or cyclic dependency");
	}
	return [...ordered.values()];
}

// Match controllers.DelegateTaskRequest. Dependencies are for the consumer,
// since AO's single-task endpoint cannot schedule a graph.
function workItems(plan) {
	const { id, version, hash, projectId, answers, reuse, spec } = plan;
	const { goal, users, behavior, constraints, acceptance, workers, externalEffects } = answers;
	const { scope, nonGoals, verification } = spec ?? {};
	const items = spec ? orderedMilestones(spec) : [{ id: "goal", deliverable: behavior, acceptance, dependsOn: [] }];
	if (spec) {
		const normalize = text => text.trim().replace(/\s+/g, " ").toLowerCase();
		const excluded = new Set(nonGoals.split(/[\r\n\u2028\u2029]/).map(normalize));
		if ([goal, scope, behavior, ...items.map(item => item.deliverable)]
			.some(text => present(text) && excluded.has(normalize(text)))) {
			throw Error("Spec nonGoals conflict with required work");
		}
	}
	return items.map(item => {
		const brief = JSON.stringify({
			id, version, hash, goal, users, behavior, constraints, acceptance, workers, externalEffects,
			scope, nonGoals, verification, reuse, item,
		});
		if (Buffer.byteLength(brief) > 16384) throw Error("Task brief exceeds 16 KiB");
		const request = { projectId, clientRequestId: digest([hash, item.id]), brief };
		return { ...item, request };
	});
}

function revise(input, current, report) {
	if (input.answers !== undefined && !record(input.answers)) throw Error("Invalid answers");
	const answers = { ...current?.answers, ...input.answers };
	// A null answer clears a previous decision, including a greenfield override.
	for (const key of Object.keys(input.answers ?? {})) {
		if (answers[key] === null && Object.hasOwn(current?.answers ?? {}, key)) delete answers[key];
	}
	const projectId = input.projectId === undefined ? current?.projectId : input.projectId;
	if (projectId !== undefined && !present(projectId)) throw Error("Invalid projectId");
	if (current && answers.goal !== current.answers.goal) {
		for (const key of ["behavior", "acceptance"]) {
			if (!Object.hasOwn(input.answers, key)) delete answers[key];
		}
	}
	// Decisions apply only to the project and requirements that were reviewed.
	const requirementsChanged = current && (projectId !== current.projectId ||
		Object.keys(input.answers ?? {}).some(key =>
			key !== "research" && key !== "greenfieldReason" && answers[key] !== current.answers[key]));
	const spec = input.spec === undefined && !requirementsChanged ? current?.spec : input.spec;
	if (spec !== undefined && !record(spec)) throw Error("Invalid spec");
	if (requirementsChanged || (current && !isDeepStrictEqual(spec, current.spec))) {
		for (const key of ["research", "greenfieldReason"]) {
			if (!Object.hasOwn(input.answers ?? {}, key)) delete answers[key];
		}
	}
	const assessment = report(answers);
	// Editing answers cannot turn an existing specification into an unreviewed small task.
	const approvalRequired = Boolean(current?.approvalRequired || assessment.approvalRequired || spec);
	const revision = {
		id: input.id, version: (current?.version ?? 0) + 1, projectId, answers, spec,
		...assessment, approvalRequired,
	};
	if (approvalRequired && revision.mode === "lightweight") revision.mode = "spec_required";
	const plan = { ...revision, hash: digest(revision), approval: null };
	if (spec) workItems(plan);
	return plan;
}

function apply(db, action, input, report) {
	const row = db.prepare("SELECT content FROM plans WHERE id = ? ORDER BY version DESC LIMIT 1").get(input.id);
	const current = row && JSON.parse(row.content);
	if (!current && action !== "save") throw Error("Unknown plan");
	if (current) {
		const { approval, hash, ...revision } = current;
		if (digest(revision) !== hash || (approval && approval.hash !== hash)) throw Error("Invalid stored revision");
	}
	if (action === "status") return current;
	if (input.previous !== current?.hash) throw Error("Missing or stale revision hash");

	if (action === "save") {
		const next = revise(input, current, report);
		db.prepare("INSERT INTO plans VALUES (?, ?, ?)").run(next.id, next.version, JSON.stringify(next));
		return next;
	}
	if (current.mode === "clarify" || !current.projectId || (current.approvalRequired && !current.spec)) {
		throw Error("Plan incomplete");
	}
	if (!["recommend", "greenfield"].includes(current.reuse.status)) throw Error("Resolve reuse first");
	if (action === "approve") {
		if (!current.approvalRequired || !present(input.by)) throw Error("Expected a spec and approver");
		if (current.approval) throw Error("Already approved");
		current.approval = { by: input.by, at: new Date().toISOString(), hash: current.hash };
		db.prepare("UPDATE plans SET content = ? WHERE id = ? AND version = ?")
			.run(JSON.stringify(current), current.id, current.version);
		return current;
	}
	if (current.approvalRequired && current.approval?.hash !== current.hash) throw Error("Requires approval");
	return { ...current, workItems: workItems(current) };
}

export function workflow(action, input, report) {
	const commands = { save: ["previous", "answers", "spec", "projectId"], status: [], approve: ["previous", "by"], export: ["previous"] };
	if (!Object.hasOwn(commands, action)) throw Error("Expected save, status, approve or export");
	fields(input, ["id", ...commands[action]]);
	if (!present(input.id)) throw Error("Provide an id");
	const dir = join(process.env.AO_DATA_DIR || join(homedir(), ".ao"), "intake");
	mkdirSync(dir, { recursive: true, mode: 0o700 });
	const db = new DatabaseSync(join(dir, "plans.sqlite"));
	try {
		db.exec("BEGIN IMMEDIATE");
		db.exec("CREATE TABLE IF NOT EXISTS plans (id TEXT, version INTEGER, content TEXT, PRIMARY KEY(id, version))");
		const result = apply(db, action, input, report);
		db.exec("COMMIT");
		return result;
	} finally {
		// Closing rolls back any failed command.
		db.close();
	}
}
