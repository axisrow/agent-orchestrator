// Read-only parity shadow for upstream #7047. The existing tsc scripts are
// still required. This tool deliberately does not choose a new compiler.
import fs from "node:fs";
import path from "node:path";
import { createRequire } from "node:module";
import { spawnSync } from "node:child_process";
import { randomUUID, createHash } from "node:crypto";
import { fileURLToPath, pathToFileURL } from "node:url";
import { performance } from "node:perf_hooks";

const PIN = "7.0.0-dev.20260707.2";
const TIMEOUT = 6 * 60 * 1000;
const MAX_OUTPUT = 32 * 1024 * 1024;

class ParityError extends Error {}

function insist(condition, reason) {
	if (!condition) throw new ParityError(reason);
}

function sortedUnique(values) {
	return [...new Set(values)].sort();
}

function digest(value) {
	return createHash("sha256").update(JSON.stringify(value)).digest("hex");
}

function safeRelative(root, absolute) {
	const relative = path.relative(root, absolute);
	insist(relative !== "" && !relative.startsWith(".." + path.sep) &&
		relative !== ".." && !path.isAbsolute(relative), "Compiler file lies outside the checkout");
	return relative.split(path.sep).join("/");
}

// Never drop application or dependency declarations. Only known compiler
// standard library locations are separated, since TS 7's own lib versions
// differ from TS 5. Their list is reported independently, not silently discarded.
function compilerLibrary(relative, compiler) {
	const prefix = compiler === "tsc"
		? /^frontend\/node_modules\/typescript\/lib\//
		: /^frontend\/node_modules\/@typescript\/native-preview(?:-[a-z0-9-]+)?\/(?:lib\/)?/;
	if (!prefix.test(relative)) return false;
	const tail = relative.replace(prefix, "");
	return /^lib(?:\.[a-z0-9.-]+)?\.d\.ts$/.test(tail);
}

export function parseCompilerOutput(output, compiler, root, cwd, identifyFile) {
	const files = [];
	const compilerLibraries = [];
	const diagnostics = [];
	let summaryCount;
	for (const raw of output.split(/\r?\n/)) {
		const line = raw.trimEnd();
		if (line === "") continue;
		const diagnostic = /^(.*?)\((\d+),(\d+)\): (error|warning) TS(\d+): (.*)$/.exec(line) ||
			/^(.*?):(\d+):(\d+) - (error|warning) TS(\d+): (.*)$/.exec(line);
		const global = /^(error|warning) TS(\d+): (.*)$/.exec(line);
		const summary = /^Found (\d+) errors?(?: in .+)?\.?$/.exec(line);
		if (diagnostic) {
			const [, name, row, column, category, code, message] = diagnostic;
			diagnostics.push({ file: safeRelative(root, path.resolve(cwd, name)),
				line: Number(row), column: Number(column), category, code: Number(code), message });
		} else if (global) {
			const [, category, code, message] = global;
			diagnostics.push({ file: "", line: 0, column: 0, category, code: Number(code), message });
		} else if (summary) {
			insist(summaryCount === undefined, "Duplicate compiler diagnostic summary");
			summaryCount = Number(summary[1]);
		} else if (path.isAbsolute(line)) {
			// The production resolver verifies a regular file before accepting
			// it. An unexpected virtual path is HOLD, never silently excluded.
			const canonical = safeRelative(root, identifyFile(line));
			if (compilerLibrary(canonical, compiler)) compilerLibraries.push(canonical);
			else files.push(canonical);
		} else {
			// Do not guess at unfamiliar diagnostic output, continuation text,
			// compiler warnings, or unsupported listing formats.
			throw new ParityError("Unrecognized compiler output; parity not established");
		}
	}
	insist(summaryCount === undefined || summaryCount === diagnostics.length, "Compiler diagnostic summary counts differ");
	insist(files.length > 0 && compilerLibraries.length > 0, "Empty compiler program or library inventory");
	return {
		files: sortedUnique(files),
		compilerLibraries: sortedUnique(compilerLibraries),
		diagnostics: diagnostics.sort((left, right) => {
			const a = JSON.stringify(left), b = JSON.stringify(right);
			return a < b ? -1 : a > b ? 1 : 0;
		}),
	};
}

