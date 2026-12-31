import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, test } from "node:test";
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { fileURLToPath } from "node:url";
import { spawnSync } from "node:child_process";
import { validateReceipt as validate } from "./dependency-receipt.mjs";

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
		receipt: { lockfile: "scripts/package-lock.json", base: evidence(base, baseBom, baseReport), head: evidence(head, headBom, headReport) },
	};
}

const dir = mkdtempSync(join(tmpdir(), "dependency-receipt-"));
after(() => rmSync(dir, { recursive: true, force: true }));

// Model a verifier with one signed artifact and a fixed certificate. No
// network, local gh installation or account is needed for these fixtures.
function validateReceipt(input, overrides = {}, changeResult = (result) => result) {
	const { receipt, ...artifacts } = input;
	const receiptPath = join(dir, "receipt.json");
	const bytes = JSON.stringify(receipt);
	writeFileSync(receiptPath, bytes);
	const policy = {
		repository: "example/project", workflow: ".github/workflows/dependencies.yml",
		lockfile: "scripts/package-lock.json", trustedRoot: join(dir, "root.jsonl"),
		bundle: join(dir, "bundle.jsonl"), receiptPath, ...overrides,
	};
	const run = (command, args) => {
		const expected = [
			"attestation", "verify", receiptPath,
			"--bundle", join(dir, "bundle.jsonl"), "--custom-trusted-root", join(dir, "root.jsonl"),
			"--repo", "example/project",
			"--cert-identity", "https://github.com/example/project/.github/workflows/dependencies.yml@refs/heads/main",
			"--source-ref", "refs/heads/main", "--source-digest", base, "--signer-digest", base,
			"--deny-self-hosted-runners", "--predicate-type", "https://slsa.dev/provenance/v1",
			"--format", "json",
		];
		const ok = command === "gh" && JSON.stringify(args) === JSON.stringify(expected);
		const subject = [{ digest: { sha256: hash(bytes) } }];
		const stdout = JSON.stringify([{ verificationResult: { statement: { subject } } }]);
		return changeResult({ status: ok ? 0 : 1, stdout });
	};
	return validate({ ...artifacts, ...policy }, run);
}

for (const [label, overrides] of Object.entries({
	"wrong producer": { workflow: ".github/workflows/other.yml" },
	"wrong source repository": { repository: "fork/project" },
	"wrong lockfile": { lockfile: "frontend/package-lock.json" },
	"missing bundle": { bundle: "" },
	"missing trusted root": { trustedRoot: "" },
})) {
	test(label + " blocks provenance", () => {
		const result = validateReceipt(fixture(), overrides);
		assert.equal(result.status, "UNKNOWN");
		assert.equal(result.stage, "provenance");
	});
}

test("stale producer revision blocks even a matching base in the receipt", () => {
	const input = fixture();
	input.base = input.receipt.base.sha = "c".repeat(40);
	const result = validateReceipt(input);
	assert.equal(result.status, "UNKNOWN");
	assert.equal(result.stage, "provenance");
});

test("replacing both the head report and its hash invalidates the signed comparison", () => {
	const input = fixture([], [match("d")]);
	const signed = hash(JSON.stringify(input.receipt));
	input.headReport = JSON.stringify(report([]));
	input.receipt.head.reportSha256 = hash(input.headReport);
	const result = validateReceipt(input, {}, (output) => {
		const verified = JSON.parse(output.stdout);
		verified[0].verificationResult.statement.subject[0].digest.sha256 = signed;
		return { ...output, stdout: JSON.stringify(verified) };
	});
	assert.equal(result.status, "UNKNOWN");
	assert.equal(result.reason, "expected one verified receipt digest");
});

for (const [label, change] of Object.entries({
	"unavailable verifier": () => ({ status: null, error: new Error("ENOENT") }),
	"failed verification with plausible output": (out) => ({ ...out, status: 1 }),
	"unparseable output": () => ({ status: 0, stdout: "invalid" }),
	"no attestations": () => ({ status: 0, stdout: "[]" }),
	"ambiguous attestations": (out) => ({ ...out, stdout: JSON.stringify(Array(2).fill(JSON.parse(out.stdout)[0])) }),
})) {
	test(label + " blocks provenance", () => {
		const result = validateReceipt(fixture(), {}, change);
		assert.equal(result.status, "UNKNOWN");
		assert.equal(result.stage, "provenance");
	});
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
