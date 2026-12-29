// @vitest-environment node
// Synthetic loopback fixtures only: these stub servers imitate a web:preview
// healthz endpoint, an impostor service, a tampered probe echo, and a redirect.
// They never contact a real daemon or any other local service.
import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { parsePreviewUrl, verifyExternalPreviewIdentity } from "./web-capture.mjs";

const PREVIEW_HEALTH = (probe: string | null) =>
	JSON.stringify({ status: "ok", service: "agent-orchestrator-web-preview", ...(probe ? { probe } : {}) });

let echoServer: Server;
let impostorServer: Server;
let tamperedServer: Server;
let redirectServer: Server;

const listen = (handler: (req: import("node:http").IncomingMessage, res: import("node:http").ServerResponse) => void) =>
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