// Evidence identities are checkout-relative (already resolved by the parser).
// Bound output and redact any unexpected control/space/path syntax instead of
// leaking arbitrary compiler text or an external path into the receipt.
function boundedPaths(paths) {
	const limit = 64;
	return {
		paths: paths.slice(0, limit).map((value) =>
			typeof value === "string" && value.length <= 240 && /^[a-zA-Z0-9@._+/-]+$/.test(value) &&
			!value.startsWith("/") && !value.split("/").some((part) => part === "" || part === "." || part === "..")
				? value : "[redacted relative identity sha256:" + digest(value) + "]"),
		omitted: Math.max(0, paths.length - limit),
	};
}

export function comparePrograms(left, right) {
	const a = new Set(left.files), b = new Set(right.files);
	const missing = left.files.filter((file) => !b.has(file));
	const extra = right.files.filter((file) => !a.has(file));
	return { equal: missing.length === 0 && extra.length === 0,
		missing: missing.length, extra: extra.length,
		missingHash: digest(missing), extraHash: digest(extra),
		missingEvidence: boundedPaths(missing), extraEvidence: boundedPaths(extra),
		leftHash: digest(left.files), rightHash: digest(right.files) };
}

// Diagnostic evidence only. A matching declaration is not permission to
// normalize the inventory or switch compilers; the existing strict gate stays.
export function declarationCounterparts(left, right, inspect) {
	const included = new Set(right.files);
	const missing = left.files.filter((file) => !included.has(file));
	const split = (file) => {
		const match = /^(frontend|packages\/product-ui)\/(?:.*\/)?node_modules\/((?:@[^/]+\/)?[^/]+)\/(.+\.d\.(?:ts|mts|cts))$/.exec(file);
		return match ? { name: match[2], suffix: match[3], directory: file.slice(0, -match[3].length - 1) } : null;
	};
	const index = new Map();
	for (const file of right.files) {
		const p = split(file);
		if (!p) continue;
		const key = p.name + "/" + p.suffix;
		const list = index.get(key) ?? [];
		list.push({ file, directory: p.directory });
		index.set(key, list);
	}
	const rows = missing.slice(0, 64).map((file) => {
		const p = split(file);
		const paths = boundedPaths([file]).paths;
		if (!p || paths[0] !== file) return { file: paths[0], status: "unclassified" };
		const original = inspect(file, p.directory, p.name);
		const candidates = index.get(p.name + "/" + p.suffix) ?? [];
		return { file, original, includedCount: candidates.length,
			included: candidates.slice(0, 8).map((c) => {
				const candidate = inspect(c.file, c.directory, p.name);
				return { file: boundedPaths([c.file]).paths[0], candidate,
					sameLockedPackage: Boolean(original && candidate && original.version === candidate.version &&
						original.integrityHash && original.integrityHash === candidate.integrityHash),
					sameDeclarationBytes: Boolean(original && candidate && original.fileHash === candidate.fileHash),
					sameDirectResolutionPaths: Boolean(original && candidate && original.resolutionComplete &&
						candidate.resolutionComplete && original.resolutionHash === candidate.resolutionHash) };
			}), omittedCandidates: Math.max(0, candidates.length - 8) };
	});
	return { evidenceOnly: true, rows, omittedMissing: Math.max(0, missing.length - 64) };
}

