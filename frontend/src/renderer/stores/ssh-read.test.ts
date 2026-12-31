import { expect, it, vi } from "vitest";
import { disconnectSsh, readSsh, useSshRead } from "./ssh-read";
import type { HostSnapshot, SshReadFailure } from "../../shared/host-snapshot";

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


it("reports only a current diagnostic and never stores it as an authenticated snapshot", async () => {
	const target = { host: "127.0.0.1", port: 22, user: "fixture" };
	const diagnostic: SshReadFailure = { error: { stage: "ssh", exitCode: 255, details: "Host key verification failed." } };
	const pending = Promise.withResolvers<SshReadFailure>();
	const original = window.ao;
	const onError = vi.fn();
	try {
		window.ao = { ...original!, readSshHost: vi.fn().mockResolvedValueOnce(diagnostic).mockReturnValueOnce(pending.promise) };
		expect(await readSsh(target, onError)).toBeNull();
		expect(onError).toHaveBeenCalledExactlyOnceWith(diagnostic.error);
		expect(useSshRead.getState().current).toBeNull();
		onError.mockClear();
		const request = readSsh(target, onError);
		disconnectSsh();
		pending.resolve(diagnostic);
		expect(await request).toBeUndefined();
		expect(onError).not.toHaveBeenCalled();
	} finally { window.ao = original; disconnectSsh(); }
});
