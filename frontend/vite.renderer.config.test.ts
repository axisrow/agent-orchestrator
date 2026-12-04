// @vitest-environment node
import { describe, expect, it } from "vitest";
import { contentSecurityPolicy } from "./vite.renderer.config";

describe("packaged renderer CSP", () => {
	it.each(["build", "serve"] as const)("allows media only from the app and loopback preview origins in %s", (mode) => {
		expect(contentSecurityPolicy(mode).split("; ").filter((directive) => directive.startsWith("media-src")))
			.toEqual(["media-src 'self' http://127.0.0.1:* http://*.localhost:*"]);
	});

	it("frames agent renders from the loopback daemon and nothing else", () => {
		const frameSrc = contentSecurityPolicy("build")
			.split("; ")
			.filter((directive) => directive.startsWith("frame-src"));
		expect(frameSrc).toEqual(["frame-src 'self' http://127.0.0.1:* http://*.localhost:*"]);
	});
});

// dev:web and the e2e suite once proxied to the installed app's daemon on
// 127.0.0.1:3001 by default and read the user's real data (#9600).
describe("dev server daemon proxy", () => {
	afterEach(() => {
		vi.unstubAllEnvs();
		vi.resetModules();
	});

	type ServerConfig = { server?: { proxy?: Record<string, { target?: string; ws?: boolean }> }; plugins?: unknown[] };
	// The static import above already evaluated the config; re-read it with this test's env.
	const loadConfig = async () => {
		vi.resetModules();
		return (await import("./vite.renderer.config")).default as ServerConfig;
	};
	const pluginNames = (config: ServerConfig) =>
		(config.plugins ?? []).flat(Infinity).map((plugin) => (plugin as { name?: string } | null)?.name);

	it("proxies nowhere without AO_DEV_API_TARGET", async () => {
		vi.stubEnv("AO_DEV_API_TARGET", undefined as unknown as string);
		const config = await loadConfig();
		expect(config.server?.proxy).toEqual({});
		expect(JSON.stringify(config.server)).not.toContain("3001");
		expect(pluginNames(config)).toContain("ao-dev-api-without-target");
	});

	it("proxies /api and /mux to AO_DEV_API_TARGET", async () => {
		vi.stubEnv("AO_DEV_API_TARGET", "http://127.0.0.1:3999");
		const config = await loadConfig();
		expect(config.server?.proxy?.["/api"]?.target).toBe("http://127.0.0.1:3999");
		expect(config.server?.proxy?.["/mux"]).toMatchObject({ target: "http://127.0.0.1:3999", ws: true });
		expect(pluginNames(config)).not.toContain("ao-dev-api-without-target");
	});
});
