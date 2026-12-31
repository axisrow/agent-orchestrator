// Offline validation only. See docs/dependency-receipt.md for the trust boundary.
import { spawnSync } from "node:child_process";
import { resolve } from "node:path";
import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";

const maxAgeMs = 86_400_000;
const severities = ["Negligible", "Low", "Medium", "High", "Critical"];
const digest = (bytes) => createHash("sha256").update(bytes).digest("hex");
const present = (value) => typeof value === "string" && value.trim().length > 0;

function requireEvidence(condition, reason) {
	if (!condition) throw new Error(reason);
}

// Require an explicit adjacency list even for leaves. Walk each ref once,
// retaining the first (shortest, lexically tie-broken) path through cycles.
function resolvedPaths(bom) {
	const root = bom.metadata?.component?.["bom-ref"];
	requireEvidence(bom.bomFormat === "CycloneDX" && present(root) &&
		Array.isArray(bom.components) && bom.components.length && Array.isArray(bom.dependencies),
		"missing CycloneDX graph");
	const packages = new Map();
	const purls = new Set();
	for (const component of bom.components) {
		const { "bom-ref": ref, purl, version } = component;
		requireEvidence(present(ref) && ref !== root && !packages.has(ref) &&
			!component.components?.length && present(purl) && !purls.has(purl) &&
			/^pkg:npm\/(?:%40[\w.-]+\/)?[\w.-]+@\d+\.\d+\.\d+(?:-[\w.-]+)?(?:\+[\w.-]+)?$/.test(purl) &&
			present(version) && purl.slice(8).replace(/^%40/, "@") === component.name + "@" + version &&
			component.scope !== "excluded", `unsupported or duplicate component ${ref}`);
		packages.set(ref, purl);
		purls.add(purl);
	}
	const edges = new Map();
	for (const { ref, dependsOn } of bom.dependencies) {
		requireEvidence((ref === root || packages.has(ref)) && !edges.has(ref) &&
			Array.isArray(dependsOn), `invalid dependency list for ${ref}`);
		edges.set(ref, dependsOn.slice().sort());
	}
	const paths = new Map([[root, []]]);
	for (const [ref, path] of paths) {
		requireEvidence(edges.has(ref), `missing dependency list for ${ref}`);
		for (const child of edges.get(ref)) {
			requireEvidence(packages.has(child), `unresolved edge ${ref} -> ${child}`);
			if (!paths.has(child)) paths.set(child, [...path, packages.get(child)]);
		}
	}
	const result = new Map();
	for (const [ref, purl] of packages) {
		requireEvidence(paths.has(ref), `unreachable component ${ref}`);
		result.set(purl, paths.get(ref));
	}
	return result;
}

function timestamp(value) {
	requireEvidence(present(value) && /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z$/.test(value) &&
		new Date(value).toISOString().slice(0, 19) === value.slice(0, 19), "invalid UTC timestamp");
	return Date.parse(value);
}

function audit(sha, evidence, sbom, report, now) {
	requireEvidence(typeof sha === "string" && /^[0-9a-f]{40}$/.test(sha) && evidence?.sha === sha,
		"missing or mismatched commit");
	requireEvidence(evidence.scope === "npm-lockfile" && evidence.complete === true,
		"incomplete or unsupported scope");
	requireEvidence(evidence.sbomSha256 === digest(sbom) && evidence.reportSha256 === digest(report),
		"artifact digest mismatch");
	const paths = resolvedPaths(JSON.parse(sbom));
	requireEvidence(Array.isArray(evidence.coveredPurls), "missing package coverage");
	const covered = new Set(evidence.coveredPurls);
	for (const [purl, path] of paths) {
		requireEvidence(covered.has(purl), `unscanned path ${path.join(" -> ")}`);
	}
	requireEvidence(covered.size === evidence.coveredPurls.length && covered.size === paths.size,
		"unexpected or duplicate scan coverage");

	const { descriptor, matches, ignoredMatches = [], alertsByPackage = [] } = JSON.parse(report);
	requireEvidence(descriptor?.name === "grype" && present(descriptor.version) &&
		Array.isArray(matches) && Array.isArray(ignoredMatches) && !ignoredMatches.length &&
		Array.isArray(alertsByPackage) && !alertsByPackage.length,
		"missing Grype evidence or unhandled matches/alerts");
	const db = descriptor.db?.status ?? descriptor.db;
	requireEvidence(db?.valid === true && !db.error, "invalid scanner database");
	const scanned = timestamp(descriptor.timestamp);
	const built = timestamp(db.built);
	requireEvidence(Number.isFinite(now) && built <= scanned && scanned <= now && now - built <= maxAgeMs,
		"stale or future scan/database");

	const findings = new Map();
	for (const { artifact, vulnerability } of matches) {
		const { id, severity, dataSource, fix } = vulnerability;
		const { purl, name, version } = artifact;
		requireEvidence(paths.has(purl) && purl.slice(8).replace(/^%40/, "@") === name + "@" + version &&
			present(id) && present(dataSource) &&
			severities.includes(severity) && Array.isArray(fix?.versions) && fix.versions.every(present),
			`unresolved Grype match ${id} for ${purl}`);
		const key = JSON.stringify([purl, id]);
		const finding = { id, severity, dataSource, fixedVersions: fix.versions.slice().sort(), path: paths.get(purl) };
		requireEvidence(!findings.has(key) || JSON.stringify(findings.get(key)) === JSON.stringify(finding),
			`conflicting Grype match ${id}`);
		findings.set(key, finding);
	}
	return { findings, version: descriptor.version, built };
}

