// Offline design probe for #548. No provider, daemon, or execution interface.
import { readFileSync } from "node:fs";

const policy = JSON.parse(readFileSync(new URL("./intake-policy.json", import.meta.url)));
const present = value => typeof value === "string" && value.trim() !== "";
const record = value => value !== null && typeof value === "object" && !Array.isArray(value);

function reuseReport(input) {
	if (input.greenfieldReason !== undefined) {
		if (!present(input.greenfieldReason)) throw Error("Provide a greenfield reason");
		return { status: "greenfield", reason: input.greenfieldReason };
	}

	const gaps = {};
	for (const source of policy.reuseOrder) {
		const finding = input.research?.[source];
		if (!record(finding)) return { status: "research", source, gaps };
		if (present(finding.gap) && finding.solution === undefined) {
			gaps[source] = finding.gap;
			continue;
		}
		if (!present(finding.solution) || finding.gap !== undefined || !present(finding.fit)) {
			throw Error("Expected either a gap or a solution with fit for " + source);
		}
		const { minimumStars, licenses, maximumInactiveDays, evidence } = policy.oss;
		if (source === "oss" && (
			!Number.isSafeInteger(finding.stars) || finding.stars < minimumStars ||
			!licenses.includes(finding.license) ||
			!Number.isSafeInteger(finding.inactiveDays) || finding.inactiveDays < 0 ||
			finding.inactiveDays > maximumInactiveDays ||
			!evidence.every(key => present(finding[key]))
		)) {
			return { status: "research", source, gaps };
		}
		return { status: "recommend", source, finding, gaps };
	}
	return { status: "needs_greenfield_reason", gaps };
}

function report(input) {
	if (!record(input) || !present(input.goal)) throw Error("Provide a goal");
	const known = ["goal", ...Object.keys(policy.questions), "greenfieldReason", "research"];
	if (Object.keys(input).some(key => !known.includes(key))) throw Error("Unknown intake field");
	if (input.research !== undefined && !record(input.research)) throw Error("Invalid research");
	const valid = {
		scale: value => ["small", "substantial"].includes(value),
		workers: value => Number.isSafeInteger(value) && value >= 1,
		externalEffects: value => typeof value === "boolean",
	};
	for (const field of Object.keys(policy.questions)) {
		if (input[field] != null && !(valid[field] ?? present)(input[field])) throw Error("Invalid " + field);
	}
	const base = { reportOnly: true, goal: input.goal, reuse: reuseReport(input) };
	for (const [field, message] of Object.entries(policy.questions)) {
		if (input[field] === undefined || input[field] === null) {
			// Flat form shape from ports.ChatInputRequest. Ask one question per pass.
			const type = { workers: "integer", externalEffects: "boolean" }[field] ?? "string";
			return {
				...base, mode: "clarify",
				question: {
					mode: "form", message,
					schema: { type: "object", properties: { [field]: { type } }, required: [field] },
				},
			};
		}
	}
	const lightweight = Object.entries(policy.lightweight).every(([key, value]) => input[key] === value);
	return {
		...base, mode: lightweight ? "lightweight" : "spec_required",
		deliverable: input.behavior, acceptance: input.acceptance,
		...(lightweight ? {} : { approvalRequired: true }),
	};
}

try {
	const input = JSON.parse(readFileSync(0, "utf8"));
	const action = process.argv[2];
	if (process.argv.length > 3) throw Error("Expected a single command");
	if (action === undefined) {
		console.log(JSON.stringify(report(input)));
	} else {
		const { workflow } = await import("./intake-workflow.mjs");
		console.log(JSON.stringify(workflow(action, input, report)));
	}
} catch (error) {
	console.error(error instanceof SyntaxError ? "Invalid JSON" : error.message);
	process.exitCode = 2;
}
