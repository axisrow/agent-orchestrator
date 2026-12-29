import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { mkdtempSync, mkdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { MachOParseError } from "./makers/macho-archs";
import MakerNSIS from "./makers/maker-nsis";
import appPackage from "./package.json";

// postMake's dmg branch only needs to prove it calls the right
// maker-dmg functions with the right gates; the functions' own behavior
// (sealDmg's credential matrix, verifyDmg's script invocation) is
// covered by makers/maker-dmg.test.ts. Mocking the whole module keeps this
// suite from spawning codesign/xcrun/bash indirectly through the real chain.
// vi.mock's factory is hoisted above the rest of the file (including plain
// const declarations), so the mock fns themselves must go through vi.hoisted.
const { sealDmg, verifyDmg } = vi.hoisted(() => ({
	sealDmg: vi.fn<(path: string) => Promise<boolean>>(),
	verifyDmg: vi.fn<(path: string) => Promise<void>>(async () => undefined),
}));
vi.mock("./makers/maker-dmg", async (importOriginal) => {
	const actual = await importOriginal<typeof import("./makers/maker-dmg")>();
	return { ...actual, sealDmg, verifyDmg };
});

import config, { extraResourcesForPlatform, labelMacBundle, macSignOptionsForFile, WINDOWS_DISPLAY_NAME } from "./forge.config";

// Minimal synthetic Mach-O headers (thin little-endian + fat big-endian), the
// two on-disk layouts the signing selector must tell apart. Full parser
// coverage lives in makers/macho-archs.test.ts; here the fixtures exist so the
// per-file signing decision is exercised against real file bytes.
const CPU_TYPE_X86_64 = 0x01000007;
const CPU_TYPE_ARM64 = 0x0100000c;

function thinMachO(cputype: number): Buffer {
	const buffer = Buffer.alloc(16);
	buffer.writeUInt32LE(0xfeedfacf, 0);
	buffer.writeUInt32LE(cputype, 4);
	return buffer;
}

function fatMachO(entries: number[]): Buffer {
	const buffer = Buffer.alloc(8 + entries.length * 20);
	buffer.writeUInt32BE(0xcafebabe, 0);
	buffer.writeUInt32BE(entries.length, 4);
	entries.forEach((cputype, index) => {
		buffer.writeUInt32BE(cputype, 8 + index * 20);
	});
	return buffer;
}

function withHostArch<T>(arch: string, run: () => T): T {
	const descriptor = Object.getOwnPropertyDescriptor(process, "arch");
	Object.defineProperty(process, "arch", { get: () => arch, configurable: true });
	try {
		return run();
	} finally {
		if (descriptor) Object.defineProperty(process, "arch", descriptor);
	}
}

let fixtureDir: string;

// The nested Node must sit at the real bundle path shape: the endsWith gate
// and the content selector are two halves of one decision.
function acpNodeWith(contents: Buffer): string {
	const binDir = join(
		fixtureDir,
		"Agent Orchestrator.app",
		"Contents",
		"Resources",
		"acp-runtime",
		"node",
		"bin",
	);
	mkdirSync(binDir, { recursive: true });
	writeFileSync(join(binDir, "node"), contents);
	return join(binDir, "node");
}

beforeEach(() => {
	fixtureDir = mkdtempSync(join(tmpdir(), "forge-signing-"));
});

afterEach(() => {
	rmSync(fixtureDir, { recursive: true, force: true });
});

describe("native runtime resources", () => {
	it("bundles the wake coordinator only on macOS", () => {
		expect(extraResourcesForPlatform("darwin")).toContain("wake-helper");
		expect(extraResourcesForPlatform("linux")).not.toContain("wake-helper");
		expect(extraResourcesForPlatform("win32")).not.toContain("wake-helper");
	});

	it.each(["darwin", "linux"] as const)("bundles tmux on %s", (platform) => {
		expect(extraResourcesForPlatform(platform)).toContain("tmux");
	});

	it("does not bundle tmux on Windows", () => {
		expect(extraResourcesForPlatform("win32")).not.toContain("tmux");
	});

	it.skipIf(process.platform !== "darwin")("rejects a broken Electron bundle in postPackage before running any bundled command", async () => {
		const contents = join(fixtureDir, "Preview.app", "Contents");
		mkdirSync(contents, { recursive: true });
		writeFileSync(join(contents, "Info.plist"), '<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>CFBundleName</key><string>Agent Orchestrator</string></dict></plist>');
		await expect(config.hooks?.postPackage?.({} as never, {
			platform: "darwin",
			arch: "arm64",
			outputPaths: [fixtureDir],
		})).rejects.toThrow("packaged macOS app layout verification failed");
	});
});

type MacSignOptions = {
	identity?: string;
	optionsForFile?: typeof macSignOptionsForFile;
};

async function loadMacSignOptions(env: {
	APPLE_SIGNING_IDENTITY?: string;
	CSC_LINK?: string;
}): Promise<MacSignOptions | undefined> {
	vi.stubEnv("APPLE_SIGNING_IDENTITY", env.APPLE_SIGNING_IDENTITY ?? "");
	vi.stubEnv("CSC_LINK", env.CSC_LINK ?? "");
	// The #4501 fail-closed guard rejects signing credentials without
	// notarization at config load, so the signed cases stub a complete pair.
	vi.stubEnv(
		"AO_NOTARY_PROFILE",
		env.APPLE_SIGNING_IDENTITY || env.CSC_LINK ? "ao-notary" : "",
	);
	vi.resetModules();
	const { default: envConfig } = await import("./forge.config");
	return envConfig.packagerConfig?.osxSign as MacSignOptions | undefined;
}

afterEach(() => {
	vi.unstubAllEnvs();
	vi.resetModules();
	sealDmg.mockReset();
	verifyDmg.mockReset().mockImplementation(async () => undefined);
});

describe("opt-in local QA Preview package identity", () => {
	it("keeps the normal bundle identity, ao-app protocol and non-preview main flag", async () => {
		expect(config.packagerConfig?.appBundleId).toBe("dev.agent-orchestrator.desktop");
		expect(config.packagerConfig?.protocols?.[0]?.schemes).toEqual(["ao-app"]);
		vi.stubEnv("AO_QA_PREVIEW", "");
		vi.resetModules();
		const { default: vite } = await import("./vite.main.config");
		expect(vite).toMatchObject({ define: { __AO_QA_PREVIEW__: "false" } });
	});

	it("uses a distinct bundle and no registered protocols, with a matching baked main-process flag", async () => {
		vi.stubEnv("AO_QA_PREVIEW", "1");
		vi.resetModules();
		const { default: preview } = await import("./forge.config");
		expect(preview.packagerConfig?.name).toBe("SuperAO QA Preview");
		expect(preview.packagerConfig?.appBundleId).toBe("dev.agent-orchestrator.qa-preview");
		expect(preview.packagerConfig?.protocols).toEqual([]);
		expect(preview.packagerConfig?.extendInfo).toMatchObject({ CFBundleURLTypes: [] });
		await expect(preview.hooks?.preMake?.({} as never)).rejects.toThrow("QA Preview cannot make or publish");
		const { default: vite } = await import("./vite.main.config");
		expect(vite).toMatchObject({ define: { __AO_QA_PREVIEW__: "true" } });
	});
});

describe("macOS signing", () => {
	const NODE_ENTITLEMENTS = [
		"com.apple.security.cs.allow-jit",
		"com.apple.security.cs.allow-unsigned-executable-memory",
	];

	it("allows the bundled Node runtime to execute V8 JIT code on Intel Macs", () => {
		expect(macSignOptionsForFile(acpNodeWith(thinMachO(CPU_TYPE_X86_64)))).toEqual({
			entitlements: NODE_ENTITLEMENTS,
		});
	});

	it("keeps the override for a universal binary carrying an x86_64 slice", () => {
		expect(macSignOptionsForFile(acpNodeWith(fatMachO([CPU_TYPE_X86_64, CPU_TYPE_ARM64])))).toEqual({
			entitlements: NODE_ENTITLEMENTS,
		});
	});

	it("keeps electron-osx-sign defaults for every other bundle file", () => {
		const foreign = join(fixtureDir, "elsewhere", "agent-orchestrator");
		mkdirSync(join(fixtureDir, "elsewhere"), { recursive: true });
		writeFileSync(foreign, thinMachO(CPU_TYPE_X86_64));
		expect(macSignOptionsForFile(foreign)).toEqual({});
	});

	it("keeps the narrower default JIT entitlement when the binary has no x86_64 slice", () => {
		expect(macSignOptionsForFile(acpNodeWith(thinMachO(CPU_TYPE_ARM64)))).toEqual({});
		expect(macSignOptionsForFile(acpNodeWith(fatMachO([CPU_TYPE_ARM64])))).toEqual({});
	});

	it("fails the signing pass when the file cannot be parsed", () => {
		expect(() => macSignOptionsForFile(acpNodeWith(Buffer.from("garbage header")))).toThrow(
			MachOParseError,
		);
		expect(() =>
			macSignOptionsForFile(acpNodeWith(Buffer.from([0xcf, 0xfa, 0xed, 0xfe]))),
		).toThrow(MachOParseError);
	});

	it("never consults the host architecture", () => {
		const acpNode = acpNodeWith(thinMachO(CPU_TYPE_ARM64));
		const fromX64Host = withHostArch("x64", () => macSignOptionsForFile(acpNode));
		const fromArm64Host = withHostArch("arm64", () => macSignOptionsForFile(acpNode));
		const fromAbsurdHost = withHostArch("ppc64", () => macSignOptionsForFile(acpNode));
		expect(fromX64Host).toEqual({});
		expect(fromArm64Host).toEqual({});
		expect(fromAbsurdHost).toEqual({});
	});

	it.each([
		{
			name: "an explicit signing identity",
			env: { APPLE_SIGNING_IDENTITY: "Developer ID Application: AO (TEAMID)" },
			identity: "Developer ID Application: AO (TEAMID)",
		},
		{
			name: "a CSC_LINK certificate",
			env: { CSC_LINK: "base64-certificate" },
			identity: undefined,
		},
	])("wires the per-file override when signing with $name", async ({ env, identity }) => {
		const signOptions = await loadMacSignOptions(env);

		expect(signOptions?.identity).toBe(identity);
		// The #3879 Intel ACP Node crash: this callback must survive any
		// rework of the signing options (the fail-closed #4501 port spreads
		// macPackagerSecurity's options under it for exactly this reason).
		expect(signOptions?.optionsForFile).toEqual(expect.any(Function));
		// osx-sign 1.3.3 consumes only optionsForFile output over its
		// built-in per-file defaults; nothing else may sneak in as dead
		// config pretending to be a signing policy.
		expect(Object.keys(signOptions ?? {})).toEqual(
			expect.arrayContaining(["optionsForFile"]),
		);
	});

	it("leaves unsigned local packages unsigned", async () => {
		await expect(loadMacSignOptions({})).resolves.toBeUndefined();
	});
});

describe("postMake artifact verification", () => {
	// #3879: a valid outer seal did not prove the bundled Intel ACP Node could
	// actually run JavaScript. These cases prove the dmg branch runs the
	// sealDmg/verifyDmg path and never touches non-darwin artifacts.
	function darwinResult(artifacts: string[]) {
		return [{ artifacts, packageJSON: {}, platform: "darwin" as const, arch: "x64" as const }];
	}

	it("still seals and verifies the dmg through the existing sealDmg/verifyDmg path", async () => {
		sealDmg.mockResolvedValue(true);
		const makeResults = darwinResult(["/out/make/app.dmg"]);

		await config.hooks?.postMake?.({} as never, makeResults);

		expect(sealDmg).toHaveBeenCalledWith("/out/make/app.dmg");
		expect(verifyDmg).toHaveBeenCalledWith("/out/make/app.dmg");
	});

	it("never verifies non-darwin artifacts", async () => {
		const makeResults = [
			{
				artifacts: ["/out/make/agent-orchestrator.exe"],
				packageJSON: {},
				platform: "win32" as const,
				arch: "x64" as const,
			},
		];

		await config.hooks?.postMake?.({} as never, makeResults);

		expect(sealDmg).not.toHaveBeenCalled();
		expect(verifyDmg).not.toHaveBeenCalled();
	});
});

describe("Windows app labels", () => {
	it("matches the installer display name without renaming the executable or bundle", async () => {
		expect(WINDOWS_DISPLAY_NAME).toBe("Orchestrator.inc");
		expect(appPackage.author).toBe(WINDOWS_DISPLAY_NAME);
		expect(config.packagerConfig?.win32metadata).toEqual({
			FileDescription: WINDOWS_DISPLAY_NAME,
			InternalName: WINDOWS_DISPLAY_NAME,
			ProductName: WINDOWS_DISPLAY_NAME,
		});
		const windowsInstaller = config.makers?.find((maker) => maker instanceof MakerNSIS);
		await windowsInstaller?.prepareConfig("x64");
		expect(windowsInstaller?.config.productName).toBe(WINDOWS_DISPLAY_NAME);
		expect(windowsInstaller?.config.appId).toBe("dev.agent-orchestrator.desktop");
		expect(appPackage.name).toBe("agent-orchestrator");
		expect(appPackage.productName).toBe("Orchestrator");
		expect(config.packagerConfig?.executableName).toBe("agent-orchestrator");
		expect(config.packagerConfig?.name).toBe("Agent Orchestrator");
		expect(config.packagerConfig?.appBundleId).toBe("dev.agent-orchestrator.desktop");
	});
});

describe("Linux package maintainer", () => {
	it("uses the publisher label from package metadata", () => {
		const makers = config.makers as Array<{
			name?: string;
			config?: { options?: { maintainer?: string } };
		}>;
		const deb = makers.find((maker) => maker.name === "@electron-forge/maker-deb");
		expect(deb?.config?.options?.maintainer).toBe(appPackage.author);
	});
});

describe("packaged authentication callback registration", () => {
	it("declares ao-app in the macOS bundle and Linux package metadata", () => {
		expect(config.packagerConfig?.protocols).toEqual([
			{
				name: "Orchestrator authentication callback",
				schemes: ["ao-app"],
			},
		]);

		const makers = config.makers as Array<{
			name?: string;
			config?: { options?: { mimeType?: string[] } };
		}>;
		for (const name of [
			"@electron-forge/maker-deb",
			"@electron-forge/maker-rpm",
		]) {
			const maker = makers.find((candidate) => candidate.name === name);
			expect(maker?.config?.options?.mimeType).toEqual([
				"x-scheme-handler/ao-app",
			]);
		}
	});
});

describe("packaged native dependencies", () => {
	it("keeps the SQLite runtime available to the Vite main bundle", () => {
		const ignore = config.packagerConfig?.ignore;
		expect(ignore).toBeTypeOf("function");
		if (typeof ignore !== "function") return;

		expect(ignore("/.vite/build/main.js")).toBe(false);
		expect(ignore("/node_modules")).toBe(false);
		expect(ignore("/node_modules/better-sqlite3/build/Release/better_sqlite3.node")).toBe(false);
		expect(ignore("/node_modules/bindings/bindings.js")).toBe(false);
		expect(ignore("/node_modules/file-uri-to-path/index.js")).toBe(false);
		expect(ignore("/node_modules/react/index.js")).toBe(true);
		expect(ignore("/src/main.ts")).toBe(true);
		expect(config.hooks?.prePackage).toBeTypeOf("function");
	});
});

describe("macOS bundle display label", () => {
	let buildPath: string;
	beforeEach(() => {
		buildPath = mkdtempSync(join(tmpdir(), "ao-label-"));
	});
	afterEach(() => rmSync(buildPath, { recursive: true, force: true }));

	it("labels the bundle the packager builds and copies the label into every lproj", () => {
		const packagerName = config.packagerConfig?.name;
		expect(packagerName).toBeTypeOf("string");
		const resources = join(buildPath, `${packagerName}.app`, "Contents", "Resources");
		for (const locale of ["en", "fr", "zh_CN"]) mkdirSync(join(resources, `${locale}.lproj`), { recursive: true });
		writeFileSync(join(resources, "en.lproj", "InfoPlist.strings"), 'CFBundleDisplayName = "Orchestrator";\n');
		writeFileSync(join(resources, "fr.lproj", "InfoPlist.strings"), "stale");

		const setDisplayName = vi.fn();
		labelMacBundle(buildPath, setDisplayName);

		expect(setDisplayName).toHaveBeenCalledWith(
			join(buildPath, `${packagerName}.app`, "Contents", "Info.plist"),
			packagerName,
		);
		for (const locale of ["en", "fr", "zh_CN"]) {
			expect(readFileSync(join(resources, `${locale}.lproj`, "InfoPlist.strings"), "utf8")).toBe(
				'CFBundleDisplayName = "Orchestrator";\n',
			);
		}
	});

	it("fails when the packaged bundle is missing instead of silently skipping the label", () => {
		expect(() => labelMacBundle(buildPath, vi.fn())).toThrow();
	});
});