// Only a trusted main workflow at the base revision may sign the comparison.
// Recheck the verified subject against the bytes we parse, even if the file
// changed between our read and gh opening it.
function verifiedReceipt({ base, head, repository, workflow, lockfile, receiptPath, bundle, trustedRoot }, run) {
	requireEvidence([base, head].every((sha) => typeof sha === "string" && /^[0-9a-f]{40}$/.test(sha)),
		"missing or invalid commit");
	requireEvidence(present(repository) && /^[\w.-]+\/[\w.-]+$/.test(repository) &&
		present(workflow) && /^\.github\/workflows\/[\w.-]+\.ya?ml$/.test(workflow) &&
		present(lockfile) && /^(?:[\w@.-]+\/)*package-lock\.json$/.test(lockfile) &&
		!lockfile.split("/").some((part) => part === "." || part === "..") &&
		[receiptPath, bundle, trustedRoot].every(present), "missing or invalid provenance inputs");
	const bytes = readFileSync(receiptPath);
	const ref = "refs/heads/main";
	const result = run("gh", [
		"attestation", "verify", resolve(receiptPath),
		"--bundle", resolve(bundle), "--custom-trusted-root", resolve(trustedRoot),
		"--repo", repository, "--cert-identity", `https://github.com/${repository}/${workflow}@${ref}`,
		"--source-ref", ref, "--source-digest", base, "--signer-digest", base,
		"--deny-self-hosted-runners", "--predicate-type", "https://slsa.dev/provenance/v1",
		"--format", "json",
	], { encoding: "utf8", timeout: 30_000 });
	requireEvidence(!result.error && result.status === 0, "GitHub attestation verification failed or unavailable");
	const verified = JSON.parse(result.stdout);
	const subjects = verified[0]?.verificationResult?.statement?.subject;
	requireEvidence(Array.isArray(verified) && verified.length === 1 &&
		Array.isArray(subjects) && subjects.length === 1 && subjects[0]?.digest?.sha256 === digest(bytes),
		"expected one verified receipt digest");
	const receipt = JSON.parse(bytes);
	requireEvidence(receipt.lockfile === lockfile, "wrong lockfile");
	return receipt;
}

export function validateReceipt(input, run = spawnSync) {
	const { base, head, baseBom, headBom, baseReport, headReport } = input;
	let stage = "provenance";
	try {
		const receipt = verifiedReceipt(input, run);
		const now = input.now ?? Date.now();
		stage = "base";
		const before = audit(base, receipt?.base, baseBom, baseReport, now);
		stage = "head";
		const after = audit(head, receipt.head, headBom, headReport, now);
		stage = "comparison";
		requireEvidence(before.version === after.version && before.built === after.built,
			"different scanner or database snapshots");
		const keys = new Set([...before.findings.keys(), ...after.findings.keys()]);
		const findings = [...keys].sort().map((key) => {
			const old = before.findings.get(key);
			const current = after.findings.get(key);
			let change = "pre-existing";
			if (!old) change = "introduced";
			else if (!current) change = "fixed";
			else if (severities.indexOf(current.severity) > severities.indexOf(old.severity)) change = "worsened";
			return { change, ...(current ?? old) };
		});
		const blocked = findings.some(({ change }) => change === "introduced" || change === "worsened");
		return { base, head, status: blocked ? "FAIL" : "PASS", findings };
	} catch (error) {
		return { base, head, status: "UNKNOWN", stage, reason: error.message };
	}
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
	try {
		const [base, head, repository, workflow, lockfile, trustedRoot, bundle, receiptPath,
			baseBom, headBom, baseReport, headReport] = process.argv.slice(2);
		requireEvidence(process.argv.length === 14, "expected 12 inputs (see docs/dependency-receipt.md)");
		const result = validateReceipt({
			base, head, repository, workflow, lockfile, trustedRoot, bundle, receiptPath,
			baseBom: readFileSync(baseBom), headBom: readFileSync(headBom),
			baseReport: readFileSync(baseReport), headReport: readFileSync(headReport),
		});
		console.log(JSON.stringify(result));
		process.exitCode = result.status === "PASS" ? 0 : result.status === "FAIL" ? 1 : 2;
	} catch (error) {
		console.log(JSON.stringify({ status: "UNKNOWN", reason: error.message }));
		process.exitCode = 2;
	}
}
