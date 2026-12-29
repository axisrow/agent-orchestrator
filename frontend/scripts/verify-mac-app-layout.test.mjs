import { afterEach, describe, expect, it } from "vitest";
import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, renameSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import asar from "@electron/asar";

const DIR = dirname(fileURLToPath(import.meta.url));
const LAYOUT = join(DIR, "verify-mac-app-layout.sh");
const ARTIFACT = join(DIR, "verify-mac-artifact.sh");
const APP_NAME = "Agent Orchestrator";
const HELPERS = [" Helper", " Helper (Renderer)", " Helper (GPU)", " Helper (Plugin)"];
let dir;

afterEach(() => {
	if (dir) rmSync(dir, { recursive: true, force: true });
	dir = undefined;
});

function executable(path, commands = "exit 0") {
	mkdirSync(dirname(path), { recursive: true });
	writeFileSync(path, `#!/usr/bin/env bash\n${commands}\n`);
	chmodSync(path, 0o755);
}

function plist(path, contents) {
	mkdirSync(dirname(path), { recursive: true });
	writeFileSync(path, `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>${contents}</dict></plist>`);
}

async function fixture() {
	dir = mkdtempSync(join(tmpdir(), "mac-app-layout-"));
	// The folder can be renamed, but Electron still expects the original
	// internal bundle name and each corresponding helper application's name.
	const app = join(dir, "SuperAO Preview arbitrary.app");
	const contents = join(app, "Contents");
	const source = join(dir, "source");
	const archive = join(contents, "Resources", "app.asar");
	mkdirSync(source);
	mkdirSync(dirname(archive), { recursive: true });
	writeFileSync(join(source, "index.js"), "console.log('first package');");
	await asar.createPackage(source, archive);
	// Use Electron Packager's actual ASAR library, rather than a made-up
	// archive fixture or a hash of the whole file.
	const hash = createHash("sha256").update(asar.getRawHeader(archive).headerString).digest("hex");
	const info = join(contents, "Info.plist");
	plist(info, `<key>CFBundleName</key><string>${APP_NAME}</string>
<key>CFBundleDisplayName</key><string>SuperAO Preview</string>
<key>ElectronAsarIntegrity</key><dict><key>Resources/app.asar</key><dict>
<key>algorithm</key><string>SHA256</string><key>hash</key><string>${hash}</string></dict></dict>`);
	const helper = (suffix) => join(contents, "Frameworks", `${APP_NAME}${suffix}.app`);
	for (const suffix of HELPERS) {
		const helperName = APP_NAME + suffix;
		plist(join(helper(suffix), "Contents", "Info.plist"),
			`<key>CFBundleExecutable</key><string>${helperName}</string>`);
		executable(join(helper(suffix), "Contents", "MacOS", helperName));
	}
	return { app, archive, source, info, hash, helper };
}

function run(script, app, env = {}, args = []) {
	return spawnSync("bash", [script, app, ...args], { encoding: "utf8", env: { ...process.env, ...env } });
}

describe("macOS packaging gate wiring", () => {
	it("checks app layout in both Forge postPackage and the signed-artifact path before executing bundled code", () => {
		const forge = readFileSync(join(DIR, "..", "forge.config.ts"), "utf8");
		const artifact = readFileSync(ARTIFACT, "utf8");
		const hook = forge.slice(forge.indexOf("postPackage:"));
		expect(hook).toContain('spawnSync("bash", [path.resolve("scripts/verify-mac-app-layout.sh"), bundlePath, ...(qaPreview ? ["--qa-preview"] : [])]');
		expect(hook.indexOf("macOS app layout verification failed")).toBeLessThan(hook.indexOf("spawnSync(binary"));
		expect(artifact).toContain('run_check "Electron bundle layout"');
		expect(artifact.indexOf('run_check "Electron bundle layout"')).toBeLessThan(
			artifact.indexOf('run_check "ACP Node JavaScript execution"'));
		expect(artifact).toContain('if [[ $failed -eq 0 && "$ARTIFACT" != *.dmg ]]');
	});
});

