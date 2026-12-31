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
