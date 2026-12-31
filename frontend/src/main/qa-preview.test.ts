import { afterEach, describe, expect, it, vi } from "vitest";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { isQaPreviewBuild, qaPreviewHomeIsolated, QA_PREVIEW_PORT } from "./qa-preview";
import { DEFAULT_DAEMON_PORT } from "../shared/daemon-attach";

afterEach(() => vi.unstubAllGlobals());

describe("local QA Preview runtime", () => {
	it("requires the baked build flag and ignores a runtime env flag", () => {
		expect(isQaPreviewBuild()).toBe(false);
		vi.stubEnv("AO_QA_PREVIEW", "1");
		try {
			expect(isQaPreviewBuild()).toBe(false);
			vi.stubGlobal("__AO_QA_PREVIEW__", true);
			expect(isQaPreviewBuild()).toBe(true);
		} finally { vi.unstubAllEnvs(); }
	});

	it("rejects regular HOME, missing opt-in, inherited home paths and symlink aliases", () => {
		const root = mkdtempSync(join(tmpdir(), "ao-qa-preview-test-"));
		try {
			const account = join(root, "account");
			const qa = join(root, "qa");
			const nested = join(account, "nested");
			mkdirSync(nested, { recursive: true });
			mkdirSync(qa);
			const alias = join(root, "alias");
			symlinkSync(account, alias);
			expect(qaPreviewHomeIsolated(qa, account, qa)).toBe(true);
			expect(qaPreviewHomeIsolated(account, account, account)).toBe(false);
			expect(qaPreviewHomeIsolated(qa, account, undefined)).toBe(false);
			expect(qaPreviewHomeIsolated(account, account, qa)).toBe(false);
			expect(qaPreviewHomeIsolated(nested, account, nested)).toBe(false);
			expect(qaPreviewHomeIsolated(root, account, root)).toBe(false);
			expect(qaPreviewHomeIsolated(alias, account, alias)).toBe(false);
		} finally { rmSync(root, { recursive: true, force: true }); }
	});
	it("keeps QA daemon ownership and application relocation gated in the real main entry point", () => {
		expect(QA_PREVIEW_PORT).not.toBe(DEFAULT_DAEMON_PORT);
		const main = readFileSync(join(dirname(fileURLToPath(import.meta.url)), "../main.ts"), "utf8");
		expect(main).toContain('process.env.AO_PORT = String(QA_PREVIEW_PORT)');
		expect(main).toContain('const qaSshOnly = qaPreview && process.argv.includes("--ssh-only")');
		expect(main).toMatch(/async function refreshGitHubOwners\([^\n]*\n\s*if \(qaSshOnly\) return \[\]/);
		expect(main).toContain('process.env.AO_DATA_DIR = path.join(superRoot, "data")');
		expect(main).toContain('process.env.AO_RUN_FILE = path.join(superRoot, "running.json")');
		expect(main).toContain('if (qaPreview && !daemonProcess) return daemonStatus');
		expect(main).toMatch(/if \(existing\) \{\s+if \(qaPreview\) \{[\s\S]*?return daemonStatus;\s+\}\s+if \(autoRestartIntent\)/);
		expect(main).toMatch(/if \(directDaemon\) \{\s+if \(qaPreview\) \{[\s\S]*?return daemonStatus;\s+\}\s+if \(autoRestartIntent\)/);
		expect(main).toContain('const holder = qaPreview || autoRestartIntent ? { pid: null');
		expect(main).toContain('if (!qaPreview && process.platform === "darwin" && app.isPackaged)');
		expect(main).toMatch(/async function handleCloudDeepLinkAndFocus\(url: string\): Promise<void> \{\s+if \(qaPreview\) return;/);
	});

});
