import assert from "node:assert/strict";
import test from "node:test";
import { adaptConfig, comparePrograms, parseCompilerOutput, validatePair } from "./tsgo-parity.mjs";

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
