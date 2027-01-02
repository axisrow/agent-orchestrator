import assert from "node:assert/strict";
import test from "node:test";
import { adaptConfig, declarationCounterparts, compareLibraries, comparePrograms, parseCompilerOutput, parityLedger, validateDiagnostics, validatePair } from "./tsgo-parity.mjs";

const root = "/fixture/repo";
const cwd = root + "/frontend";
const src = cwd + "/src/current.ts";
const dep = cwd + "/node_modules/pkg/index.d.ts";
const seed = cwd + "/src/ao-tsgo-parity-seed.ts";
const tscLib = cwd + "/node_modules/typescript/lib/lib.es5.d.ts";
const tsgoLib = cwd + "/node_modules/@typescript/native-preview-linux-x64/lib/lib.es5.d.ts";
const parse = (lines, compiler) => parseCompilerOutput(lines.join("\n"), compiler, root, cwd, (file) => file);
const clean = (compiler) => ({ ...parse([compiler === "tsc" ? tscLib : tsgoLib, src, dep], compiler), status: 0 });

test("clean paired inventories retain every non-library declaration", () => {
	const a = clean("tsc"), b = clean("tsgo");
	assert.deepEqual(a.files, ["frontend/node_modules/pkg/index.d.ts", "frontend/src/current.ts"]);
	assert.notDeepEqual(a.compilerLibraries, b.compilerLibraries);
	assert.equal(validatePair(a, b).equal, true);
	assert.throws(() => validatePair(a, { ...b, compilerLibraries: [b.compilerLibraries[0].replace("es5", "es2025")] }), /library names differ/);
	assert.equal(comparePrograms(a, { ...b, files: [b.files[1]] }).missing, 1);
	assert.throws(() => validatePair(a, { ...b, files: [b.files[1]] }), /inventories differ/);
});

test("only compiler standard-library locations may be separated", () => {
	const foreignLibrary = cwd + "/node_modules/pkg/lib.es5.d.ts";
	const a = parse([tscLib, src, foreignLibrary], "tsc");
	assert.ok(a.files.includes("frontend/node_modules/pkg/lib.es5.d.ts"));
	assert.throws(() => parse([tscLib, src, "/foreign/src.ts"], "tsc"), /outside/);
	assert.throws(() => parse([tscLib, src, "Unexpected compiler output"], "tsc"), /Unrecognized/);
	assert.throws(() => parse([src], "tsc"), /Empty compiler/);
});

test("seeded type errors use actual normalized diagnostic identity", () => {
	const a = { ...parse([seed + '(1,14): error TS2322: Type \'"invalid"\' is not assignable to type \'number\'.',
		tscLib, src, dep, seed], "tsc"), status: 2 };
	const b = { ...parse([seed + ':1:14 - error TS2322: Type \'"invalid"\' is not assignable to type \'number\'.',
		tsgoLib, src, dep, seed, "Found 1 error."], "tsgo"), status: 1 };
	assert.equal(validatePair(a, b, "frontend/src/ao-tsgo-parity-seed.ts").equal, true);
	for (const bad of [
		{ ...b, status: 0 },
		{ ...b, status: 137 },
		{ ...b, diagnostics: [] },
		{ ...b, diagnostics: [{ ...b.diagnostics[0], code: 9999 }] },
		{ ...b, diagnostics: [{ ...b.diagnostics[0], file: "frontend/src/current.ts" }] },
		{ ...b, diagnostics: [{ ...b.diagnostics[0], message: "Other type error" }] },
	]) assert.throws(() => validatePair(a, bad, "frontend/src/ao-tsgo-parity-seed.ts"));
	const noSeed = { ...a, files: a.files.filter((file) => !file.includes("-seed.ts")) };
	assert.throws(() => validatePair(noSeed, noSeed, "frontend/src/ao-tsgo-parity-seed.ts"), /missing/);
	assert.throws(() => parse([tscLib, src, "Found 1 error."], "tsc"), /summary/);
	assert.throws(() => validatePair(a, { ...a, status: 0 }), /Clean/);
});