function installedDeclarationInspector(root, locks) {
	const cache = new Map();
	const inside = (relative) => {
		const file = path.join(root, relative);
		const actual = fs.realpathSync(file);
		safeRelative(root, actual);
		return actual;
	};
	const read = (file) => {
		const st = fs.statSync(file);
		if (!st.isFile() || st.size > 4 * 1024 * 1024) throw new Error("Unbounded package evidence");
		return fs.readFileSync(file);
	};
	const hashBytes = (data) => createHash("sha256").update(data).digest("hex");
	const direct = (directory, name) => {
		if (!/^(?:@[a-zA-Z0-9._-]+\/)?[a-zA-Z0-9._-]+$/.test(name) ||
			name.split("/").some((part) => part === "." || part === "..")) return null;
		// npm package visibility only, not a claim about a compiler's import
		// condition or transitive graph. Use physical package directories.
		let cursor = directory;
		for (;;) {
			if (path.basename(cursor) !== "node_modules") {
				const candidate = path.join(cursor, "node_modules", name, "package.json");
				try {
					const actual = fs.realpathSync(candidate);
					const relative = safeRelative(root, actual);
					const m = JSON.parse(read(actual));
					if (m.name !== name || typeof m.version !== "string") return null;
					return [name, relative, m.version, hashBytes(read(actual))];
				} catch (error) {
					if (error?.code !== "ENOENT") return null;
				}
			}
			if (cursor === root) return null;
			const parent = path.dirname(cursor);
			if (parent === cursor) return null;
			cursor = parent;
		}
	};
	return (file, directory, name) => {
		if (cache.has(file)) return cache.get(file);
		let result = null;
		try {
			const prefix = directory.startsWith("frontend/") ? "frontend" : "packages/product-ui";
			const record = locks[prefix]?.packages?.[directory.slice(prefix.length + 1)];
			const manifest = JSON.parse(read(inside(directory + "/package.json")));
			if (manifest.name !== name || typeof manifest.version !== "string" ||
				record?.version !== manifest.version || typeof record.integrity !== "string" ||
				!/^[0-9A-Za-z.+-]{1,80}$/.test(manifest.version)) return null;
			const deps = sortedUnique(Object.keys({ ...manifest.dependencies, ...manifest.optionalDependencies, ...manifest.peerDependencies }));
			const resolutions = deps.slice(0, 64).map((dep) => direct(inside(directory), dep));
			const complete = deps.length <= 64 && resolutions.every(Boolean);
			result = { version: manifest.version, integrityHash: digest(record.integrity),
				fileHash: hashBytes(read(inside(file))), manifestHash: hashBytes(read(inside(directory + "/package.json"))),
				resolutionComplete: complete, dependencyCount: deps.length,
				resolutionHash: digest(resolutions),
				resolutionPaths: boundedPaths(resolutions.filter(Boolean).map((row) => row[1])),
				unresolved: deps.length - resolutions.filter(Boolean).length };
		} catch {
			// Missing or ambiguous physical evidence is explicit, never equivalent.
		}
		cache.set(file, result);
		return result;
	};
}

export function compareLibraries(left, right) {
	const names = (arm) => sortedUnique(arm.compilerLibraries.map((file) => path.basename(file)));
	return comparePrograms({ files: names(left) }, { files: names(right) });
}

export function validateDiagnostics(left, right, seed) {
	insist(JSON.stringify(left.diagnostics) === JSON.stringify(right.diagnostics),
		"Compiler diagnostics differ");
	if (seed === undefined) {
		insist(left.status === 0 && right.status === 0 &&
			left.diagnostics.length === 0 && right.diagnostics.length === 0,
			"Clean compiler checks did not both succeed");
	} else {
		// Different compiler exit-code conventions can represent the same
		// diagnostic failure. Signals/timeouts are rejected by runCompiler.
		insist([1, 2].includes(left.status) && [1, 2].includes(right.status),
			"Seeded type error was not refused by both compilers");
		insist(left.files.includes(seed) && right.files.includes(seed),
			"Seeded type error missing from a compiler program");
		insist(left.diagnostics.length === 1 && right.diagnostics.length === 1 &&
			left.diagnostics[0].file === seed && left.diagnostics[0].line === 1 &&
			left.diagnostics[0].code === 2322 && left.diagnostics[0].category === "error",
			"Seeded type-error diagnostics not exact");
	}
}