// Real native plutil, ASAR bytes and file layout. Portable runners still
// enforce wiring above; the native preflight runs on every macOS package.
describe.skipIf(process.platform !== "darwin")("native macOS Electron package layout", () => {
	it("accepts a real ASAR header and all four correctly named executable helpers", async () => {
		const { app } = await fixture();
		expect(run(LAYOUT, app)).toMatchObject({ status: 0, stdout: expect.stringContaining("OK") });
	});

	it("requires an isolated bundle identity and empty URL protocols for a QA package", async () => {
		const { app, info } = await fixture();
		expect(run(LAYOUT, app, {}, ["--qa-preview"])).toMatchObject({ status: 1, stderr: expect.stringContaining("identifier is not isolated") });
		const original = readFileSync(info, "utf8");
		const setMetadata = (bundleId, protocols) => writeFileSync(info, original.replace(
			"</dict></plist>", `<key>CFBundleIdentifier</key><string>${bundleId}</string><key>CFBundleURLTypes</key>${protocols}</dict></plist>`));
		setMetadata("dev.agent-orchestrator.qa-preview", "<array><dict><key>CFBundleURLSchemes</key><array><string>ao-app</string></array></dict></array>");
		expect(run(LAYOUT, app)).toMatchObject({ status: 1, stderr: expect.stringContaining("must not declare URL protocols") });
		setMetadata("dev.agent-orchestrator.qa-preview", "<array/>");
		expect(run(LAYOUT, app, {}, ["--qa-preview"])).toMatchObject({ status: 0 });
	});

	it.each(HELPERS)("rejects an absent helper%s", async (suffix) => {
		const { app, helper } = await fixture();
		rmSync(helper(suffix), { recursive: true });
		expect(run(LAYOUT, app)).toMatchObject({ status: 1, stderr: expect.stringContaining("missing Electron helper") });
	});

	it("rejects a helper renamed along with the preview app", async () => {
		const { app, helper } = await fixture();
		renameSync(helper(" Helper"), join(dirname(helper(" Helper")), "SuperAO Preview Helper.app"));
		expect(run(LAYOUT, app)).toMatchObject({ status: 1, stderr: expect.stringContaining("missing Electron helper") });
	});

	it("rejects changing the internal bundle name without rebuilding the helpers", async () => {
		const { app, info } = await fixture();
		plist(info, "<key>CFBundleName</key><string>SuperAO Preview</string>");
		expect(run(LAYOUT, app)).toMatchObject({ status: 1, stderr: expect.stringContaining("missing Electron helper: SuperAO Preview Helper.app") });
	});

	it("rejects mismatched helper executable metadata and missing executable", async () => {
		const { app, helper } = await fixture();
		const info = join(helper(" Helper"), "Contents", "Info.plist");
		plist(info, "<key>CFBundleExecutable</key><string>Wrong Helper</string>");
		expect(run(LAYOUT, app)).toMatchObject({ status: 1, stderr: expect.stringContaining("misnamed Electron helper") });
		plist(info, `<key>CFBundleExecutable</key><string>${APP_NAME} Helper</string>`);
		chmodSync(join(helper(" Helper"), "Contents", "MacOS", `${APP_NAME} Helper`), 0o644);
		expect(run(LAYOUT, app)).toMatchObject({ status: 1, stderr: expect.stringContaining("non-executable Electron helper") });
	});

	it("rejects a repacked ASAR with the original plist header hash", async () => {
		const { app, archive, source, info, hash } = await fixture();
		const originalInfo = readFileSync(info);
		writeFileSync(join(source, "new.js"), "console.log('repacked');");
		await asar.createPackage(source, archive);
		const newHash = createHash("sha256").update(asar.getRawHeader(archive).headerString).digest("hex");
		expect(newHash).not.toBe(hash);
		expect(run(LAYOUT, app)).toMatchObject({ status: 1, stderr: expect.stringContaining("ASAR header integrity mismatch") });
		expect(readFileSync(info)).toEqual(originalInfo);
	});

	it("rejects missing ASAR integrity metadata and truncated headers", async () => {
		const { app, archive, info, hash } = await fixture();
		plist(info, `<key>CFBundleName</key><string>${APP_NAME}</string>`);
		expect(run(LAYOUT, app)).toMatchObject({ status: 1, stderr: expect.stringContaining("missing ASAR integrity algorithm") });
		plist(info, `<key>CFBundleName</key><string>${APP_NAME}</string>
<key>CFBundleDisplayName</key><string>SuperAO Preview</string>
<key>ElectronAsarIntegrity</key><dict><key>Resources/app.asar</key><dict>
<key>algorithm</key><string>SHA256</string><key>hash</key><string>${hash}</string></dict></dict>`);
		writeFileSync(archive, Buffer.alloc(8));
		expect(run(LAYOUT, app)).toMatchObject({ status: 1, stderr: expect.stringContaining("truncated ASAR header") });
	});

	it.each(["valid", "missing helper", "stale hash"])("the canonical artifact verifier gates nested execution (%s)", async (variant) => {
		const { app, archive, helper, source } = await fixture();
		if (variant === "missing helper") rmSync(helper(" Helper"), { recursive: true });
		if (variant === "stale hash") {
			writeFileSync(join(source, "new.js"), "console.log('repacked');");
			await asar.createPackage(source, archive);
		}
		const mockBin = join(dir, "mock-trust");
		const sentinel = join(dir, "node-executed");
		mkdirSync(mockBin);
		// Do not pretend to test Apple trust with synthetic fixtures: only
		// control-flow is mocked. Native plutil still parses every layout plist.
		for (const tool of ["codesign", "spctl", "xcrun", "ditto"]) executable(join(mockBin, tool));
		executable(join(mockBin, "lipo"), "echo arm64");
		executable(join(mockBin, "plutil"),
			'if [[ "$1" == "-p" ]]; then echo \'"com.apple.security.cs.allow-jit" => true\'; else exec /usr/bin/plutil "$@"; fi');
		const node = join(app, "Contents", "Resources", "acp-runtime", "node", "bin", "node");
		executable(node, 'echo executed > "$LAYOUT_NODE_SENTINEL"');
		const result = run(ARTIFACT, app, { PATH: `${mockBin}:${process.env.PATH}`, LAYOUT_NODE_SENTINEL: sentinel });
		expect(result.status).toBe(variant === "valid" ? 0 : 1);
		expect(existsSync(sentinel)).toBe(variant === "valid");
		if (variant !== "valid") expect(result.stderr).toContain("Electron bundle layout failed");
	});
});