test("donor config adaptation preserves all flags/includes/aliases and rejects ambiguity", () => {
	const original = { compilerOptions: { baseUrl: ".", moduleResolution: "Bundler",
		strict: true, noUnusedLocals: true, paths: { "@/*": ["./src/*"] } }, include: ["src/**/*.ts"] };
	const e2e = { extends: "./tsconfig.json", include: ["e2e/**/*.ts"] };
	const [project, adaptedE2E] = adaptConfig(original, e2e, "ao-parity.json");
	assert.equal(original.compilerOptions.baseUrl, ".");
	assert.equal(project.compilerOptions.baseUrl, undefined);
	assert.equal(project.compilerOptions.strict, true);
	assert.equal(project.compilerOptions.noUnusedLocals, true);
	assert.deepEqual(project.compilerOptions.paths, original.compilerOptions.paths);
	assert.deepEqual(project.include, original.include);
	assert.deepEqual(adaptedE2E, { ...e2e, extends: "./ao-parity.json" });
	for (const options of [{ baseUrl: "/tmp" }, { moduleResolution: "Node" },
		{ paths: { "@/*": ["src/*"] } }, { paths: {} }, { paths: { "@/*": [] } }]) {
		assert.throws(() => adaptConfig({ ...original, compilerOptions: { ...original.compilerOptions, ...options } }, e2e, "ao-parity.json"));
	}
	assert.throws(() => adaptConfig(original, { ...e2e, extends: "./other.json" }, "ao-parity.json"));
});

test("mismatch evidence reveals only bounded sanitized relative identities", () => {
	const missing = ["frontend/src/missing.ts", "frontend/node_modules/pkg/index.d.ts",
		"/private/host-specific.ts", "../outside.ts", "frontend/odd\nname.ts",
		...Array.from({ length: 64 }, (_, index) => "frontend/src/extra-" + index + ".ts")];
	const other = ["frontend/src/extra.ts"];
	const result = comparePrograms({ files: missing }, { files: other });
	assert.equal(result.equal, false);
	assert.equal(result.missing, 69);
	assert.equal(result.extra, 1);
	assert.equal(result.missingEvidence.paths.length, 64);
	assert.equal(result.missingEvidence.omitted, 5);
	assert.deepEqual(result.missingEvidence.paths.slice(0, 2), missing.slice(0, 2));
	assert.ok(result.missingEvidence.paths.slice(2, 5).every((p) => p.startsWith("[redacted relative identity sha256:")));
	assert.deepEqual(result.extraEvidence.paths, other);
	assert.ok(!JSON.stringify(result).includes("/private/host-specific.ts"));
	assert.ok(!JSON.stringify(result).includes("../outside.ts"));
	const lib = compareLibraries({ compilerLibraries: [tscLib] },
		{ compilerLibraries: [tsgoLib.replace("es5", "es2025")] });
	assert.deepEqual(lib.missingEvidence.paths, ["lib.es5.d.ts"]);
	assert.deepEqual(lib.extraEvidence.paths, ["lib.es2025.d.ts"]);
});

test("known clean parity HOLD still collects independent projects and seed diagnostics, terminal HOLD stays", () => {
	const ledger = parityLedger();
	const a = clean("tsc"), b = clean("tsgo");
	const divergent = { ...b, files: [b.files[1]], compilerLibraries: [tsgoLib.replace("es5", "es2025")] };
	assert.equal(ledger.check("frontend: clean compilers", () => validatePair(a, divergent)), null);
	ledger.check("frontend: clean diagnostics", () => validateDiagnostics(a, divergent));
	const diagnostic = { file: "frontend/src/ao-tsgo-parity-seed.ts", line: 1, column: 14,
		category: "error", code: 2322, message: "incompatible assignment" };
	const seedPath = diagnostic.file;
	const negativeA = { ...a, files: [...a.files, seedPath], diagnostics: [diagnostic], status: 2 };
	const negativeB = { ...divergent, files: [...divergent.files, seedPath], diagnostics: [diagnostic], status: 1 };
	assert.equal(ledger.check("frontend: seeded compilers", () => validatePair(negativeA, negativeB, seedPath)), null);
	ledger.check("frontend: seeded diagnostics", () => validateDiagnostics(negativeA, negativeB, seedPath));
	assert.equal(ledger.check("e2e: clean compilers", () => validatePair(a, b)).equal, true);
	assert.equal(ledger.check("e2e: seeded compilers", () => validatePair(negativeA,
		{ ...negativeA, compilerLibraries: b.compilerLibraries, status: 1 }, seedPath)).equal, true);
	assert.deepEqual(ledger.checks.map((check) => check.pass), [false, true, false, true, true, true]);
	assert.equal(ledger.failures.length, 2);
	assert.throws(() => ledger.finish(), /audit required/);
	assert.throws(() => ledger.check("unexpected", () => { throw new Error("unexpected execution failure"); }), /unexpected/);
	const cleanLedger = parityLedger();
	cleanLedger.check("clean", () => validatePair(a, b));
	assert.doesNotThrow(() => cleanLedger.finish());
});

