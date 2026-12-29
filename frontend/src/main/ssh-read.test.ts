import { PassThrough } from "node:stream";
import type { IpcMain, WebContents } from "electron";
import { expect, it, vi } from "vitest";
import { createSshBridge, createSshReader, createSshTerminal, isLocalTarget, registerSshRead, terminalInvocation } from "./ssh-read";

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

function fakeSsh() {
	const stdin = new PassThrough();
	const input: string[] = [];
	stdin.on("data", chunk => { input.push(String(chunk)); });
	return { process: { stdin, stdout: new PassThrough(), kill: vi.fn() }, input };
}

function fakeShell() {
	const handlers = new Map<string, (...args: any[]) => unknown>();
	const listeners = new Map<string, (...args: any[]) => void>();
	const ipc = {
		handle: (name: string, handler: (...args: any[]) => unknown) => { handlers.set(name, handler); },
		on: (name: string, listener: (...args: any[]) => void) => { listeners.set(name, listener); },
	} as unknown as IpcMain;
	const mainFrame = {} as WebContents["mainFrame"];
	const sender = { isDestroyed: () => false, send: vi.fn(), mainFrame } as unknown as WebContents;
	return {
		handlers, listeners, sender, ipc,
		event: (from: unknown = sender, frame: unknown = mainFrame) => ({ sender: from, senderFrame: frame }),
	};
}

it("runs the fixed relay command, carries stdout frames and keeps one bridge at a time", async () => {
	const first = fakeSsh(), second = fakeSsh();
	const launch = vi.fn().mockReturnValueOnce(first.process).mockReturnValueOnce(second.process);
	const delivered: (string | null)[] = [];
	const terminal = createSshTerminal(launch);
	const call = terminalInvocation(target, "s1", data.hostId);
	const id = terminal.connect(call, frame => delivered.push(frame));

	expect(launch).toHaveBeenLastCalledWith(call);
	expect(call.args.at(-1)).toBe("ao remote-host terminal");
	expect(call.args).not.toContain("-n");
	expect(call.args.join(" ")).not.toContain(data.hostId);
	expect(first.input).toEqual([`{"session":"s1","expectHost":"${data.hostId}"}\n`]);
	expect(first.process.kill).not.toHaveBeenCalled();

	first.process.stdout.write('{"ch":"system","type":"ready"}\n{"ch":"terminal","id":"s1","type":"data","data":"aGk="}\n');
	await new Promise(resolve => setImmediate(resolve));
	expect(delivered).toEqual(['{"ch":"system","type":"ready"}', '{"ch":"terminal","id":"s1","type":"data","data":"aGk="}']);
	terminal.send(id, '{"ch":"system","type":"ping"}', true);
	terminal.send(id, '{"ch":"system","type":"ping"}', false);
	terminal.send(id + 1, '{"ch":"system","type":"ping"}', true);
	terminal.send(id, "x".repeat(64 * 1024 + 1), true);
	await new Promise(resolve => setImmediate(resolve));
	expect(first.input.slice(1)).toEqual(['{"ch":"system","type":"ping"}\n']);

	const next = terminal.connect(call, frame => delivered.push(frame));
	expect(next).toBe(id + 1);
	expect(first.process.kill).toHaveBeenCalledTimes(1);
	expect(delivered.filter(frame => frame === null)).toEqual([]);
	first.process.stdout.end();
	await new Promise(resolve => setImmediate(resolve));
	expect(delivered.filter(frame => frame === null)).toEqual([]);

	terminal.close(next, false);
	expect(second.process.kill).not.toHaveBeenCalled();
	terminal.close(next, true);
	terminal.close(next, true);
	expect(second.process.kill).toHaveBeenCalledTimes(1);
	second.process.stdout.end();
	await new Promise(resolve => setImmediate(resolve));
	expect(delivered.filter(frame => frame === null)).toEqual([]);
});

it("reports the end of the relay's output after its last frame", async () => {
	const ssh = fakeSsh();
	const delivered: (string | null)[] = [];
	createSshTerminal(() => ssh.process).connect(terminalInvocation(target, "s1", "h"), frame => delivered.push(frame));
	ssh.process.stdout.end('{"ch":"system","type":"ready"}\n');
	await new Promise(resolve => setImmediate(resolve));
	expect(delivered).toEqual(['{"ch":"system","type":"ready"}', null]);
});

it("opens a terminal only for a verified host, a session id and the shell frame", async () => {
	const shell = fakeShell();
	const opened: ReturnType<typeof fakeSsh>[] = [];
	const run = vi.fn(async () => JSON.stringify(data));
	registerSshRead(shell.ipc, () => shell.sender, createSshBridge(run), createSshTerminal(() => {
		const ssh = fakeSsh();
		opened.push(ssh);
		return ssh.process;
	}));
	const open = (...args: unknown[]) => shell.handlers.get("local-ssh:terminal")!(...args);

	expect(createSshBridge().pin(target)).toBeNull();
	for (const session of ["", "s1\n", "a b", "--help", "x".repeat(200), 7, undefined]) {
		expect(await open(shell.event(), target, session)).toBeNull();
	}
	expect(await open(shell.event(), { ...target, command: "other" }, "s1")).toBeNull();
	expect(await open(shell.event(), target, "s1", "extra")).toBeNull();
	expect(await open(shell.event({}, {}), target, "s1")).toBeNull();
	expect(await open(shell.event(shell.sender, {}), target, "s1")).toBeNull();
	expect(opened).toHaveLength(0);

	await shell.handlers.get("local-ssh:read")!(shell.event(), target);
	const id = await open(shell.event(), target, "s1") as number;
	const ssh = opened[0]!;
	expect(id).toBe(1);
	expect(ssh.input).toEqual([`{"session":"s1","expectHost":"${data.hostId}"}\n`]);
	ssh.process.stdout.write('{"ch":"system","type":"ready"}\n');
	await new Promise(resolve => setImmediate(resolve));
	expect(shell.sender.send).toHaveBeenCalledWith("local-ssh:terminal:1", '{"ch":"system","type":"ready"}');

	shell.listeners.get("local-ssh:terminal:send")!(shell.event(), id, '{"ch":"terminal","type":"resize","id":"s1","cols":80,"rows":24}');
	shell.listeners.get("local-ssh:terminal:send")!(shell.event({}, {}), id, "not from the shell");
	await new Promise(resolve => setImmediate(resolve));
	expect(ssh.input.slice(1)).toEqual(['{"ch":"terminal","type":"resize","id":"s1","cols":80,"rows":24}\n']);

	shell.listeners.get("local-ssh:terminal:close")!(shell.event(), id);
	expect(ssh.process.kill).toHaveBeenCalledTimes(1);
	// A replaced identity is refused by the read and never becomes the pin.
	run.mockResolvedValue(JSON.stringify({ ...data, hostId: data.hostId.replace("01234567", "ab123456") }));
	expect(await shell.handlers.get("local-ssh:read")!(shell.event(), target)).toBeNull();
	expect(await open(shell.event(), target, "s1")).toBe(id + 1);
	expect(opened.map(attempt => attempt.input[0])).toEqual([
		`{"session":"s1","expectHost":"${data.hostId}"}\n`, `{"session":"s1","expectHost":"${data.hostId}"}\n`,
	]);
});