export function validatePair(left, right, seed) {
	const program = comparePrograms(left, right);
	// Compiler-specific paths may differ, but a different standard-library
	// coverage is not automatically equivalent. Review exact differences from
	// a real run before allowing any exception.
	insist(compareLibraries(left, right).equal,
		"Compiler standard-library names differ; audit required");
	insist(program.equal, "Compiler source/declaration inventories differ");
	validateDiagnostics(left, right, seed);
	return program;
}

// A known parity disagreement is evidence, not permission to stop collecting
// independent project/seed comparisons or to report success. Unexpected
// execution/I/O errors still abort; never turn them into a passing receipt.
export function parityLedger() {
	const failures = [];
	const checks = [];
	return {
		failures,
		checks,
		check(label, operation) {
			try {
				const result = operation();
				checks.push({ label, pass: true });
				return result;
			} catch (error) {
				if (!(error instanceof ParityError)) throw error;
				failures.push({ label, reason: error.message });
				checks.push({ label, pass: false });
				return null;
			}
		},
		finish() {
			insist(failures.length === 0, "One or more compiler parity checks failed; audit required");
		},
	};
}

function readJSON(file) {
	return JSON.parse(fs.readFileSync(file, "utf8"));
}

function identifyFile(file) {
	const actual = fs.realpathSync(file);
	insist(fs.statSync(actual).isFile(), "Compiler program entry not a regular file");
	return actual;
}

function runCompiler(binary, compiler, config, root, cwd) {
	const started = performance.now();
	const result = spawnSync(binary, ["--noEmit", "--pretty", "false", "--listFiles", "-p", config], {
		cwd, encoding: "utf8", timeout: TIMEOUT, maxBuffer: MAX_OUTPUT,
		env: { ...process.env, NO_COLOR: "1", FORCE_COLOR: "0" },
	});
	const elapsedMs = Math.round(performance.now() - started);
	insist(!result.error && result.signal === null && Number.isInteger(result.status),
		"Compiler failed to execute or timed out");
	const parsed = parseCompilerOutput(
		[result.stdout, result.stderr].filter(Boolean).join("\n"), compiler, root, cwd, identifyFile,
	);
	return { ...parsed, status: result.status, elapsedMs };
}

function summarize(name, arm) {
	return { name, status: arm.status, elapsedMs: arm.elapsedMs, files: arm.files.length,
		fileDigest: digest(arm.files), diagnosticCount: arm.diagnostics.length,
		diagnosticDigest: digest(arm.diagnostics),
		diagnosticEvidence: arm.diagnostics.slice(0, 16).map((d) => ({
			file: d.file === "" ? "" : boundedPaths([d.file]).paths[0], line: d.line, column: d.column,
			category: d.category, code: d.code, messageHash: digest(d.message),
		})), diagnosticOmitted: Math.max(0, arm.diagnostics.length - 16), compilerLibraries: arm.compilerLibraries };
}

export function adaptConfig(project, e2e, adaptedProjectName) {
	insist(project && project.compilerOptions && project.compilerOptions.baseUrl === ".",
		"Unexpected original frontend baseUrl; review adaptation");
	insist(project.compilerOptions.moduleResolution === "Bundler",
		"Unexpected frontend resolver; review adaptation");
	// Upstream removed baseUrl only because every alias already uses an
	// explicit relative target. Do not remove it for other path layouts.
	const aliases = Object.values(project.compilerOptions.paths ?? {});
	insist(aliases.length > 0 && aliases.every((values) => Array.isArray(values) && values.length > 0 && values.every(
		(value) => typeof value === "string" && /^\.\.?\/.+/.test(value))),
		"Non-relative frontend alias; review adaptation");
	insist(e2e && e2e.extends === "./tsconfig.json",
		"Unexpected E2E configuration inheritance");
	const next = structuredClone(project);
	delete next.compilerOptions.baseUrl;
	return [next, { ...structuredClone(e2e), extends: "./" + adaptedProjectName }];
}

