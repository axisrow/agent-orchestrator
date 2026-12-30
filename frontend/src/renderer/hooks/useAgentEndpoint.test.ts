import { afterEach, expect, it, vi } from "vitest";
import { setApiBaseUrl } from "../lib/api-client";
import { requestEndpoint } from "./useAgentEndpoint";

afterEach(() => {
	setApiBaseUrl(null);
	vi.unstubAllGlobals();
});

it("checks loopback identity before a write and refuses a retargeted request", async () => {
	setApiBaseUrl("http://127.0.0.1:3210");
	const request = { action: "save" as const, body: { baseUrl: "https://fixture.invalid", authStyle: "bearer" as const, apiKey: "marker", models: ["one"], model: "one" } };
	const fetcher = vi.fn(async (input: Request) => {
		if (input.method === "GET") return Response.json({ hostId: "actual", apiVersion: 1 });
		expect(input.headers.get("X-AO-Expected-Host-ID")).toBe("actual");
		expect(input.redirect).toBe("error");
		return Response.json({ hostId: "actual", agentId: "claude-code", endpoint: { configured: true } });
	});
	vi.stubGlobal("fetch", fetcher);
	expect(await requestEndpoint(undefined, request, "other")).toBeNull();
	expect(fetcher.mock.calls.map(([r]) => r.method)).toEqual(["GET"]);
	expect(await requestEndpoint(undefined, request, "actual")).toHaveProperty("endpoint.configured", true);
	expect(fetcher.mock.calls.map(([r]) => r.method)).toEqual(["GET", "GET", "PUT"]);
	setApiBaseUrl("http://other.invalid:3210");
	expect(await requestEndpoint(undefined, request, "actual")).toBeNull();
	expect(fetcher).toHaveBeenCalledTimes(3);
});
