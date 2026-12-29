// @vitest-environment node
// Synthetic loopback fixtures only: these stub servers imitate a web:preview
// healthz endpoint, an impostor service, a tampered probe echo, and a redirect.
// They never contact a real daemon or any other local service.
import { spawn } from "node:child_process";
import { existsSync } from "node:fs";
import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import { tmpdir } from "node:os";
import type { AddressInfo } from "node:net";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import {
	assertSameOriginNavigation,
	parsePreviewUrl,
	verifyExternalPreviewIdentity,
} from "./web-capture.mjs";

const PREVIEW_HEALTH = (probe: string | null) =>
	JSON.stringify({ status: "ok", service: "agent-orchestrator-web-preview", ...(probe ? { probe } : {}) });

let echoServer: Server;
let impostorServer: Server;
let tamperedServer: Server;
let redirectServer: Server;

const scriptDir = path.dirname(fileURLToPath(import.meta.url));
const frontendDir = path.resolve(scriptDir, "..");

const listen = (handler: (req: IncomingMessage, res: ServerResponse) => void) =>
	new Promise<Server>((resolve) => {
		const server = createServer(handler);
		server.listen(0, "127.0.0.1", () => resolve(server));
	});

const portOf = (server: Server) => (server.address() as AddressInfo).port;

beforeAll(async () => {
	echoServer = await listen((req, res) => {
		const url = new URL(req.url ?? "/", "http://127.0.0.1");
		if (url.pathname === "/healthz") {
			res.writeHead(200, { "content-type": "application/json" });
			res.end(PREVIEW_HEALTH(url.searchParams.get("previewProbe")));
			return;
		}
		res.writeHead(404).end();
	});
	impostorServer = await listen((req, res) => {
		res.writeHead(200, { "content-type": "application/json" });
		res.end(JSON.stringify({ status: "ok", service: "some-other-local-tool" }));
	});
	tamperedServer = await listen((req, res) => {
		res.writeHead(200, { "content-type": "application/json" });
		res.end(PREVIEW_HEALTH("tampered-value"));
	});
	redirectServer = await listen((req, res) => {
		res.writeHead(302, { location: "http://127.0.0.1:1/" });
		res.end();
	});
});

afterAll(async () => {
	for (const server of [echoServer, impostorServer, tamperedServer, redirectServer]) {
		await new Promise((resolve) => server.close(resolve));
	}
});

describe("parsePreviewUrl", () => {
	it("refuses non-loopback targets", () => {
		expect(() => parsePreviewUrl("http://10.0.0.1:5173/")).toThrow(/loopback/);
		expect(() => parsePreviewUrl("http://localhost.evil.example:5173/")).toThrow(/loopback/);
	});

	it("refuses https and credential-bearing URLs", () => {
		expect(() => parsePreviewUrl("https://127.0.0.1:5173/")).toThrow(/http/);
		expect(() => parsePreviewUrl("http://user:pass@127.0.0.1:5173/")).toThrow(/credentials/);
	});
});

describe("verifyExternalPreviewIdentity", () => {
	it("refuses the installed app default daemon port 3001 before any network I/O", async () => {
		await expect(verifyExternalPreviewIdentity("http://127.0.0.1:3001")).rejects.toThrow(/3001/);
	});

	it("accepts a web:preview server that echoes the one-shot probe", async () => {
		await expect(verifyExternalPreviewIdentity(`http://127.0.0.1:${portOf(echoServer)}`)).resolves.toBe(true);
	});

	it("refuses an unknown loopback service that does not echo the probe", async () => {
		await expect(verifyExternalPreviewIdentity(`http://127.0.0.1:${portOf(impostorServer)}`)).rejects.toThrow(/did not echo/);
	});

	it("refuses a server that echoes a different probe value", async () => {
		await expect(verifyExternalPreviewIdentity(`http://127.0.0.1:${portOf(tamperedServer)}`)).rejects.toThrow(/did not echo/);
	});

	it("refuses redirecting health endpoints", async () => {
		await expect(verifyExternalPreviewIdentity(`http://127.0.0.1:${portOf(redirectServer)}`)).rejects.toThrow(/redirect/);
	});
});

describe("assertSameOriginNavigation", () => {
	const origin = "http://127.0.0.1:5173";

	it("accepts the preview origin including hash routes", () => {
		expect(() => assertSameOriginNavigation(`${origin}/#/projects/ao-demo`, origin)).not.toThrow();
	});

	it("refuses any other origin", () => {
		expect(() => assertSameOriginNavigation("http://127.0.0.1:9999/#/projects/ao-demo", origin)).toThrow(/cross-origin/);
		expect(() => assertSameOriginNavigation("about:blank", origin)).toThrow(/cross-origin/);
	});
});

// Integration: the real capture CLI against an owned synthetic stub whose
// navigation target 302-redirects to an "inert" stub that counts requests.
// The inert target must never be contacted: the navigation-time route guard
// aborts the cross-origin follow before the browser performs it. Skipped when
// no Playwright Chromium is installed (e.g. QA environments without browsers).
describe("navigation redirect guard (integration)", () => {
	const itWithChromium = existsSync(path.join(frontendDir, "node_modules/playwright")) ? it : it.skip;

	itWithChromium("refuses cross-origin navigation redirects and never contacts the target", { timeout: 120_000 }, async () => {
		let inertHits = 0;
		const inertServer = await listen((req, res) => {
			inertHits += 1;
			res.writeHead(404).end();
		});
		const redirectNavServer = await listen((req, res) => {
			const url = new URL(req.url ?? "/", "http://127.0.0.1");
			if (url.pathname === "/healthz") {
				res.writeHead(200, { "content-type": "application/json" });
				res.end(PREVIEW_HEALTH(url.searchParams.get("previewProbe")));
				return;
			}
			res.writeHead(302, { location: `http://127.0.0.1:${portOf(inertServer)}/inert` });
			res.end();
		});
		const outPath = path.join(tmpdir(), `web-capture-guard-${Date.now()}.png`);
		try {
			const child = spawn(
				process.execPath,
				[
					path.join(scriptDir, "web-capture.mjs"),
					"--url",
					`http://127.0.0.1:${portOf(redirectNavServer)}`,
					"--route",
					"/",
					"--out",
					outPath,
				],
				{ stdio: ["ignore", "pipe", "pipe"], detached: true },
			);
			let output = "";
			child.stdout.on("data", (chunk) => {
				output += String(chunk);
			});
			child.stderr.on("data", (chunk) => {
				output += String(chunk);
			});
			const exitCode = await new Promise<number>((resolve, reject) => {
				const guard = setTimeout(() => {
					try {
						process.kill(-child.pid!, "SIGKILL");
					} catch {}
					reject(new Error(`capture did not exit within 90s; output so far: ${output}`));
				}, 90_000);
				child.on("exit", (code) => {
					clearTimeout(guard);
					resolve(code ?? -1);
				});
			});
			expect(output).toMatch(/Refusing --url/);
			expect(exitCode).toBe(1);
			expect(inertHits).toBe(0);
			expect(existsSync(outPath)).toBe(false);
		} finally {
			for (const server of [inertServer, redirectNavServer]) {
				await new Promise((resolve) => server.close(resolve));
			}
		}
	});
});