function main() {
	// This first proof runs only on the ordinary Linux hosted frontend lane.
	// Native preview installation/behavior on other hosts is not accepted here.
	insist(process.platform === "linux" && process.arch === "x64", "Parity shadow requires Linux x64");
	const cwd = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
	const root = path.dirname(cwd);
	const require = createRequire(path.join(cwd, "package.json"));
	const ts = require("typescript");
	const manifest = readJSON(path.join(cwd, "package.json"));
	const lock = readJSON(path.join(cwd, "package-lock.json"));
	const native = lock.packages?.["node_modules/@typescript/native-preview"];
	const nativeInstalled = readJSON(path.join(cwd, "node_modules/@typescript/native-preview/package.json"));
	const platformName = "node_modules/@typescript/native-preview-linux-x64";
	const platform = readJSON(path.join(cwd, platformName, "package.json"));
	insist(manifest.devDependencies?.["@typescript/native-preview"] === PIN &&
		native?.version === PIN && nativeInstalled.version === PIN &&
		lock.packages?.[platformName]?.version === PIN && platform.version === PIN &&
		ts.version === lock.packages?.["node_modules/typescript"]?.version,
		"Compiler versions do not match the reviewed lock");
	const binaries = {
		tsc: path.join(cwd, "node_modules/.bin/tsc"),
		tsgo: path.join(cwd, "node_modules/.bin/tsgo"),
	};
	for (const [compiler, binary] of Object.entries(binaries)) {
		fs.accessSync(binary, fs.constants.X_OK);
		const relative = safeRelative(root, identifyFile(binary));
		const prefix = compiler === "tsc" ? "frontend/node_modules/typescript/" : "frontend/node_modules/@typescript/native-preview/";
		insist(relative.startsWith(prefix), "Compiler executable is not the selected local package");
		const version = spawnSync(binary, ["--version"], { cwd, encoding: "utf8", timeout: 10000 });
		const expected = compiler === "tsc" ? ts.version : PIN;
		insist(!version.error && version.status === 0 && version.signal === null && !version.stderr.trim() &&
			version.stdout.trim() === "Version " + expected, "Compiler binary version not verified");
	}
	const readConfig = (name) => {
		const result = ts.readConfigFile(path.join(cwd, name), ts.sys.readFile);
		insist(!result.error, "Original TypeScript config could not be read");
		return result.config;
	};
	const token = randomUUID();
	const adaptedNames = ["ao-tsgo-parity-" + token + ".json", "ao-tsgo-parity-e2e-" + token + ".json"];
	const [project, e2e] = adaptConfig(readConfig("tsconfig.json"), readConfig("tsconfig.e2e.json"), adaptedNames[0]);
	const created = new Set();
	// This shadow deliberately writes only unique temporary files in its own
	// checkout; no existing source/config is overwritten or scanned for cleanup.
	const create = (relative, content) => {
		const filename = path.join(cwd, relative);
		const fd = fs.openSync(filename, "wx", 0o600);
		created.add(filename);
		try {
			fs.writeFileSync(fd, content);
		} finally {
			fs.closeSync(fd);
		}
		return filename;
	};
	const remove = (filename) => {
		if (created.has(filename)) {
			fs.unlinkSync(filename);
			created.delete(filename);
		}
	};
	const inspectDeclaration = installedDeclarationInspector(root, {
		frontend: lock, "packages/product-ui": readJSON(path.join(root, "packages/product-ui/package-lock.json")),
	});
	const reports = [];
	const ledger = parityLedger();
	try {
		create(adaptedNames[0], JSON.stringify(project));
		create(adaptedNames[1], JSON.stringify(e2e));
		for (const [label, original, adapted, seedDir] of [
			["frontend", "tsconfig.json", adaptedNames[0], "src"],
			["e2e", "tsconfig.e2e.json", adaptedNames[1], "e2e"],
		]) {
			const originalTSC = runCompiler(binaries.tsc, "tsc", original, root, cwd);
			const adaptedTSC = runCompiler(binaries.tsc, "tsc", adapted, root, cwd);
			const adaptedTSGO = runCompiler(binaries.tsgo, "tsgo", adapted, root, cwd);
			console.log(JSON.stringify({ project: label, clean: [
				summarize("original-tsc", originalTSC), summarize("adapted-tsc", adaptedTSC),
				summarize("adapted-tsgo", adaptedTSGO),
			], configParity: comparePrograms(originalTSC, adaptedTSC), compilerParity: comparePrograms(adaptedTSC, adaptedTSGO),
				configLibraryParity: compareLibraries(originalTSC, adaptedTSC),
				compilerLibraryParity: compareLibraries(adaptedTSC, adaptedTSGO),
				declarationEvidence: declarationCounterparts(adaptedTSC, adaptedTSGO, inspectDeclaration) }));
			ledger.check(label + ": config library", () =>
				insist(JSON.stringify(originalTSC.compilerLibraries) === JSON.stringify(adaptedTSC.compilerLibraries),
					"Config adaptation changed original compiler library inventory"));
			const configParity = ledger.check(label + ": clean config", () => validatePair(originalTSC, adaptedTSC));
			const compilerParity = ledger.check(label + ": clean compilers", () => validatePair(adaptedTSC, adaptedTSGO));
			ledger.check(label + ": clean diagnostics", () => validateDiagnostics(adaptedTSC, adaptedTSGO));
			// The seed is inserted in the real configured include glob, not
			// added as a compiler command-line override or a second tiny project.
			const seedName = path.join(seedDir, "ao-tsgo-parity-" + token + ".ts");
			const seed = create(seedName, 'export const aoParityTypeError: number = "invalid";\n');
			const seedRelative = safeRelative(root, seed);
			try {
				const negativeTSC = runCompiler(binaries.tsc, "tsc", adapted, root, cwd);
				const negativeTSGO = runCompiler(binaries.tsgo, "tsgo", adapted, root, cwd);
				console.log(JSON.stringify({ project: label, negative: [
					summarize("negative-tsc", negativeTSC), summarize("negative-tsgo", negativeTSGO),
				], negativeParity: comparePrograms(negativeTSC, negativeTSGO),
					negativeLibraryParity: compareLibraries(negativeTSC, negativeTSGO),
					declarationEvidence: declarationCounterparts(negativeTSC, negativeTSGO, inspectDeclaration) }));
				const negativeParity = ledger.check(label + ": seeded compilers", () => validatePair(negativeTSC, negativeTSGO, seedRelative));
				ledger.check(label + ": seeded diagnostics", () => validateDiagnostics(negativeTSC, negativeTSGO, seedRelative));
				for (const [compiler, clean, negative] of [["tsc", adaptedTSC, negativeTSC], ["tsgo", adaptedTSGO, negativeTSGO]]) {
					ledger.check(label + ": " + compiler + " seeded coverage", () => {
						const expected = sortedUnique([...clean.files, seedRelative]);
						insist(JSON.stringify(negative.files) === JSON.stringify(expected),
							"Seed changed unrelated program coverage");
					});
				}
				reports.push({ project: label, configParity, compilerParity, negativeParity,
					arms: [
						summarize("original-tsc", originalTSC), summarize("adapted-tsc", adaptedTSC),
						summarize("adapted-tsgo", adaptedTSGO), summarize("negative-tsc", negativeTSC),
						summarize("negative-tsgo", negativeTSGO),
					] });
			} finally {
				remove(seed);
			}
		}
		console.log(JSON.stringify({ shadow: true, tsc: ts.version, tsgo: PIN, reports, checks: ledger.checks, failures: ledger.failures }, null, 2));
		ledger.finish();
		console.log("TypeScript parity shadow PASS (standard-library names match; activation not authorized)");
	} finally {
		for (const file of created) remove(file);
	}
}

if (process.argv[1] && import.meta.url === pathToFileURL(path.resolve(process.argv[1])).href) {
	try {
		main();
	} catch (error) {
		// No source text, raw compiler diagnostics or absolute user paths in
		// the receipt. A failure is an explicit HOLD, not an accepted shadow.
		console.error("TypeScript parity shadow HOLD:", error instanceof ParityError ? error.message : "unexpected I/O or compiler environment failure");
		process.exitCode = 1;
	}
}
