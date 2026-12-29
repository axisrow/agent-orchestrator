import { expect, it, vi } from "vitest";
import { createSshReader, isLocalTarget } from "./ssh-read";

const target = { host: "127.0.0.1", port: 24817, user: "fixture" };
const data = { hostId: "h_01234567-1234-1234-1234-123456789abc", apiVersion: 1, projects: [{ id: "p", name: "demo" }], sessions: [] };

it.each([null, { ...target, host: "other" }, { ...target, port: -1 }, { ...target, port: 65536 },
	{ ...target, port: 1.2 }, { ...target, user: "-o" }, { ...target, user: "a b" }, { ...target, command: "other" },
])("rejects untrusted selection %j before execution", async value => {
	const run = vi.fn();
	expect(isLocalTarget(value)).toBe(false);
	expect(await createSshReader(run)(value)).toBeNull();
	expect(run).not.toHaveBeenCalled();
});

it("pins the first authenticated identity and rejects replacements on reconnect", async () => {
	const run = vi.fn().mockResolvedValueOnce(JSON.stringify(data))
		.mockResolvedValueOnce(JSON.stringify({ ...data, hostId: data.hostId.replace("01234567", "ab123456") }))
		.mockResolvedValueOnce(JSON.stringify(data));
	const read = createSshReader(run);
	expect(await read(target)).toEqual(data);
	expect(await read(target)).toBeNull();
	expect(await read(target)).toEqual(data);
});

it.each(["malformed", JSON.stringify({ ...data, hostId: "" }), JSON.stringify({ ...data, apiVersion: 2 }),
	JSON.stringify({ ...data, sessions: undefined })])("fails closed on invalid output", async output => {
	expect(await createSshReader(async () => output)(target)).toBeNull();
});

it("never forwards authentication errors or subprocess output", async () => {
	expect(await createSshReader(async () => { throw new Error("private"); })(target)).toBeNull();
});
