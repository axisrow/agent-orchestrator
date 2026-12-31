import { test } from "node:test";
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { fileURLToPath } from "node:url";
import { spawnSync } from "node:child_process";
import { validateReceipt } from "./dependency-receipt.mjs";

const base = "a".repeat(40);
const head = "b".repeat(40);
const now = Date.parse("2026-01-02T00:00:00Z");
const hash = (data) => createHash("sha256").update(data).digest("hex");
const purl = (name) => `pkg:npm/${name}@1.0.0`;

function graph() {
	return {
		bomFormat: "CycloneDX",
		metadata: { component: { "bom-ref": "root" } },
		components: ["a", "b", "c", "d", "x"].map((name) => ({
			"bom-ref": name, name, version: "1.0.0", purl: purl(name),
		})),
		dependencies: Object.entries({
			root: ["x", "a"], a: ["b"], x: ["b"], b: ["c"], c: ["b", "d"], d: [],
		}).map(([ref, dependsOn]) => ({ ref, dependsOn })),
	};
}

function match(name, severity = "High") {
	return {
		artifact: { name, version: "1.0.0", purl: purl(name) },
		vulnerability: { id: "TEST-1", severity, dataSource: "fixture", fix: { versions: ["1.1.0"] } },
	};
}

function report(matches) {
	return {
		descriptor: {
			name: "grype", version: "fixture", timestamp: "2026-01-01T22:00:00.123456Z",
			db: { valid: true, built: "2026-01-01T20:00:00Z" },
		},
		matches,
	};
}

function fixture(before = [], after = [], bom = graph(), scan = report(after)) {
	const baseBom = JSON.stringify(graph());
	const headBom = JSON.stringify(bom);
	const baseReport = JSON.stringify(report(before));
	const headReport = JSON.stringify(scan);
	const evidence = (sha, sbom, output) => ({
		sha, scope: "npm-lockfile", complete: true, sbomSha256: hash(sbom), reportSha256: hash(output),
		coveredPurls: JSON.parse(sbom).components.map((c) => c.purl),
	});
	return {
		base, head, now, baseBom, headBom, baseReport, headReport,
		receipt: { base: evidence(base, baseBom, baseReport), head: evidence(head, headBom, headReport) },
	};
}

test("shared cyclic graph reports one deterministic direct-to-nested path", () => {
	const input = fixture([], [match("d"), match("d")]);
	const expected = {
		base, head, status: "FAIL",
		findings: [{
			change: "introduced", id: "TEST-1", severity: "High", dataSource: "fixture",
			fixedVersions: ["1.1.0"], path: ["a", "b", "c", "d"].map(purl),
		}],
	};
	assert.deepEqual(validateReceipt(input), expected);
	const shuffled = graph();
	shuffled.dependencies.reverse();
	shuffled.dependencies.at(-1).dependsOn.reverse();
	assert.deepEqual(validateReceipt(fixture([], [match("d")], shuffled)), expected);
});

test("complete clean, fixed and pre-existing findings pass, worsened findings fail", () => {
	assert.equal(validateReceipt(fixture()).status, "PASS");
	const result = validateReceipt(fixture([match("c"), match("d")], [match("d")]));
	assert.equal(result.status, "PASS");
	assert.deepEqual(result.findings.map((f) => f.change), ["fixed", "pre-existing"]);
	const worse = validateReceipt(fixture([match("d", "Low")], [match("d")]));
	assert.equal(worse.status, "FAIL");
	assert.equal(worse.findings[0].change, "worsened");
});

test("a new resolved version must have its own scan coverage", () => {
	const bom = graph();
	const d = bom.components[3];
	d.version = "1.1.0";
	d.purl = "pkg:npm/d@1.1.0";
	const input = fixture([match("d")], [], bom);
	const result = validateReceipt(input);
	assert.equal(result.status, "PASS");
	assert.equal(result.findings[0].change, "fixed");
	input.receipt.head.coveredPurls = input.receipt.base.coveredPurls;
	assert.equal(validateReceipt(input).status, "UNKNOWN");
});

test("a clean report cannot hide a missing transitive path", () => {
	const input = fixture();
	input.receipt.head.coveredPurls.splice(3, 1);
	const result = validateReceipt(input);
	assert.equal(result.status, "UNKNOWN");
	assert.equal(result.reason, "unscanned path " + ["a", "b", "c", "d"].map(purl).join(" -> "));
});

for (const [label, mutate] of Object.entries({
	"stale base": (i) => i.base = head,
	"stale head": (i) => i.head = base,
	"short SHA": (i) => i.receipt.head.sha = i.head = "abc",
	"missing SBOM": (i) => delete i.headBom,
	"changed graph": (i) => i.baseBom += " ",
	"changed scan": (i) => i.headReport += " ",
	"opaque bundle": (i) => i.receipt.head.scope = "action",
	"partial scan": (i) => i.receipt.base.complete = false,
	"expired evidence": (i) => i.now += 86_400_000,
})) {
	test(label + " returns UNKNOWN", () => {
		const input = fixture();
		mutate(input);
		assert.equal(validateReceipt(input).status, "UNKNOWN");
	});
}

for (const [label, mutate] of Object.entries({
	"dangling edge": (b) => b.components.splice(3, 1),
	"missing leaf list": (b) => b.dependencies.pop(),
	"orphaned D": (b) => b.dependencies[4].dependsOn.pop(),
	"duplicate ref": (b) => b.dependencies.push(b.dependencies[0]),
	"unresolved version": (b) => delete b.components[3].version,
	"unmapped finding": (_, s) => s.matches.push(match("z")),
	"ignored match": (_, s) => s.ignoredMatches = [match("d")],
	"missing matches": (_, s) => delete s.matches,
	"invalid database": (_, s) => s.descriptor.db.valid = false,
	"stale database": (_, s) => s.descriptor.db.built = "2025-12-30T00:00:00Z",
	"future scan": (_, s) => s.descriptor.timestamp = "2027-01-01T00:00:00Z",
	"missing freshness": (_, s) => delete s.descriptor.timestamp,
	"different snapshots": (_, s) => s.descriptor.db.built = "2026-01-01T21:00:00Z",
})) {
	test(label + " returns UNKNOWN even with matching digests", () => {
		const bom = graph();
		const scan = report([]);
		mutate(bom, scan);
		assert.equal(validateReceipt(fixture([], [], bom, scan)).status, "UNKNOWN");
	});
}

test("CLI missing evidence returns machine-readable UNKNOWN and exits 2", () => {
	const run = spawnSync(process.execPath, [fileURLToPath(new URL("./dependency-receipt.mjs", import.meta.url))], { encoding: "utf8" });
	assert.equal(run.status, 2);
	assert.equal(JSON.parse(run.stdout).status, "UNKNOWN");
});