test("counterpart evidence only uses included same-package declaration names", () => {
	const missing = "packages/product-ui/node_modules/pkg/dist/index.d.ts";
	const same = "frontend/node_modules/pkg/dist/index.d.ts";
	const nested = "frontend/node_modules/other/node_modules/pkg/dist/index.d.ts";
	const unrelated = "frontend/node_modules/not-pkg/dist/index.d.ts";
	const own = "frontend/src/current.ts";
	const original = { version: "1.0.0", integrityHash: "exact", fileHash: "same",
		resolutionComplete: true, resolutionHash: "path-a" };
	const calls = [];
	const evidence = declarationCounterparts({ files: [missing, own] },
		{ files: [same, nested, unrelated] }, (file, directory, name) => {
			calls.push([file, directory, name]);
			return file === nested ? { ...original, resolutionHash: "path-b" } : original;
		});
	assert.equal(evidence.evidenceOnly, true);
	assert.equal(evidence.rows[0].includedCount, 2);
	assert.deepEqual(evidence.rows[0].included.map((x) => x.file), [same, nested]);
	assert.equal(evidence.rows[0].included[0].sameLockedPackage, true);
	assert.equal(evidence.rows[0].included[0].sameDeclarationBytes, true);
	assert.equal(evidence.rows[0].included[0].sameDirectResolutionPaths, true);
	assert.equal(evidence.rows[0].included[1].sameDirectResolutionPaths, false);
	assert.equal(evidence.rows[1].status, "unclassified");
	assert.equal(calls.length, 3);
	assert.equal(calls[2][1], "frontend/node_modules/other/node_modules/pkg");
	assert.equal(comparePrograms({ files: [missing] }, { files: [same] }).equal, false);
});

test("unknown package identity or unresolved peer cannot be equivalent", () => {
	const a = "frontend/node_modules/a/node_modules/@scope/pkg/dist/index.d.mts";
	const b = "frontend/node_modules/b/node_modules/@scope/pkg/dist/index.d.mts";
	const original = { version: "1.0.0", integrityHash: "exact", fileHash: "same",
		resolutionComplete: true, resolutionHash: "path-a" };
	const evidence = declarationCounterparts({ files: [a] }, { files: [b] }, (file) =>
		file === a ? original : { ...original, integrityHash: "other", resolutionComplete: false });
	assert.equal(evidence.rows[0].includedCount, 1);
	assert.equal(evidence.rows[0].included[0].sameLockedPackage, false);
	assert.equal(evidence.rows[0].included[0].sameDeclarationBytes, true);
	assert.equal(evidence.rows[0].included[0].sameDirectResolutionPaths, false);
	const unknown = declarationCounterparts({ files: [a] }, { files: [b] }, () => null);
	assert.equal(unknown.rows[0].original, null);
	assert.equal(unknown.rows[0].included[0].sameLockedPackage, false);
	assert.equal(unknown.rows[0].included[0].sameDeclarationBytes, false);
	assert.equal(unknown.rows[0].included[0].sameDirectResolutionPaths, false);
});
