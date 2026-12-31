// Offline, post-adjudication scoring only. No provider, repository or model calls.
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";

function check(valid, field) {
	if (!valid) throw new Error(`Invalid or mismatched ${field}`);
}

function labels(values) {
	check(
		Array.isArray(values) &&
			values.every((v) => typeof v === "string" && v.length > 0) &&
			new Set(values).size === values.length,
		"labels",
	);
	return new Set(values);
}

export function score(truth, run) {
	check(Array.isArray(truth) && truth.length > 0, "ground truth");
	check(run?.system && Array.isArray(run.cases) && run.cases.length === truth.length, "complete run");
	const rows = new Map(run.cases.map((row) => [row.id, row]));
	check(rows.size === truth.length, "unique cases");
	const metrics = {
		system: run.system,
		cases: truth.length,
		completed: 0,
		blocked: 0,
		tp: 0,
		fp: 0,
		fn: 0,
		cleanCases: 0,
		noisyCleanCases: 0,
		issueChecks: 0,
		issueChecksCovered: 0,
		duplicateComments: 0,
		interventions: 0,
		tokens: 0,
		providerCostMicros: 0,
		quotaUnits: 0,
		missed: [],
	};
	const times = [];
	for (const test of truth) {
		const row = rows.get(test.id);
		check(
			test.id && row && /^[0-9a-f]{64}$/.test(test.inputSha256) && row.inputSha256 === test.inputSha256,
			"identical input",
		);
		rows.delete(test.id);
		const defects = labels(test.defects);
		const required = labels(test.issueChecks);
		const hits = labels(row.matched);
		const covered = labels(row.issueChecksCovered);
		check([...hits].every((id) => defects.has(id)) && [...covered].every((id) => required.has(id)), "adjudication");
		for (const key of ["falsePositives", "latencyMs", "interventions", "duplicateComments"]) {
			check(Number.isSafeInteger(row[key]) && row[key] >= 0, key);
		}
		check(
			row.status === "complete" ||
				(row.status === "blocked" && hits.size === 0 && !row.falsePositives && covered.size === 0),
			"status",
		);
		if (row.status === "complete") {
			metrics.completed++;
			times.push(row.latencyMs);
			if (!defects.size) {
				metrics.cleanCases++;
				if (row.falsePositives) metrics.noisyCleanCases++;
			}
		} else metrics.blocked++;
		metrics.tp += hits.size;
		metrics.fp += row.falsePositives;
		metrics.fn += defects.size - hits.size;
		for (const id of defects) if (!hits.has(id)) metrics.missed.push([test.id, id]);
		metrics.issueChecks += required.size;
		metrics.issueChecksCovered += covered.size;
		for (const key of ["duplicateComments", "interventions"]) metrics[key] += row[key];
		for (const key of ["tokens", "providerCostMicros", "quotaUnits"]) {
			if (row[key] == null) metrics[key] = null;
			else {
				check(Number.isFinite(row[key]) && row[key] >= 0, key);
				if (metrics[key] !== null) metrics[key] += row[key];
			}
		}
	}
	times.sort((a, b) => a - b);
	const fraction = (n, d) => (d ? n / d : null);
	const percentile = (q) => times[Math.ceil(times.length * q) - 1] ?? null;
	return {
		...metrics,
		precision: fraction(metrics.tp, metrics.tp + metrics.fp),
		recall: fraction(metrics.tp, metrics.tp + metrics.fn),
		cleanNoise: fraction(metrics.noisyCleanCases, metrics.cleanCases),
		issueCoverage: fraction(metrics.issueChecksCovered, metrics.issueChecks),
		p50Ms: percentile(0.5),
		p95Ms: percentile(0.95),
	};
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
	const [truth, ...runs] = process.argv.slice(2).map((file) => JSON.parse(readFileSync(file, "utf8")));
	check(runs.length > 0, "usage: node scripts/score-review-bot.mjs truth.json run.json [more-runs.json]");
	console.log(
		JSON.stringify(
			runs.map((run) => score(truth, run)),
			null,
			2,
		),
	);
}
