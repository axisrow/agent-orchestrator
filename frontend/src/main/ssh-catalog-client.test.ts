import { expect, it, vi } from "vitest";
import { SshCatalogClient } from "./ssh-catalog-client";

const hostId = "h_11111111-1111-1111-1111-111111111111";
const target = { host: "127.0.0.1", port: 17843, user: "fixture" };
const saved = { ...target, hostId, label: "CLI QA" };
const origin = () => "http://127.0.0.1:3001";

it("lists and registers through only the exact local daemon API", async () => {
	const fetcher = vi.fn().mockResolvedValueOnce(Response.json({ hosts: [saved] })).mockResolvedValueOnce(Response.json({ host: saved }));
	const client = new SshCatalogClient(origin, fetcher);
	expect(await client.list()).toEqual([saved]);
	expect(await client.register(target, hostId)).toEqual(saved);
	expect(fetcher.mock.calls[0][0]).toBe(`${origin()}/internal/ssh-catalog/hosts`);
	expect(fetcher.mock.calls[0][1]).toMatchObject({ method: "GET", redirect: "error", credentials: "omit" });
	expect(fetcher.mock.calls[1][0]).toBe(`${origin()}/internal/ssh-catalog/register`);
	expect(JSON.parse(fetcher.mock.calls[1][1].body)).toEqual({ ...target, expectedHostId: hostId });
});

it.each([null, "https://127.0.0.1:3001", "http://localhost:3001", "http://other.invalid:3001", "http://127.0.0.1:3001/path", "http://user@127.0.0.1:3001"])("does not route to unavailable or nonliteral daemon origin %s", async base => {
	const fetcher = vi.fn();
	await expect(new SshCatalogClient(() => base, fetcher).list()).rejects.toThrow();
	expect(fetcher).not.toHaveBeenCalled();
});

it("refuses mismatched host, target, redirect and malformed catalog", async () => {
	const fetcher = vi.fn().mockResolvedValueOnce(Response.json({ host: { ...saved, hostId: "h_22222222-2222-2222-2222-222222222222" } }))
		.mockResolvedValueOnce(Response.json({ host: { ...saved, port: 22 } }))
		.mockResolvedValueOnce(new Response(null, { status: 302 }))
		.mockResolvedValueOnce(Response.json({ hosts: [saved, saved] }))
		.mockResolvedValueOnce(Response.json({ hosts: [{ ...saved, token: "fixture" }] }));
	const client = new SshCatalogClient(origin, fetcher);
	await expect(client.register(target, hostId)).rejects.toThrow();
	await expect(client.register(target, hostId)).rejects.toThrow();
	await expect(client.list()).rejects.toThrow();
	await expect(client.list()).rejects.toThrow();
	await expect(client.list()).rejects.toThrow();
	expect(fetcher).toHaveBeenCalledTimes(5);
});


it("refreshes only the pinned existing host and refuses removal or mismatched acknowledgements", async () => {
	const fetcher = vi.fn().mockResolvedValueOnce(Response.json({ host: saved }))
		.mockResolvedValueOnce(new Response(null, { status: 404 }))
		.mockResolvedValueOnce(Response.json({ host: { ...saved, port: 22 } }))
		.mockResolvedValueOnce(Response.json({ host: { ...saved, hostId: "h_22222222-2222-2222-2222-222222222222" } }));
	const client = new SshCatalogClient(origin, fetcher);
	expect(await client.refresh(target, hostId)).toEqual(saved);
	await expect(client.refresh(target, hostId)).rejects.toThrow();
	await expect(client.refresh(target, hostId)).rejects.toThrow();
	await expect(client.refresh(target, hostId)).rejects.toThrow();
	for (const [url, init] of fetcher.mock.calls) {
		expect(url).toBe(`${origin()}/internal/ssh-catalog/refresh`);
		expect(init).toMatchObject({ method: "POST", redirect: "error", credentials: "omit" });
		expect(JSON.parse(init.body)).toEqual({ selector: hostId, expectedTarget: target });
	}
});

it("binds Auto family only to the exact concrete register and refresh requests", async () => {
	const remote = { host: "fixture.example.invalid", port: 2222, user: "fixture", profile: "windows-pilot" as const };
	const entry = { ...remote, hostId, autoOSFamily: "windows" };
	const fetcher = vi.fn().mockResolvedValueOnce(Response.json({ host: entry })).mockResolvedValueOnce(Response.json({ host: entry }));
	const client = new SshCatalogClient(origin, fetcher);
	expect(await client.register(remote, hostId, undefined, "windows")).toEqual(entry);
	expect(await client.refresh(remote, hostId, "windows")).toEqual(entry);
	expect(JSON.parse(fetcher.mock.calls[0][1].body)).toEqual({ ...remote, expectedHostId: hostId, expectedOSFamily: "windows" });
	expect(JSON.parse(fetcher.mock.calls[1][1].body)).toEqual({ selector: hostId, expectedTarget: remote, expectedOSFamily: "windows" });
	await expect(client.register(remote, hostId, undefined, "unix")).rejects.toThrow();
	await expect(client.refresh(target, hostId, "windows")).rejects.toThrow();
	expect(fetcher).toHaveBeenCalledTimes(2);
});

it("validates durable Auto pins and refuses a missing or mismatched confirmation", async () => {
	const remote = { host: "fixture.example.invalid", port: 2222, user: "fixture", profile: "pilot" as const };
	const manual = { ...remote, hostId };
	const pinned = { ...manual, autoOSFamily: "unix" };
	const fetcher = vi.fn().mockResolvedValueOnce(Response.json({ hosts: [pinned] }))
		.mockResolvedValueOnce(Response.json({ host: manual }))
		.mockResolvedValueOnce(Response.json({ host: manual }))
		.mockResolvedValueOnce(Response.json({ hosts: [{ ...manual, autoOSFamily: "windows" }] }))
		.mockResolvedValueOnce(Response.json({ hosts: [{ ...saved, autoOSFamily: "unix" }] }))
		.mockResolvedValueOnce(Response.json({ host: pinned }));
	const client = new SshCatalogClient(origin, fetcher);
	expect(await client.list()).toEqual([pinned]);
	await expect(client.register(remote, hostId, undefined, "unix")).rejects.toThrow();
	await expect(client.refresh(remote, hostId, "unix")).rejects.toThrow();
	await expect(client.list()).rejects.toThrow();
	await expect(client.list()).rejects.toThrow();
	expect(await client.refresh(remote, hostId, "unix")).toEqual(pinned);
});
