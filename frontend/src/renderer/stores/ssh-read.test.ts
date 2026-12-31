import { expect, it, vi } from "vitest";
import { disconnectSsh, readSsh, useSshRead } from "./ssh-read";
import type { HostSnapshot } from "../../shared/host-snapshot";

it("drops cached projects and ignores late reads after disconnect", async () => {
	const target = { host: "127.0.0.1", port: 22, user: "fixture" };
	const pending = Promise.withResolvers<HostSnapshot>();
	const data: HostSnapshot = { hostId: "fixture", apiVersion: 1, projects: [{ id: "one", name: "One" }], sessions: [] };
	const original = window.ao;
	try {
		window.ao = { ...original!, readSshHost: vi.fn().mockResolvedValueOnce(data).mockReturnValueOnce(pending.promise) };
		await readSsh(target);
		expect(useSshRead.getState().current?.snapshot).toEqual(data);
		const refresh = readSsh(target);
		disconnectSsh();
		pending.resolve(data);
		expect(await refresh).toBeUndefined();
		expect(useSshRead.getState().current).toBeNull();
	} finally {
		window.ao = original;
		disconnectSsh();
	}
});

it("passes the explicit catalog pin and refuses a conflicting reply", async () => {
	const target = { host: "127.0.0.1", port: 17843, user: "fixture" };
	const expected = "h_11111111-1111-1111-1111-111111111111";
	const readSshHost = vi.fn(async () => ({ hostId: "h_22222222-2222-2222-2222-222222222222", apiVersion: 1 as const, projects: [], sessions: [] }));
	const original = window.ao;
	try {
		window.ao = { ...original!, readSshHost };
		expect(await readSsh(target, expected)).toBeNull();
		expect(readSshHost).toHaveBeenCalledWith(target, expected);
		expect(useSshRead.getState().current).toBeNull();
	} finally { window.ao = original; disconnectSsh(); }
});
