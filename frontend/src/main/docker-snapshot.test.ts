import { expect, it, vi } from "vitest";
import { dockerTarget, readDockerSnapshot } from "./docker-snapshot";

const containerId = "a".repeat(64);
const hostId = "h_12345678-1234-1234-1234-123456789012";
const target = { containerId, hostId };
const local = "unix:///var/run/docker.sock";
const before = `${containerId} true start 10001:10001 none false 0`;
const data = { hostId, apiVersion: 1, projects: [{ id: "p", name: "Demo", private: true }], sessions: [{ id: "s", projectId: "p", prompt: "private" }] };

function fixture(...steps: string[]) {
	return vi.fn(async (_args: string[]) => {
		const value = steps.shift();
		if (!value) throw new Error("Unexpected operation");
		return value;
	});
}

it("only accepts an owner-pinned full container ID and AO host", () => {
	const env = { SUPERAO_DOCKER_CONTAINER_ID: containerId, SUPERAO_DOCKER_HOST_ID: hostId };
	expect(dockerTarget(env)).toEqual(target);
	for (const value of ["", "--help", "worker", containerId.slice(0, 12), containerId + ";"]) {
		expect(dockerTarget({ ...env, SUPERAO_DOCKER_CONTAINER_ID: value })).toBeNull();
	}
	expect(dockerTarget({ ...env, SUPERAO_DOCKER_HOST_ID: "--help" })).toBeNull();
});

it("executes one fixed read and returns only the verified fields", async () => {
	const run = fixture(local, before, JSON.stringify(data), before);
	expect(await readDockerSnapshot(target, run)).toEqual({
		hostId, apiVersion: 1, projects: [{ id: "p", name: "Demo" }], sessions: [{ id: "s", projectId: "p" }],
	});
	expect(run.mock.calls[2][0]).toEqual(["--host", local, "exec", containerId, "ao", "remote-host", "snapshot", "--expect-host", hostId]);
	expect(run).toHaveBeenCalledTimes(4);
});

it.each(["ssh://remote", "tcp://localhost:2375", "unix:///other"])("rejects %s before inspecting any container", async endpoint => {
	const run = fixture(endpoint);
	await expect(readDockerSnapshot(target, run)).rejects.toThrow();
	expect(run).toHaveBeenCalledTimes(1);
});

it.each([before.replace(containerId, "b".repeat(64)), before.replace("true", "false"), before.replace("10001:10001", "0"),
	before.replace("none", "bridge"), before.replace("false", "true"), before.replace(/0$/, "1")])("rejects unsafe state %s before exec", async state => {
	const run = fixture(local, state);
	await expect(readDockerSnapshot(target, run)).rejects.toThrow();
	expect(run).toHaveBeenCalledTimes(2);
});

it.each([{ hostId: "different" }, { apiVersion: 2 }, { sessions: null }, { projects: [{}] }])("rejects invalid data %j", async change => {
	const run = fixture(local, before, JSON.stringify({ ...data, ...change }), before);
	await expect(readDockerSnapshot(target, run)).rejects.toThrow();
});

it("discards a snapshot across a container restart", async () => {
	await expect(readDockerSnapshot(target, fixture(local, before, JSON.stringify(data), before.replace("start", "restart")))).rejects.toThrow();
});
