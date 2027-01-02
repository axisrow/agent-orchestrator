import { PassThrough } from "node:stream";
import { EventEmitter } from "node:events";
import type { ChildProcess } from "node:child_process";
import type { IpcMain, WebContents } from "electron";
import { expect, it, vi } from "vitest";
import {
	createSshBridge, createSshReader, createSshTerminal, isLocalTarget, isTrustedSshTarget, readViaSsh, registerSshRead, snapshotInvocation, terminalInvocation, terminalProcess,
} from "./ssh-read";

const target = { host: "127.0.0.1", port: 24817, user: "fixture" };
const data = { hostId: "h_01234567-1234-1234-1234-123456789abc", apiVersion: 1, projects: [{ id: "p", name: "demo" }], sessions: [] };
const settled = () => new Promise<void>(resolve => { setImmediate(resolve); });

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
	const exits: ((code: number | null) => void)[] = [];
	return {
		input,
		exit: (code: number | null) => { exits.forEach(callback => callback(code)); },
		process: {
			stdin, stdout: new PassThrough(), kill: vi.fn(),
			onExit: (callback: (code: number | null) => void) => { exits.push(callback); },
		},
	};
}

it("creates only the explicitly allowed task on the pinned SSH project and prevents simultaneous starts", async () => {
	const bridge = createSshBridge(async () => JSON.stringify({ ...data, taskProject: "p" }));
	const child = fakeSsh();
	const launch = vi.fn().mockReturnValue(child.process);
	await bridge.read(target);
	const nonce = "nonce";
	expect(await bridge.task(target, data.hostId, "wrong", nonce, launch)).toBeNull();
	expect(await bridge.task(target, "wrong", "p", nonce, launch)).toBeNull();
	expect(launch).not.toHaveBeenCalled();
	const pending = bridge.task(target, data.hostId, "p", nonce, launch);
	expect(await bridge.task(target, data.hostId, "p", nonce, launch)).toBeNull();
	expect(launch.mock.calls[0][0].args.at(-1)).toBe("ao remote-host task");
	expect(child.input).toEqual([JSON.stringify({ expectHost: data.hostId, projectId: "p", requestId: nonce }) + "\n"]);
	child.process.stdout.end(JSON.stringify({ hostId: data.hostId, projectId: "p", sessionId: "p-1" }) + "\n");
	expect(await pending).toEqual({ sessionId: "p-1" });
	expect(launch).toHaveBeenCalledTimes(1);
});

it("does not offer task creation on an ordinary read-only SSH connection", async () => {
	const bridge = createSshBridge(async () => JSON.stringify(data));
	const launch = vi.fn();
	await bridge.read(target);
	expect(await bridge.task(target, data.hostId, "p", "nonce", launch)).toBeNull();
	expect(launch).not.toHaveBeenCalled();
});

function fakeShell() {
	const handlers = new Map<string, (...args: any[]) => unknown>();
	const listeners = new Map<string, (...args: any[]) => void>();
	const ipc = {
		handle: (name: string, handler: (...args: any[]) => unknown) => { handlers.set(name, handler); },
		on: (name: string, listener: (...args: any[]) => void) => { listeners.set(name, listener); },
	} as unknown as IpcMain;
	const mainFrame = {} as WebContents["mainFrame"];
	const lifecycle = new EventEmitter();
	const sender = Object.assign(lifecycle, { isDestroyed: () => false, send: vi.fn(), mainFrame }) as unknown as WebContents;
	return {
		handlers, listeners, sender, ipc, lifecycle,
		event: (from: unknown = sender, frame: unknown = mainFrame) => ({ sender: from, senderFrame: frame }),
	};
}

// Every frame the bridge reports: the line, or null when the stream ended.
type Delivered = [frame: string | null, sshFailed?: boolean];
// A frame carries its flag only when the stream ended.
const reports = (delivered: Delivered[]) =>
	delivered.map(([frame, sshFailed]) => (sshFailed === undefined ? [frame] : [frame, sshFailed]));

it("runs the fixed relay command, carries stdout frames and keeps one bridge at a time", async () => {
	const first = fakeSsh(), second = fakeSsh();
	const launch = vi.fn().mockReturnValueOnce(first.process).mockReturnValueOnce(second.process);
	const delivered: Delivered[] = [];
	const terminal = createSshTerminal(launch);
	const call = terminalInvocation(target, "s1", data.hostId);
	const id = terminal.connect(call, (frame, sshFailed) => delivered.push([frame, sshFailed]));

	expect(launch).toHaveBeenLastCalledWith(call);
	expect(call.args.at(-1)).toBe("ao remote-host terminal");
	expect(call.args).not.toContain("-n");
	expect(call.args.join(" ")).not.toContain(data.hostId);
	expect(first.input).toEqual([`{"session":"s1","expectHost":"${data.hostId}"}\n`]);
	expect(first.process.kill).not.toHaveBeenCalled();

	first.process.stdout.write('{"ch":"system","type":"ready"}\n{"ch":"terminal","id":"s1","type":"data","data":"aGk="}\n');
	await settled();
	expect(reports(delivered)).toEqual([['{"ch":"system","type":"ready"}'], ['{"ch":"terminal","id":"s1","type":"data","data":"aGk="}']]);
	// Frames toward the host keep the relay's own cap.
	terminal.send(id, '{"ch":"system","type":"ping"}', true);
	terminal.send(id, '{"ch":"system","type":"ping"}', false);
	terminal.send(id + 1, '{"ch":"system","type":"ping"}', true);
	terminal.send(id, "x".repeat(64 * 1024 + 1), true);
	await settled();
	expect(first.input.slice(1)).toEqual(['{"ch":"system","type":"ping"}\n']);

	const next = terminal.connect(call, (frame, sshFailed) => delivered.push([frame, sshFailed]));
	expect(next).toBe(id + 1);
	expect(first.process.kill).toHaveBeenCalledTimes(1);
	first.exit(255);
	first.process.stdout.end();
	await settled();
	// A bridge this app replaced reports nothing.
	expect(delivered.filter(([frame]) => frame === null)).toEqual([]);

	terminal.close(next, false);
	expect(second.process.kill).not.toHaveBeenCalled();
	terminal.close(next, true);
	terminal.close(next, true);
	expect(second.process.kill).toHaveBeenCalledTimes(1);
	second.exit(0);
	second.process.stdout.end();
	await settled();
	expect(delivered.filter(([frame]) => frame === null)).toEqual([]);
});

it("carries the daemon's merged output frames and ends on anything larger", async () => {
	const ssh = fakeSsh();
	const delivered: Delivered[] = [];
	createSshTerminal(() => ssh.process).connect(terminalInvocation(target, "s1", "h"), (frame, sshFailed) => delivered.push([frame, sshFailed]));
	// The daemon merges PTY output into frames of up to 256 KiB before base64.
	const merged = `{"ch":"terminal","id":"s1","type":"data","data":"${"a".repeat(400_000)}"}`;
	ssh.process.stdout.write('{"ch":"system","type":"ready"}\n' + merged + "\n");
	await settled();
	expect(reports(delivered)).toEqual([['{"ch":"system","type":"ready"}'], [merged]]);
	// Beyond any frame the daemon sends, the stream ends instead of losing output.
	ssh.process.stdout.write(`${"x".repeat(512 * 1024 + 1)}\nlate\n`);
	await settled();
	expect(reports(delivered).slice(2)).toEqual([[null]]);
	expect(ssh.process.kill).toHaveBeenCalledTimes(1);
});

it("tells a failed SSH connection from a host that gave no terminal", async () => {
	for (const [code, sshFailed] of [[255, true], [1, false], [0, false]] as const) {
		const ssh = fakeSsh();
		const delivered: Delivered[] = [];
		createSshTerminal(() => ssh.process).connect(terminalInvocation(target, "s1", "h"), (frame, failed) => delivered.push([frame, failed]));
		ssh.process.stdout.end('{"ch":"system","type":"ready"}\n');
		// Lines arrive first; the exit status only reports the end of the stream.
		await settled();
		expect(reports(delivered)).toEqual([['{"ch":"system","type":"ready"}']]);
		ssh.exit(code);
		await settled();
		expect(reports(delivered).slice(1)).toEqual([[null, sshFailed]]);
	}
});

it("reports a process that could not start as a failed SSH connection", () => {
	const handlers = new Map<string, (...args: unknown[]) => void>();
	const child = {
		stdin: new PassThrough(), stdout: new PassThrough(), kill: vi.fn(),
		on: (event: string, callback: (...args: unknown[]) => void) => { handlers.set(event, callback); },
	};
	const process = terminalProcess(child as unknown as ChildProcess);
	const exits: (number | null)[] = [];
	process.onExit(code => exits.push(code));
	handlers.get("error")!(new Error("spawn /usr/bin/ssh ENOENT"));
	handlers.get("exit")!(0, null);
	process.kill();
	expect(exits).toEqual([255]);
	expect(child.kill).toHaveBeenCalledTimes(1);
});

it("takes the manual worker from the latest verified snapshot and consumes start exactly once", async () => {
	const shell = fakeShell();
	const manual = { worker: "s1", generation: "old", start: true };
	const run = vi.fn(async () => JSON.stringify({ ...data, sessions: [{ id: "s1", projectId: "p", isTerminated:false, activity:{state:"exited"}, manual }] }));
	const opened: ReturnType<typeof fakeSsh>[] = [];
	registerSshRead(shell.ipc, () => shell.sender, createSshBridge(run), createSshTerminal(() => {
		const ssh = fakeSsh();
		opened.push(ssh);
		return ssh.process;
	}));
	const open = shell.handlers.get("local-ssh:terminal")!;
	const read = shell.handlers.get("local-ssh:read")!;
	expect(await open(shell.event(), target, "s1", "manual")).toBeNull();
	await read(shell.event(), target);
	expect(await open(shell.event(), target, "s2", "manual")).toBeNull();
	expect(await open(shell.event(), { ...target, port: target.port + 1 }, "s1", "manual")).toBeNull();
	expect(await open(shell.event(), target, "s1", manual)).toBeNull();
	expect(await open(shell.event({}, {}), target, "s1", "manual")).toBeNull();
	expect(opened).toHaveLength(0);
	expect(await open(shell.event(), target, "s1", "manual")).toBe(1);
	expect(JSON.parse(opened[0]!.input[0]!)).toEqual({ expectHost: data.hostId, manual });
	opened[0]!.process.stdout.write('{"ch":"system","type":"ready","generation":"manual-claude-new"}\n');
	await settled();
	expect(await open(shell.event(), target, "s1", "manual")).toBe(2);
	expect(JSON.parse(opened[1]!.input[0]!)).toEqual({ expectHost: data.hostId,
		manual: { worker: "s1", generation: "manual-claude-new", start: false } });
	run.mockResolvedValueOnce(JSON.stringify({ ...data, sessions: [{ id: "s2", projectId: "p", isTerminated:false, activity:{state:"exited"}, manual }] }));
	expect(await read(shell.event(), target)).toBeNull();
	expect(await open(shell.event(), target, "s1", "manual")).toBeNull();
});

it.each([undefined, "keychain", "session", "hostEnv"] as const)("keeps a credential off argv and off unverified, superseded or read-only connections (storageMode=%s)", async storageMode => {
	const profile = { baseUrl: "https://fixture.invalid", authStyle: "bearer", model: "fixture", models: ["fixture"] } as const;
	const request = { action: "save" as const, body: { ...profile, models: [...profile.models], apiKey: "inert-marker", ...(storageMode === undefined ? {} : { storageMode }) } };
	const bridge = createSshBridge(async () => JSON.stringify({ ...data, endpointAgent: "claude-code" }));
	const disallowed = vi.fn();
	expect(bridge.endpoint(target, data.hostId, request, disallowed)).toBeNull();
	await bridge.read(target);
	expect(bridge.endpoint(target, "other", request, disallowed)).toBeNull();
	expect(bridge.endpoint({ ...target, port: 2345 }, data.hostId, request, disallowed)).toBeNull();
	expect(disallowed).not.toHaveBeenCalled();
	for (const field of [{ storageMode: "unsupported" }, { unknownField: true }]) {
		expect(await bridge.endpoint(target, data.hostId, { ...request, body: { ...request.body, ...field } } as unknown as typeof request, disallowed)).toBeNull();
	}
	expect(disallowed).not.toHaveBeenCalled();
	for (const mode of ["wrong host", "wrong harness", "closed", "old snapshot", "ok"]) {
		await bridge.read(target);
		const ssh = fakeSsh();
		const pending = bridge.endpoint(target, data.hostId, request, call => {
			expect(call.args.at(-1)).toBe("ao remote-host endpoint");
			expect(JSON.stringify(call).includes(request.body.apiKey)).toBe(false);
			return ssh.process;
		});
		expect(ssh.input.join("").includes(request.body.apiKey)).toBe(false);
		if (mode === "closed") bridge.disconnect();
		if (mode === "old snapshot") await bridge.read(target);
		const identity = { hostId: mode === "wrong host" ? "other" : data.hostId, agentId: mode === "wrong harness" ? "codex" : "claude-code" };
		ssh.process.stdout.write(JSON.stringify({ ...identity, ready: true }) + "\n");
		await settled();
		if (mode === "ok") {
			expect(ssh.input.length).toBe(2);
			expect(JSON.parse(ssh.input[1]!)).toEqual(request.body);
			ssh.process.stdout.end(JSON.stringify({ ...identity, endpoint: { ...profile, configured: true } }) + "\n");
			expect(await pending).toHaveProperty("endpoint.model", "fixture");
		} else {
			expect(await pending).toBeNull();
			expect(ssh.input).toHaveLength(1);
		}
	}
	vi.stubEnv("AO_TERMINAL_READ_ONLY", "1");
	try {
		expect((await bridge.read(target))?.endpointAgent).toBeUndefined();
		expect(bridge.endpoint(target, data.hostId, request, disallowed)).toBeNull();
	} finally { vi.unstubAllEnvs(); }
});

it("keeps a view-only Desktop from starting a manual worker", async () => {
	vi.stubEnv("AO_TERMINAL_READ_ONLY", "1");
	try {
		const bridge = createSshBridge(async () => JSON.stringify({ ...data, sessions: [
			{ id: "s1", projectId: "p", isTerminated:false, activity:{state:"exited"}, manual: { worker: "s1", generation: "old", start: true } },
		] }));
		expect((await bridge.read(target))?.sessions[0]?.manual).toBeUndefined();
		expect(bridge.sessionFor(target, "s1")?.manual).toBeUndefined();
	} finally { vi.unstubAllEnvs(); }
});

it("opens a terminal only for a verified host, a session id and the shell frame", async () => {
	const shell = fakeShell();
	const opened: ReturnType<typeof fakeSsh>[] = [];
	const run = vi.fn(async () => JSON.stringify({ ...data, sessions: [{ id: "s1", projectId: "p" }] }));
	registerSshRead(shell.ipc, () => shell.sender, createSshBridge(run), createSshTerminal(() => {
		const ssh = fakeSsh();
		opened.push(ssh);
		return ssh.process;
	}));
	const open = (...args: unknown[]) => shell.handlers.get("local-ssh:terminal")!(...args);

	expect(createSshBridge().pin(target)).toBeNull();
	for (const session of ["", "s1\n", "a b", "--help", "x".repeat(129), 7, undefined]) {
		expect(await open(shell.event(), target, session)).toBeNull();
	}
	expect(await open(shell.event(), { ...target, command: "other" }, "s1")).toBeNull();
	expect(await open(shell.event(), target, "s1", "extra")).toBeNull();
	expect(await open(shell.event({}, {}), target, "s1")).toBeNull();
	expect(await open(shell.event(shell.sender, {}), target, "s1")).toBeNull();
	expect(opened).toHaveLength(0);

	await shell.handlers.get("local-ssh:read")!(shell.event(), target);
	expect(await open(shell.event(), target, "shellterm-foreign")).toBeNull();
	expect(await open(shell.event(), target, "s2")).toBeNull();
	const id = await open(shell.event(), target, "s1") as number;
	const ssh = opened[0]!;
	expect(id).toBe(1);
	// The host relay bounds the id the same way.
	expect(await open(shell.event(), target, "x".repeat(129))).toBeNull();
	expect(opened).toHaveLength(1);
	expect(ssh.input).toEqual([`{"session":"s1","expectHost":"${data.hostId}"}\n`]);
	ssh.process.stdout.write('{"ch":"system","type":"ready"}\n');
	await settled();
	expect(shell.sender.send).toHaveBeenCalledWith("local-ssh:terminal:1", '{"ch":"system","type":"ready"}', undefined);

	shell.listeners.get("local-ssh:terminal:send")!(shell.event(), id, '{"ch":"terminal","type":"resize","id":"s1","cols":80,"rows":24}');
	shell.listeners.get("local-ssh:terminal:send")!(shell.event({}, {}), id, "not from the shell");
	await settled();
	expect(ssh.input.slice(1)).toEqual(['{"ch":"terminal","type":"resize","id":"s1","cols":80,"rows":24}\n']);

	shell.listeners.get("local-ssh:terminal:close")!(shell.event(), id);
	expect(ssh.process.kill).toHaveBeenCalledTimes(1);
	// A replaced identity is refused by the read and never becomes the pin.
	run.mockResolvedValue(JSON.stringify({ ...data, hostId: data.hostId.replace("01234567", "ab123456") }));
	expect(await shell.handlers.get("local-ssh:read")!(shell.event(), target)).toBeNull();
	expect(await open(shell.event(), target, "s1")).toBeNull();
	expect(opened).toHaveLength(1);
});


const pilot = { host: "qa.example.invalid", port: 2222, user: "fixture", profile: "pilot" as const };
const windowsPilot = { ...pilot, profile: "windows-pilot" as const };

it("uses fixed Windows cmd wrapper only, with the same strict agent-only SSH contract", () => {
	expect(isTrustedSshTarget(windowsPilot)).toBe(true);
	expect(isLocalTarget(windowsPilot)).toBe(false);
	const snapshot = snapshotInvocation(windowsPilot);
	expect(snapshot.args.at(-1)).toBe('cmd.exe /d /c call "%USERPROFILE%\\.local\\bin\\superao-qa.cmd" remote-host snapshot');
	expect(snapshot.args).toEqual(expect.arrayContaining(["-F", "/dev/null", "-T", "BatchMode=yes", "StrictHostKeyChecking=yes", "UpdateHostKeys=no", "IdentityFile=none", "ClearAllForwardings=yes", "PreferredAuthentications=publickey"]));
	expect(snapshot.options.shell).toBe(false);
	const terminal = terminalInvocation(windowsPilot, "s1", data.hostId);
	expect(terminal.args.at(-1)).toBe('cmd.exe /d /c call "%USERPROFILE%\\.local\\bin\\superao-qa.cmd" remote-host terminal');
	expect(terminal.readOnlySession).toBe("s1");
	expect(() => terminalInvocation(windowsPilot, "s1", data.hostId, {worker: "s1", generation: "old", start: true})).toThrow("Read-only SSH pilot");
	expect(isTrustedSshTarget({ ...windowsPilot, command: "other" })).toBe(false);
	expect(isTrustedSshTarget({ ...windowsPilot, host: "127.0.0.1" })).toBe(false);
});

it("pins the same remote AO identity across platform profile changes", async () => {
	const read = vi.fn().mockResolvedValueOnce(JSON.stringify(data))
		.mockResolvedValueOnce(JSON.stringify({ ...data, hostId: data.hostId.replace("01234567", "ab123456") }))
		.mockResolvedValueOnce(JSON.stringify(data));
	const bridge = createSshBridge(read);
	expect(await bridge.read(pilot)).toEqual(data);
	bridge.disconnect();
	expect(await bridge.read(windowsPilot)).toBeNull();
	expect(bridge.pin(windowsPilot)).toBe(data.hostId);
	expect(await bridge.read(windowsPilot)).toEqual(data);
});

it.each(["qa.example.invalid", "host-1", "192.0.2.10"])("uses only the fixed pilot wrapper with strict SSH trust (%s)", host => {
	const target = { ...pilot, host };
	expect(isTrustedSshTarget(target)).toBe(true);
	expect(isLocalTarget(target)).toBe(false);
	const snapshot = snapshotInvocation(target);
	expect(snapshot.args.slice(-5)).toEqual(["2222", "-l", "fixture", host, "~/.local/bin/superao-qa remote-host snapshot"]);
	expect(snapshot.keyCheck.slice(0, 2)).toEqual(["-F", `[${host}]:2222`]);
	expect(snapshot.options.shell).toBe(false);
	expect(snapshot.args).toEqual(expect.arrayContaining(["-F", "/dev/null", "-T", "-a", "-x", "BatchMode=yes", "StrictHostKeyChecking=yes", "UpdateHostKeys=no", "IdentityFile=none", "ClearAllForwardings=yes", "PreferredAuthentications=publickey"]));
	expect(terminalInvocation(target, "s1", data.hostId).args.at(-1)).toBe("~/.local/bin/superao-qa remote-host terminal");
	expect(() => terminalInvocation(target, "s1", data.hostId, { worker: "s1", generation: "old", start: true })).toThrow("Read-only SSH pilot");
});

it.each([
	"-oProxyCommand=fixture", "host name", "user@host", "host:22", "https://host", "[::1]", "host;echo", "host\n",
	"host/other", ".host", "host.", "bad-.host", "-bad.host", "host..name", "256.0.0.1", "123", "host_*", "h".repeat(64),
])("rejects malformed or option-like pilot host %j before executing", async host => {
	const run = vi.fn();
	const target = { ...pilot, host };
	expect(isTrustedSshTarget(target)).toBe(false);
	expect(await createSshReader(run)(target)).toBeNull();
	expect(run).not.toHaveBeenCalled();
	expect(() => snapshotInvocation(target)).toThrow("Untrusted SSH target");
});

it.each([
	{ ...pilot, user: "-o" }, { ...pilot, user: "x y" }, { ...pilot, port: 0 },
	{ ...pilot, profile: "other" }, { ...pilot, command: "other" }, { ...pilot, binary: "/old/ao" },
	{ ...pilot, profile: undefined }, { ...pilot, host: "127.0.0.1" },
])("rejects non-enumerated pilot profile, user or port %j", async target => {
	const run = vi.fn();
	expect(await createSshReader(run)(target)).toBeNull();
	expect(run).not.toHaveBeenCalled();
});

it("never falls back to local AO and pins the same remote pilot identity across reconnects", async () => {
	const run = vi.fn().mockRejectedValueOnce(new Error("SSH key refused"))
		.mockResolvedValueOnce(JSON.stringify(data))
		.mockResolvedValueOnce(JSON.stringify({ ...data, hostId: data.hostId.replace("01234567", "ab123456") }));
	const bridge = createSshBridge(run);
	expect(await bridge.read(pilot)).toBeNull();
	expect(run.mock.calls).toEqual([[pilot]]);
	expect(await bridge.read(pilot)).toEqual(data);
	bridge.disconnect();
	expect(await bridge.read(pilot)).toBeNull();
	expect(bridge.pin(pilot)).toBe(data.hostId);
	expect(bridge.sessionFor(pilot, "s1")).toBeUndefined();
	expect(run.mock.calls).toEqual([[pilot], [pilot], [pilot]]);
});

it.each([pilot, windowsPilot])("strips remote endpoint, task and manual capabilities, refusing forged requests and terminal input (%j)", async pilot => {
	const shell = fakeShell();
	const ssh = fakeSsh();
	const launch = vi.fn(() => ssh.process);
	const manual = { worker: "s1", generation: "manual-claude-old", start: false };
	const bridge = createSshBridge(async () => JSON.stringify({ ...data, endpointAgent: "claude-code", taskProject: "p", sessions: [{ id: "s1", projectId: "p", isTerminated:false, activity:{state:"active"}, manual }] }));
	registerSshRead(shell.ipc, () => shell.sender, bridge, createSshTerminal(launch));
	const open = shell.handlers.get("local-ssh:terminal")!;
	const endpoint = shell.handlers.get("local-ssh:endpoint")!;
	const read = shell.handlers.get("local-ssh:read")!;
	const verified = { ...data, sessions: [{ id: "s1", projectId: "p", isTerminated:false, activity:{state:"active"} }] };
	expect(await read(shell.event(), pilot)).toEqual(verified);
	expect(bridge.sessionFor(pilot, "s1")).toEqual(verified.sessions[0]);
	expect(await endpoint(shell.event(), pilot, data.hostId, { action: "get" })).toBeNull();
	expect(await shell.handlers.get("local-ssh:task")!(shell.event(), pilot, data.hostId, "p", "nonce")).toBeNull();
	expect(await bridge.task(pilot, data.hostId, "p", "nonce", launch)).toBeNull();
	expect(await open(shell.event(), pilot, "s1", "manual")).toBeNull();
	expect(await open(shell.event(), pilot, "unknown")).toBeNull();
	expect(await open(shell.event(), target, "s1")).toBeNull();
	expect(launch).not.toHaveBeenCalled();
	expect(await open(shell.event(), pilot, "s1")).toBe(1);
	expect(launch).toHaveBeenCalledExactlyOnceWith(terminalInvocation(pilot, "s1", data.hostId));
	expect(ssh.input).toEqual([`{"session":"s1","expectHost":"${data.hostId}"}\n`]);
	const send = shell.listeners.get("local-ssh:terminal:send")!;
	for (const frame of [
		'{"ch":"terminal","id":"s1","type":"data","data":"aGk="}',
		'{"ch":"terminal","id":"other","type":"open"}',
		'{"ch":"terminal","id":"s1","type":"subscribe"}',
		'{"ch":"terminal","id":"s1","type":"open","cols":80,"rows":24,"data":"aGk=","force":true}',
		'{"ch":"system","type":"ping","data":"private"}',
	]) send(shell.event(), 1, frame);
	await settled();
	expect(ssh.input.slice(1)).toEqual([
		'{"ch":"terminal","id":"s1","type":"open","cols":80,"rows":24}\n',
		'{"ch":"system","type":"ping"}\n',
	]);
});


it("never opens the remote SSH process without its existing trusted key and agent", async () => {
	const invoke = vi.fn().mockRejectedValueOnce(new Error("unknown host key"));
	vi.stubEnv("SSH_AUTH_SOCK", "/fixture/agent");
	try {
		await expect(readViaSsh(pilot, invoke)).rejects.toThrow("unknown host key");
		expect(invoke).toHaveBeenCalledTimes(1);
		expect(invoke.mock.calls[0]?.[0]).toBe("/usr/bin/ssh-keygen");
		invoke.mockReset();
		invoke.mockResolvedValueOnce({ stdout: "trusted", stderr: "" }).mockResolvedValueOnce({ stdout: JSON.stringify(data), stderr: "" });
		expect(await readViaSsh(pilot, invoke)).toBe(JSON.stringify(data));
		expect(invoke.mock.calls.map(call => call[0])).toEqual(["/usr/bin/ssh-keygen", "/usr/bin/ssh"]);
		vi.stubEnv("SSH_AUTH_SOCK", "");
		invoke.mockClear();
		await expect(readViaSsh(pilot, invoke)).rejects.toThrow("SSH agent unavailable");
		expect(invoke).not.toHaveBeenCalled();
	} finally { vi.unstubAllEnvs(); }
});

it("admits only a pinned explicit QA shell and never sends input or a runtime handle", async () => {
 const ipc = fakeShell();
 const child = fakeSsh();
 const launch = vi.fn(() => child.process);
 const raw = { ...data, shells: [{ id: "qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", handle: "private", workingDir: "private" }] };
 const bridge = createSshBridge(async () => JSON.stringify(raw));
 registerSshRead(ipc.ipc, () => ipc.sender, bridge, createSshTerminal(launch));
 const open = ipc.handlers.get("local-ssh:terminal")!;
 expect(await open(ipc.event(), windowsPilot, "qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "shell")).toBeNull();
 expect(await bridge.read(windowsPilot)).toEqual({ ...data, shells: [{ id: "qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" }] });
 expect(await open(ipc.event(), windowsPilot, "qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")).toBeNull();
 expect(await open(ipc.event(), windowsPilot, "foreign", "shell")).toBeNull();
 expect(await open(ipc.event(), target, "qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "shell")).toBeNull();
 expect(await open(ipc.event(), windowsPilot, "qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "shell")).toBe(1);
 expect(child.input).toEqual([JSON.stringify({ shell: "qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", expectHost: data.hostId }) + "\n"]);
 const send = ipc.listeners.get("local-ssh:terminal:send")!;
 send(ipc.event(),1,'{"ch":"terminal","id":"qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","type":"data","data":"bad"}');
 send(ipc.event(),1,'{"ch":"terminal","id":"foreign","type":"open"}');
 send(ipc.event(),1,'{"ch":"terminal","id":"qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","type":"open","cols":80,"rows":24,"role":"primary","force":true}');
 await settled();
 expect(child.input.slice(1)).toEqual(['{"ch":"terminal","id":"qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","type":"open","cols":80,"rows":24}\n']);
 bridge.disconnect();
 expect(await open(ipc.event(), windowsPilot, "qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "shell")).toBeNull();
});

it.each([
 [{ id: "foreign" }],
 [{ id: "qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" }, { id: "qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" }],
 null,
])("refuses forged or malformed shell snapshot %j", async shells => {
 expect(await createSshBridge(async () => JSON.stringify({ ...data, shells })).read(windowsPilot)).toBeNull();
});
it("refuses shell alias colliding with an agent session", async () => {
 const raw = { ...data, sessions:[{id:"qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",projectId:"p"}],shells:[{id:"qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}] };
 expect(await createSshBridge(async()=>JSON.stringify(raw)).read(windowsPilot)).toBeNull();
});

it.each([pilot, windowsPilot])("uses a verified remote input grant once, with exact ready and input frames (%j)", async inputPilot => {
 const shell = fakeShell(), ssh = fakeSsh();
 const grant = { session: "s1", generation: "g1", grantId:"grant1", expiresAt: new Date(Date.now()+60_000).toISOString() };
 const bridge = createSshBridge(async () => JSON.stringify({ ...data, sessions: [{ id: "s1", projectId: "p", isTerminated:false, activity:{state:"active"}, interactive: grant }] }));
 registerSshRead(shell.ipc, () => shell.sender, bridge, createSshTerminal(() => ssh.process));
 const read = shell.handlers.get("local-ssh:read")!, open = shell.handlers.get("local-ssh:terminal")!;
 const send = shell.listeners.get("local-ssh:terminal:send")!;
 await read(shell.event(), inputPilot);
 expect(await open(shell.event(), inputPilot, "unknown", "interactive")).toBeNull();
 expect(await open(shell.event(), inputPilot, "s1", "interactive")).toBe(1);
 expect(ssh.input).toEqual([JSON.stringify({ interactive: grant, expectHost: data.hostId })+"\n"]);
 expect(terminalInvocation(inputPilot, "s1", data.hostId, undefined, false, grant).args.at(-1)).toBe(inputPilot.profile === "windows-pilot" ? 'cmd.exe /d /c call "%USERPROFILE%\\.local\\bin\\superao-qa.cmd" remote-host terminal' : "~/.local/bin/superao-qa remote-host terminal");
 const key = '{"ch":"terminal","id":"s1","type":"data","data":"bg=="}';
 send(shell.event(), 1, key); // no input before the host's exact confirmation
 expect(ssh.input).toHaveLength(1);
 ssh.process.stdout.write('{"ch":"system","type":"ready","generation":"g1"}\n');
 await settled();
 send(shell.event(), 1, key.replace('"s1"','"other"'));
 send(shell.event(), 1, key);
 expect(ssh.input.slice(1)).toEqual([key+'\n']);
 expect(await open(shell.event(), inputPilot, "s1", "interactive")).toBeNull();
 shell.listeners.get("local-ssh:disconnect")!(shell.event());
 expect(ssh.process.kill).toHaveBeenCalled();
 send(shell.event(), 1, key);
 expect(ssh.input).toHaveLength(2);
});

it.each(["did-start-navigation", "render-process-gone", "destroyed", "replacement", "frame replacement", "replacement before output"] as const)("retires a verified worker input stream on %s without forwarding stale keys or output", async reason => {
	const shell = fakeShell(), replacement = fakeShell(), ssh = fakeSsh(), next = fakeSsh();
	let owner = shell.sender;
	const grant = { session: "s1", generation: "g1", grantId: "grant1", expiresAt: new Date(Date.now()+60_000).toISOString() };
	const bridge = createSshBridge(async () => JSON.stringify({ ...data, sessions: [{ id: "s1", projectId: "p", isTerminated: false, activity: { state: "active" }, interactive: grant }] }));
	const launch = vi.fn().mockReturnValueOnce(ssh.process).mockReturnValueOnce(next.process);
	registerSshRead(shell.ipc, () => owner, bridge, createSshTerminal(launch));
	const read = shell.handlers.get("local-ssh:read")!, open = shell.handlers.get("local-ssh:terminal")!, send = shell.listeners.get("local-ssh:terminal:send")!;
	await read(shell.event(), windowsPilot);
	expect(await open(shell.event(), windowsPilot, "s1", "interactive")).toBe(1);
	const ready = '{"ch":"system","type":"ready","generation":"g1"}\n';
	const key = '{"ch":"terminal","id":"s1","type":"data","data":"bg=="}';
	ssh.process.stdout.write(ready);
	await settled();
	send(shell.event(), 1, key);
	expect(ssh.input.slice(1)).toEqual([key+"\n"]);
	vi.mocked(shell.sender.send).mockClear();

	let event = shell.event();
	if (reason === "replacement" || reason === "replacement before output") {
		owner = replacement.sender;
		event = replacement.event();
		if (reason === "replacement before output") {
			ssh.process.stdout.write(ready);
			await settled();
			expect(ssh.process.kill).toHaveBeenCalledTimes(1);
		}
	} else if (reason === "frame replacement") {
		const frame = {} as WebContents["mainFrame"];
		Object.assign(shell.sender, { mainFrame: frame });
		event = shell.event(shell.sender, frame);
	} else {
		shell.lifecycle.emit(reason);
		expect(ssh.process.kill).toHaveBeenCalledTimes(1); // No keypress needed to revoke.
	}

	// New current frame, old frame and late host output may not inherit the grant.
	send(event, 1, key);
	send(shell.event(), 1, key);
	ssh.process.stdout.write(ready);
	await settled();
	expect(ssh.process.kill).toHaveBeenCalledTimes(1);
	expect(ssh.input).toHaveLength(2); // Initial request and the one valid key.
	expect(shell.sender.send).not.toHaveBeenCalled();
	expect(replacement.sender.send).not.toHaveBeenCalled();
	expect(await open(event, windowsPilot, "s1", "interactive")).toBeNull();
	// The ordinary read-only viewer still opens; a late event from the previous
	// renderer cannot close another type of relay or enable typing.
	expect(await open(event, windowsPilot, "s1")).toBe(2);
	shell.lifecycle.emit("did-start-navigation");
	send(event, 2, key);
	expect(next.process.kill).not.toHaveBeenCalled();
	expect(next.input).toHaveLength(1);
});

it.each([pilot, windowsPilot])("does not accept an expired generation (%j)", async inputPilot => {
 const grant = { session: "s1", generation: "g1", grantId:"grant1", expiresAt: new Date(Date.now()-1000).toISOString() };
 const bridge = createSshBridge(async () => JSON.stringify({ ...data, sessions: [{ id: "s1", projectId: "p", isTerminated:false, activity:{state:"active"}, interactive: grant }] }));
 const shell = fakeShell(), launch = vi.fn(() => fakeSsh().process);
 registerSshRead(shell.ipc, () => shell.sender, bridge, createSshTerminal(launch));
 const read = shell.handlers.get("local-ssh:read")!, open = shell.handlers.get("local-ssh:terminal")!;
 await read(shell.event(), inputPilot);
 expect(await open(shell.event(), inputPilot, "s1", "interactive")).toBeNull();
 expect(launch).not.toHaveBeenCalled();
});

it.each([pilot, windowsPilot, target])("refuses an input grant in a read-only Desktop or local profile (%j)", async inputPilot => {
 const grant = { session: "s1", generation: "g1", grantId:"grant1", expiresAt: new Date(Date.now()+60_000).toISOString() };
 const bridge = createSshBridge(async () => JSON.stringify({ ...data, sessions: [{ id: "s1", projectId: "p", isTerminated:false, activity:{state:"active"}, interactive: grant }] }));
 const shell = fakeShell(), launch = vi.fn(() => fakeSsh().process);
 registerSshRead(shell.ipc, () => shell.sender, bridge, createSshTerminal(launch));
 const read = shell.handlers.get("local-ssh:read")!, open = shell.handlers.get("local-ssh:terminal")!;
 vi.stubEnv("AO_TERMINAL_READ_ONLY", "1");
 try {
  expect(await read(shell.event(), inputPilot)).toEqual({ ...data, sessions: [{ id: "s1", projectId: "p", isTerminated:false, activity:{state:"active"} }] });
  expect(await open(shell.event(), inputPilot, "s1", "interactive")).toBeNull();
  expect(launch).not.toHaveBeenCalled();
 } finally { vi.unstubAllEnvs(); }
 if (inputPilot === target) {
  expect(await read(shell.event(), inputPilot)).toEqual({ ...data, sessions: [{ id: "s1", projectId: "p", isTerminated:false, activity:{state:"active"} }] });
  expect(await open(shell.event(), inputPilot, "s1", "interactive")).toBeNull();
 }
});

it("selects a CLI-registered host through the shared catalog and verifies the exact pin", async () => {
	const saved = { ...target, hostId: data.hostId, label: "CLI QA" };
	const catalog = { list: vi.fn(async () => [saved]), register: vi.fn(async () => saved), refresh: vi.fn(async () => saved) };
	const run = vi.fn(async () => JSON.stringify(data));
	const bridge = createSshBridge(run, catalog);
	expect(await bridge.list()).toEqual([saved]);
	expect(await bridge.read(target, data.hostId)).toEqual(data);
	expect(catalog.refresh).toHaveBeenCalledWith(target, data.hostId);
	expect(catalog.register).not.toHaveBeenCalled();
	expect(bridge.pin(target)).toBe(data.hostId);
});

it("does not contact SSH or fall back on unavailable or stale shared catalog", async () => {
	const saved = { ...target, hostId: data.hostId };
	const run = vi.fn(async () => JSON.stringify(data));
	const catalog = { list: vi.fn<() => Promise<typeof saved[]>>().mockRejectedValueOnce(new Error("unavailable")).mockResolvedValueOnce([]), register: vi.fn(async () => saved), refresh: vi.fn(async () => saved) };
	const bridge = createSshBridge(run, catalog);
	expect(await bridge.read(target)).toBeNull();
	expect(await bridge.read(target, data.hostId)).toBeNull();
	expect(run).not.toHaveBeenCalled();
	expect(catalog.register).not.toHaveBeenCalled();
});

it("does not select a host if the Desktop snapshot or daemon acknowledgement disagrees", async () => {
	const saved = { ...target, hostId: data.hostId };
	const other = "h_22222222-2222-2222-2222-222222222222";
	const catalog = { list: vi.fn().mockResolvedValueOnce([saved]).mockResolvedValueOnce([]), register: vi.fn(async () => ({ ...saved, hostId: other })), refresh: vi.fn(async () => saved) };
	const run = vi.fn().mockResolvedValueOnce(JSON.stringify({ ...data, hostId: other })).mockResolvedValueOnce(JSON.stringify(data));
	const bridge = createSshBridge(run, catalog);
	expect(await bridge.read(target, data.hostId)).toBeNull();
	expect(catalog.register).not.toHaveBeenCalled();
	expect(await bridge.read(target)).toBeNull();
	expect(catalog.register).toHaveBeenCalledTimes(1);
	expect(bridge.pin(target)).toBeNull();
});

it("does not recreate a removed catalog pin on refresh", async () => {
	const saved = { ...target, hostId: data.hostId };
	const catalog = { list: vi.fn().mockResolvedValueOnce([saved]).mockResolvedValueOnce([]), register: vi.fn(async () => saved), refresh: vi.fn(async () => saved) };
	const run = vi.fn(async () => JSON.stringify(data));
	const bridge = createSshBridge(run, catalog);
	expect(await bridge.read(target)).toEqual(data);
	expect(await bridge.read(target)).toBeNull();
	expect(run).toHaveBeenCalledTimes(1);
	expect(catalog.refresh).toHaveBeenCalledTimes(1);
	expect(catalog.register).not.toHaveBeenCalled();
});

it("does not re-add a host removed by CLI while the Desktop SSH read is in flight", async () => {
	const saved = { ...target, hostId: data.hostId };
	let hosts = [saved];
	const catalog = {
		list: vi.fn(async () => [...hosts]),
		register: vi.fn(async () => { hosts = [saved]; return saved; }),
		refresh: vi.fn(async () => {
			if (!hosts.length) throw new Error("host removed");
			return saved;
		}),
	};
	const run = vi.fn(async () => { hosts = []; return JSON.stringify(data); });
	const bridge = createSshBridge(run, catalog);
	expect(await bridge.read(target, data.hostId)).toBeNull();
	expect(run).toHaveBeenCalledTimes(1);
	expect(catalog.refresh).toHaveBeenCalledWith(target, data.hostId);
	expect(catalog.register).not.toHaveBeenCalled();
	expect(await bridge.list()).toEqual([]);
	expect(bridge.pin(target)).toBeNull();
});

it("registers only a first explicit connection to an unregistered target", async () => {
	const saved = { ...target, hostId: data.hostId };
	const catalog = { list: vi.fn(async () => []), register: vi.fn(async () => saved), refresh: vi.fn() };
	const bridge = createSshBridge(async () => JSON.stringify(data), catalog);
	expect(await bridge.read(target)).toEqual(data);
	expect(catalog.register).toHaveBeenCalledWith(target, data.hostId);
	expect(catalog.refresh).not.toHaveBeenCalled();
});

it("retains three independently verified remote targets across catalog-backed reconnect, rejects stale profile and disconnects only one", async () => {
 const targets = [pilot, {...windowsPilot,host:"windows.example.invalid"}, {...pilot,host:"vps.example.invalid"}];
 const ids = [data.hostId,"h_22222222-2222-2222-2222-222222222222","h_33333333-3333-3333-3333-333333333333"];
 let rows=targets.map((target,i)=>({...target,hostId:ids[i]}));
 const catalog={list:vi.fn(async()=>rows),register:vi.fn(),refresh:vi.fn(async (target)=>rows.find(r=>r.host===target.host)!),remove:vi.fn(async hostId=>{rows=rows.filter(r=>r.hostId!==hostId);return true;})};
 const run=vi.fn(async (target)=>JSON.stringify({...data,hostId:ids[targets.findIndex(t=>t.host===target.host)],sessions:[{id:"same",projectId:"p"}]}));
 const bridge=createSshBridge(run,catalog);
 await Promise.all(targets.map((target,i)=>bridge.read(target,ids[i])));
 for(const target of targets) expect(bridge.sessionFor(target,"same")?.id).toBe("same");
 bridge.disconnect(targets[1]);
 expect(bridge.sessionFor(targets[1],"same")).toBeUndefined();
 expect(bridge.sessionFor(targets[0],"same")).toBeDefined();
 expect(bridge.sessionFor(targets[2],"same")).toBeDefined();
 expect(await bridge.read({...targets[0],profile:"windows-pilot"},ids[0])).toBeNull();
 expect(await bridge.read(targets[1],ids[1])).toBeTruthy();
 expect(await bridge.forget(targets[1],ids[1])).toBe(true);
 expect(await bridge.read(targets[1],ids[1])).toBeNull();
 expect(await bridge.list()).toHaveLength(2);
 expect(bridge.sessionFor(targets[2],"same")).toBeDefined();
 // A catalog entry removed via another client cannot keep stale session authority.
 rows=rows.filter(r=>r.hostId!==ids[0]);
 await bridge.list();
 expect(bridge.sessionFor(targets[0],"same")).toBeUndefined();
 expect(bridge.sessionFor(targets[2],"same")).toBeDefined();
 expect(await bridge.read(targets[0],ids[0])).toBeNull();
});

it("rejects duplicate IDs within one verified host while a different host remains usable",async()=>{
 const bridge=createSshBridge(async t=>JSON.stringify({...data,hostId:t.host===pilot.host?data.hostId:"h_22222222-2222-2222-2222-222222222222",projects:t.host===pilot.host?[{id:"p",name:"P"},{id:"p",name:"Q"}]:data.projects,sessions:[{id:"same",projectId:"p"}]}));
 const second={...pilot,host:"vps.example.invalid"};
 expect(await bridge.read(second)).toBeTruthy();
 expect(await bridge.read(pilot)).toBeNull();
 expect(bridge.sessionFor(second,"same")).toBeDefined();
});

it.each(["project", "session"])("clears only an ambiguous %s snapshot without losing either host pin", async kind => {
	const second = { ...pilot, host: "vps.example.invalid" };
	const otherId = "h_22222222-2222-2222-2222-222222222222";
	const valid = { ...data, projects: [...data.projects, { id: "q", name: "demo" }], sessions: [{ id: "same", projectId: "p" }] };
	const other = { ...valid, hostId: otherId, sessions: [{ id: "same", projectId: "q" }] };
	let snapshot = valid;
	const saved = [{ ...pilot, hostId: data.hostId }, { ...second, hostId: otherId }];
	const catalog = {
		list: vi.fn(async () => saved),
		register: vi.fn(async () => saved[0]),
		refresh: vi.fn(async (t: { host: string }) => saved.find(row => row.host === t.host)!),
		remove: vi.fn(async () => true),
	};
	const run = vi.fn(async (t: { host: string }) => JSON.stringify(t.host === pilot.host ? snapshot : other));
	const bridge = createSshBridge(run, catalog);
	expect(await bridge.read(pilot, data.hostId)).toEqual(valid);
	expect(await bridge.read(second, otherId)).toEqual(other);
	expect(bridge.sessionFor(pilot, "same")).toEqual(valid.sessions[0]);
	expect(bridge.sessionFor(second, "same")).toEqual(other.sessions[0]);
	expect(catalog.refresh).toHaveBeenCalledTimes(2);

	snapshot = kind === "project"
		? { ...valid, projects: [...valid.projects, { id: "p", name: "duplicate" }] }
		: { ...valid, sessions: [...valid.sessions, { id: "same", projectId: "q" }] };
	expect(await bridge.read(pilot, data.hostId)).toBeNull();
	expect(bridge.sessionFor(pilot, "same")).toBeUndefined();
	expect(bridge.pin(pilot)).toBe(data.hostId);
	expect(bridge.sessionFor(second, "same")).toEqual(other.sessions[0]);
	expect(bridge.pin(second)).toBe(otherId);
	expect(catalog.refresh).toHaveBeenCalledTimes(2);
	expect(catalog.register).not.toHaveBeenCalled();
	expect(catalog.remove).not.toHaveBeenCalled();

	snapshot = valid;
	expect(await bridge.read(pilot, data.hostId)).toEqual(valid);
	expect(bridge.sessionFor(pilot, "same")).toEqual(valid.sessions[0]);
	expect(bridge.sessionFor(second, "same")).toEqual(other.sessions[0]);
	expect(bridge.pin(pilot)).toBe(data.hostId);
	expect(bridge.pin(second)).toBe(otherId);
	expect(catalog.refresh).toHaveBeenCalledTimes(3);
	expect(catalog.register).not.toHaveBeenCalled();
	expect(catalog.remove).not.toHaveBeenCalled();
	expect(run).toHaveBeenCalledTimes(4);
});

it("disconnection of a different target cannot close the selected host terminal",()=>{
 const child=fakeSsh(),terminal=createSshTerminal(()=>child.process);
 const id=terminal.connect(terminalInvocation(pilot,"s1",data.hostId),()=>{});
 terminal.closeConnection({...pilot,host:"other.invalid"});
 expect(child.process.kill).not.toHaveBeenCalled();
 terminal.closeConnection(pilot);
 expect(child.process.kill).toHaveBeenCalledTimes(1);
 terminal.close(id,true);
 expect(child.process.kill).toHaveBeenCalledTimes(1);
});

 it("allows explicit ephemeral refresh only for its previously verified immutable pin",async()=>{
 const run=vi.fn(async()=>JSON.stringify(data));
 const bridge=createSshBridge(run);
 expect(await bridge.read(pilot,data.hostId)).toBeNull();expect(run).not.toHaveBeenCalled();
 expect(await bridge.read(pilot)).toBeTruthy();
 expect(await bridge.read(pilot,data.hostId)).toBeTruthy();
 expect(await bridge.read(pilot,"h_22222222-2222-2222-2222-222222222222")).toBeNull();
 expect(run).toHaveBeenCalledTimes(2);
 });

it("legacy capability facts never reach selected IPC authority or start SSH terminal", async () => {
 const shape = [
  {activity:{state:"exited"}},
  {isTerminated:null,activity:{state:"exited"}},
  {isTerminated:"false",activity:{state:"exited"}},
  {isTerminated:false},
  {isTerminated:false,activity:null},
  {isTerminated:false,activity:{state:"unknown"}},
 ];
 for (const mode of ["manual","interactive"] as const) {
  for (const facts of shape) {
   const capability = mode==="manual" ? {manual:{worker:"s1",generation:"g1",start:true}} : {interactive:{session:"s1",generation:"g1",grantId:"grant1",expiresAt:new Date(Date.now()+60_000).toISOString()}};
   const selectedTarget=mode==="manual"?target:pilot;
   const shell=fakeShell();
   const bridge=createSshBridge(async()=>JSON.stringify({...data,sessions:[{id:"s1",projectId:"p",...facts,...capability}]}));
   const launch=vi.fn(()=>fakeSsh().process);
   registerSshRead(shell.ipc,()=>shell.sender,bridge,createSshTerminal(launch));
   const read=shell.handlers.get("local-ssh:read")!,open=shell.handlers.get("local-ssh:terminal")!;
   expect(await read(shell.event(),selectedTarget)).not.toBeNull();
   expect(bridge.sessionFor(selectedTarget,"s1")?.manual).toBeUndefined();
   expect(bridge.sessionFor(selectedTarget,"s1")?.interactive).toBeUndefined();
   expect(await open(shell.event(),selectedTarget,"s1",mode)).toBeNull();
   expect(launch).not.toHaveBeenCalled();
  }
 }
});

it("refuses direct ordinary IPC terminal open for known exited activity while readiness is checking",async()=>{
 const shell=fakeShell(),launch=vi.fn(()=>fakeSsh().process);
 const bridge=createSshBridge(async()=>JSON.stringify({...data,sessions:[{id:"s1",projectId:"p",statusReadiness:"checking",isTerminated:false,activity:{state:"exited"}}]}));
 registerSshRead(shell.ipc,()=>shell.sender,bridge,createSshTerminal(launch));
 const read=shell.handlers.get("local-ssh:read")!,open=shell.handlers.get("local-ssh:terminal")!;
 expect(await read(shell.event(),pilot)).not.toBeNull();
 expect(await open(shell.event(),pilot,"s1")).toBeNull();
 expect(launch).not.toHaveBeenCalled();
});

it("reports only canonical selected-target SSH diagnostics, including the observed banner timeout", async () => {
 vi.stubEnv("SSH_AUTH_SOCK","/fixture/agent");
 try {
  const invoke=vi.fn();
  const bridge=createSshBridge(t=>readViaSsh(t,invoke));
  const banner=`Connection timed out during banner exchange\nConnection to ${pilot.host} port ${pilot.port} timed out`;
  const single=[
   `ssh: connect to host ${pilot.host} port ${pilot.port}: Operation timed out`,
   `ssh: connect to host ${pilot.host} port ${pilot.port}: Connection timed out`,
   `ssh: connect to host ${pilot.host} port ${pilot.port}: Connection refused`,
   `ssh: connect to host ${pilot.host} port ${pilot.port}: No route to host`,
   `ssh: connect to host ${pilot.host} port ${pilot.port}: Network is unreachable`,
   `ssh: connect to host ${pilot.host} port ${pilot.port}: Operation not permitted`,
   `ssh: Could not resolve hostname ${pilot.host}: nodename nor servname provided, or not known`,
   `ssh: Could not resolve hostname ${pilot.host}: Name or service not known`,
   `ssh: Could not resolve hostname ${pilot.host}: Temporary failure in name resolution`,
   `${pilot.user}@${pilot.host}: Permission denied (publickey).`,
   "Host key verification failed.",
   `Connection to ${pilot.host} port ${pilot.port} timed out`,
  ];
  for (const details of [banner,...single]) {
   invoke.mockReset().mockResolvedValueOnce({stdout:"trusted",stderr:""}).mockRejectedValueOnce({code:255,stderr:details.replaceAll("\n","\r\n")+"\r\n",stdout:"PRIVATE",message:"PRIVATE argv"});
   expect(await bridge.read(pilot)).toBeNull();
   expect(bridge.getFailure(pilot)).toEqual({kind:"diagnostic",stage:"ssh",exitCode:255,details});
   expect(invoke.mock.calls.map(x=>x[0])).toEqual(["/usr/bin/ssh-keygen","/usr/bin/ssh"]);
  }
  for(const stderr of ["", "PRIVATE", "x".repeat(4097), banner.replace(pilot.host,"wrong.invalid"), banner.replace(`port ${pilot.port}`,"port 65534"), "Connection timed out during banner exchange", single[0]+"\nPRIVATE", single[0]+"\nssh: connect to host other.invalid port 22: Connection refused"]) {
   invoke.mockReset().mockResolvedValueOnce({stdout:"trusted",stderr:""}).mockRejectedValueOnce({code:255,stderr,stdout:"PRIVATE"});
   expect(await bridge.read(pilot)).toBeNull();
   expect(bridge.getFailure(pilot)).toBe("unverified");
  }
  invoke.mockReset().mockResolvedValueOnce({stdout:"trusted",stderr:""}).mockRejectedValueOnce({code:1,stderr:single[0]});
  expect(await bridge.read(pilot)).toBeNull();expect(bridge.getFailure(pilot)).toBe("unverified");
 } finally {vi.unstubAllEnvs();}
});

it("reports missing known_hosts evidence with redacted path and never probes the agent",async()=>{
 vi.stubEnv("SSH_AUTH_SOCK","/fixture/agent");
 try {
  const invoke=vi.fn(),bridge=createSshBridge(t=>readViaSsh(t,invoke));
  const knownHosts=snapshotInvocation(pilot).knownHosts;
  for(const [code,stderr,details] of [
   [255,`Cannot stat ${knownHosts}: No such file or directory\n`,"Cannot stat ~/.ssh/known_hosts: No such file or directory"],
   [255,`Cannot stat ${knownHosts}: Permission denied\n`,"Cannot stat ~/.ssh/known_hosts: Permission denied"],
   [1,"","Host key not found in ~/.ssh/known_hosts."],
  ] as const){
   invoke.mockReset().mockRejectedValueOnce({code,stderr,message:"PRIVATE",stdout:"PRIVATE"});
   expect(await bridge.read(pilot)).toBeNull();
   expect(bridge.getFailure(pilot)).toEqual({kind:"diagnostic",stage:"ssh-keygen",exitCode:code,details});
   expect(invoke.mock.calls.map(x=>x[0])).toEqual(["/usr/bin/ssh-keygen"]);
  }
  invoke.mockReset().mockRejectedValueOnce({code:255,stderr:`Cannot stat /other/private: No such file or directory`});
  expect(await bridge.read(pilot)).toBeNull();expect(bridge.getFailure(pilot)).toBe("unverified");
  vi.stubEnv("SSH_AUTH_SOCK","");
  invoke.mockClear();
  expect(await bridge.read(pilot)).toBeNull();expect(bridge.getFailure(pilot)).toBe("agent-unavailable");expect(invoke).not.toHaveBeenCalled();
 } finally {vi.unstubAllEnvs();}
});

it("clears diagnostics on retry/disconnect and fences late failures by exact target generation",async()=>{
 vi.stubEnv("SSH_AUTH_SOCK","/fixture/agent");
 try {
  const invoke=vi.fn(),bridge=createSshBridge(t=>readViaSsh(t,invoke));
  const other={...pilot,host:"other.invalid"};
  const refused=(t:typeof pilot)=>`ssh: connect to host ${t.host} port ${t.port}: Connection refused`;
  for(const t of [pilot,other]){
   invoke.mockResolvedValueOnce({stdout:"trusted",stderr:""}).mockRejectedValueOnce({code:255,stderr:refused(t)});
   expect(await bridge.read(t)).toBeNull();
  }
  expect(bridge.getFailure(pilot)).toMatchObject({details:refused(pilot)});
  expect(bridge.getFailure(other)).toMatchObject({details:refused(other)});
  const pending=Promise.withResolvers<{stdout:string;stderr:string}>();
  invoke.mockResolvedValueOnce({stdout:"trusted",stderr:""}).mockReturnValueOnce(pending.promise);
  const retry=bridge.read(pilot);
  expect(bridge.getFailure(pilot)).toBeNull();
  await vi.waitFor(()=>expect(invoke).toHaveBeenCalledTimes(6));
  bridge.disconnect(pilot);
  pending.reject({code:255,stderr:refused(pilot)});
  expect(await retry).toBeNull();
  expect(bridge.getFailure(pilot)).toBeNull();
  expect(bridge.getFailure(other)).toMatchObject({details:refused(other)});
  bridge.disconnect();
  expect(bridge.getFailure(other)).toBeNull();
 } finally {vi.unstubAllEnvs();}
});

it("does not invent an Electron SSH diagnostic when the independent Go catalog check refuses",async()=>{
 vi.stubEnv("SSH_AUTH_SOCK","/fixture/agent");
 try {
  const invoke=vi.fn().mockResolvedValueOnce({stdout:"trusted",stderr:""}).mockResolvedValueOnce({stdout:JSON.stringify(data),stderr:""});
  const catalog={list:vi.fn(async()=>[]),register:vi.fn(async()=>{throw new Error("catalog refused");}),refresh:vi.fn(async()=>{throw new Error("catalog refused");})};
  const bridge=createSshBridge(t=>readViaSsh(t,invoke),catalog);
  expect(await bridge.read(pilot)).toBeNull();
  expect(bridge.getFailure(pilot)).toBe("unverified");
  expect(invoke.mock.calls.map(x=>x[0])).toEqual(["/usr/bin/ssh-keygen","/usr/bin/ssh"]);
 } finally {vi.unstubAllEnvs();}
});

it("never displays a previous profile's failure for a busy reconnect to the same endpoint",async()=>{
 vi.stubEnv("SSH_AUTH_SOCK","/fixture/agent");
 try {
  const invoke=vi.fn(),bridge=createSshBridge(t=>readViaSsh(t,invoke));
  const refused=`ssh: connect to host ${pilot.host} port ${pilot.port}: Connection refused`;
  invoke.mockResolvedValueOnce({stdout:"trusted",stderr:""}).mockRejectedValueOnce({code:255,stderr:refused});
  expect(await bridge.read(windowsPilot)).toBeNull();
  expect(bridge.getFailure(windowsPilot)).toMatchObject({details:refused});
  const pending=Promise.withResolvers<{stdout:string;stderr:string}>();
  invoke.mockResolvedValueOnce({stdout:"trusted",stderr:""}).mockReturnValueOnce(pending.promise);
  const retry=bridge.read(pilot);
  expect(await bridge.read(windowsPilot)).toBeNull();
  expect(bridge.getFailure(windowsPilot)).toBeNull();
  bridge.disconnect(pilot);
  pending.reject({code:255,stderr:refused});
  expect(await retry).toBeNull();
  expect(bridge.getFailure(pilot)).toBeNull();
 } finally {vi.unstubAllEnvs();}
});

it("authorizes a Windows standalone shell only after one native warning and exact ready/open", async () => {
	const shell = fakeShell(), ssh = fakeSsh(), launch = vi.fn(() => ssh.process);
	const alias = "qa-shell-" + "a".repeat(64), generation = "shell-input-" + "b".repeat(64);
	const bridge = createSshBridge(async () => JSON.stringify({ ...data, shells: [{ id: alias, inputGeneration: generation }] }));
	const confirm = vi.fn(async () => true);
	registerSshRead(shell.ipc, () => shell.sender, bridge, createSshTerminal(launch), confirm);
	const read = shell.handlers.get("local-ssh:read")!, authorize = shell.handlers.get("local-ssh:shell-input-authorize")!, open = shell.handlers.get("local-ssh:terminal")!, send = shell.listeners.get("local-ssh:terminal:send")!;
	expect(await authorize(shell.event(), windowsPilot, alias)).toBe(false);
	await read(shell.event(), windowsPilot);
	expect(await open(shell.event(), windowsPilot, alias, "shell-input")).toBeNull();
	expect(await authorize(shell.event({}, {}), windowsPilot, alias)).toBe(false);
	expect(await authorize(shell.event(), windowsPilot, alias)).toBe(true);
	expect(confirm).toHaveBeenCalledExactlyOnceWith(windowsPilot);
	expect(await open(shell.event(), windowsPilot, alias, "shell-input")).toBe(1);
	expect(await open(shell.event(), windowsPilot, alias, "shell-input")).toBeNull();
	expect(launch).toHaveBeenCalledTimes(1);
	expect(ssh.input).toEqual([JSON.stringify({ shellInput: { shell: alias, generation }, expectHost: data.hostId }) + "\n"]);
	const input = JSON.stringify({ ch: "terminal", id: alias, type: "data", data: "aGk=" });
	const openFrame = JSON.stringify({ ch: "terminal", id: alias, type: "open", cols: 80, rows: 24, force: true });
	send(shell.event(), 1, input);
	send(shell.event(), 1, openFrame);
	expect(ssh.input).toHaveLength(1);
	ssh.process.stdout.write(JSON.stringify({ ch: "system", type: "ready", generation }) + "\n");
	await settled();
	send(shell.event(), 1, input);
	expect(ssh.input).toHaveLength(1);
	send(shell.event(), 1, openFrame);
	send(shell.event(), 1, openFrame);
	send(shell.event(), 1, JSON.stringify({ ch: "terminal", id: alias, type: "resize", cols: 90, rows: 25, force: true }));
	send(shell.event(), 1, input);
	expect(ssh.input).toHaveLength(2); // Sending open is not an opened receipt.
	ssh.process.stdout.write(JSON.stringify({ ch: "terminal", id: "qa-shell-" + "c".repeat(64), type: "opened" }) + "\n");
	await settled();
	send(shell.event(), 1, input);
	expect(ssh.input).toHaveLength(2);
	ssh.process.stdout.write(JSON.stringify({ ch: "terminal", id: alias, type: "opened" }) + "\n");
	await settled();
	send(shell.event(), 1, input);
	expect(ssh.input.slice(1)).toEqual([
		JSON.stringify({ ch: "terminal", id: alias, type: "open", cols: 0, rows: 0 }) + "\n",
		input + "\n",
	]);
	shell.listeners.get("local-ssh:shell-input-cancel")!(shell.event(), windowsPilot);
	expect(ssh.process.kill).toHaveBeenCalledTimes(1);
	send(shell.event(), 1, input);
	expect(ssh.input).toHaveLength(3);
});

it("does not grant legacy shells and invalidates a delayed native warning on refresh", async () => {
	const shell = fakeShell(), launch = vi.fn(() => fakeSsh().process);
	const alias = "qa-shell-" + "a".repeat(64), generation = "shell-input-" + "b".repeat(64);
	let rows: {id:string;inputGeneration?:string}[] = [{ id: alias }];
	const bridge = createSshBridge(async () => JSON.stringify({ ...data, shells: rows }));
	let resolveWarning!: (accepted: boolean) => void;
	const pending = new Promise<boolean>(resolve => { resolveWarning = resolve; });
	const confirm = vi.fn(() => pending);
	registerSshRead(shell.ipc, () => shell.sender, bridge, createSshTerminal(launch), confirm);
	const read = shell.handlers.get("local-ssh:read")!, authorize = shell.handlers.get("local-ssh:shell-input-authorize")!, open = shell.handlers.get("local-ssh:terminal")!;
	await read(shell.event(), windowsPilot);
	expect(await authorize(shell.event(), windowsPilot, alias)).toBe(false);
	expect(confirm).not.toHaveBeenCalled();
	rows = [{ id: alias, inputGeneration: generation }];
	await read(shell.event(), windowsPilot);
	const warning = authorize(shell.event(), windowsPilot, alias);
	expect(confirm).toHaveBeenCalledTimes(1);
	await read(shell.event(), windowsPilot);
	resolveWarning(true);
	expect(await warning).toBe(false);
	expect(await open(shell.event(), windowsPilot, alias, "shell-input")).toBeNull();
	expect(launch).not.toHaveBeenCalled();
});

it("does not allow a cancelled native warning or a wrong ready generation to release shell input", async () => {
	const shell = fakeShell(), ssh = fakeSsh(), launch = vi.fn(() => ssh.process);
	const alias = "qa-shell-" + "a".repeat(64), generation = "shell-input-" + "b".repeat(64);
	const bridge = createSshBridge(async () => JSON.stringify({ ...data, shells: [{ id: alias, inputGeneration: generation }] }));
	const confirm = vi.fn().mockResolvedValueOnce(false).mockResolvedValueOnce(true);
	registerSshRead(shell.ipc, () => shell.sender, bridge, createSshTerminal(launch), confirm);
	const authorize = shell.handlers.get("local-ssh:shell-input-authorize")!, open = shell.handlers.get("local-ssh:terminal")!, send = shell.listeners.get("local-ssh:terminal:send")!;
	await bridge.read(windowsPilot);
	expect(await authorize(shell.event(), windowsPilot, alias)).toBe(false);
	expect(await open(shell.event(), windowsPilot, alias, "shell-input")).toBeNull();
	expect(await authorize(shell.event(), windowsPilot, alias)).toBe(true);
	expect(await open(shell.event(), windowsPilot, alias, "shell-input")).toBe(1);
	ssh.process.stdout.write(JSON.stringify({ch:"system",type:"ready",generation:"shell-input-"+"c".repeat(64)})+"\n");
	await settled();
	send(shell.event(),1,JSON.stringify({ch:"terminal",id:alias,type:"open"}));
	send(shell.event(),1,JSON.stringify({ch:"terminal",id:alias,type:"data",data:"aGk="}));
	expect(ssh.process.kill).toHaveBeenCalledTimes(1);
	expect(ssh.input).toHaveLength(1);
});

it("switching verified hosts cannot reuse an old warning, ready receipt, or human input for the same shell alias", async () => {
	const shell = fakeShell(), firstB = fakeSsh(), sshA = fakeSsh(), secondB = fakeSsh();
	const launch = vi.fn().mockReturnValueOnce(firstB.process).mockReturnValueOnce(sshA.process).mockReturnValueOnce(secondB.process);
	const alias = "qa-shell-" + "a".repeat(64), generation = "shell-input-" + "b".repeat(64);
	const hostA = windowsPilot, hostB = { ...windowsPilot, host: "other.example.invalid" };
	const hostBId = "h_22222222-2222-2222-2222-222222222222";
	const bridge = createSshBridge(async selected => JSON.stringify({ ...data, hostId: selected.host === hostA.host ? data.hostId : hostBId, shells: [{ id: alias, inputGeneration: generation }] }));
	let resolveWarning!: (accepted: boolean) => void;
	const pending = new Promise<boolean>(resolve => { resolveWarning = resolve; });
	const confirm = vi.fn().mockReturnValueOnce(pending).mockResolvedValueOnce(true);
	registerSshRead(shell.ipc, () => shell.sender, bridge, createSshTerminal(launch), confirm);
	const read = shell.handlers.get("local-ssh:read")!, authorize = shell.handlers.get("local-ssh:shell-input-authorize")!, open = shell.handlers.get("local-ssh:terminal")!, send = shell.listeners.get("local-ssh:terminal:send")!;
	await read(shell.event(), hostA);
	await read(shell.event(), hostB);
	const delayedA = authorize(shell.event(), hostA, alias);
	expect(await open(shell.event(), hostB, alias, "shell")).toBe(1);
	resolveWarning(true);
	expect(await delayedA).toBe(false);
	expect(await open(shell.event(), hostB, alias, "shell-input")).toBeNull();
	expect(await open(shell.event(), hostA, alias, "shell-input")).toBeNull();
	expect(await authorize(shell.event(), hostA, alias)).toBe(true);
	expect(await open(shell.event(), hostA, alias, "shell-input")).toBe(2);
	const ready = JSON.stringify({ ch: "system", type: "ready", generation }) + "\n";
	const opened = JSON.stringify({ ch: "terminal", id: alias, type: "opened" }) + "\n";
	const openFrame = JSON.stringify({ ch: "terminal", id: alias, type: "open" });
	const input = JSON.stringify({ ch: "terminal", id: alias, type: "data", data: "aGk=" });
	sshA.process.stdout.write(ready);
	await settled();
	send(shell.event(), 2, openFrame);
	sshA.process.stdout.write(opened);
	await settled();
	send(shell.event(), 2, input);
	send(shell.event(), 2, input);
	expect(sshA.input.slice(2)).toEqual([input + "\n", input + "\n"]);
	expect(confirm).toHaveBeenCalledTimes(2); // Not once per keystroke.
	expect(await open(shell.event(), hostB, alias, "shell")).toBe(3);
	expect(sshA.process.kill).toHaveBeenCalledTimes(1); // Local SSH relay only.
	expect(sshA.input).toHaveLength(4); // No remote Close/force/stop frame.
	sshA.process.stdout.write(ready + opened);
	await settled();
	send(shell.event(), 2, input);
	send(shell.event(), 3, input);
	expect(sshA.input).toHaveLength(4);
	expect(secondB.input).toEqual([JSON.stringify({ shell: alias, expectHost: hostBId }) + "\n"]);
	expect(await open(shell.event(), hostB, alias, "shell-input")).toBeNull();
	expect(launch).toHaveBeenCalledTimes(3);
});

it("a native warning and its consumed shell-input relay cannot survive renderer reload or owner replacement", async () => {
	const shell = fakeShell(), replacement = fakeShell(), ssh = fakeSsh();
	let owner = shell.sender;
	const launch = vi.fn(() => ssh.process);
	const alias = "qa-shell-" + "a".repeat(64), generation = "shell-input-" + "b".repeat(64);
	const bridge = createSshBridge(async () => JSON.stringify({ ...data, shells: [{ id: alias, inputGeneration: generation }] }));
	let resolveWarning!: (accepted: boolean) => void;
	const pending = new Promise<boolean>(resolve => { resolveWarning = resolve; });
	const confirm = vi.fn().mockReturnValueOnce(pending).mockResolvedValue(true);
	registerSshRead(shell.ipc, () => owner, bridge, createSshTerminal(launch), confirm);
	const read = shell.handlers.get("local-ssh:read")!, authorize = shell.handlers.get("local-ssh:shell-input-authorize")!, open = shell.handlers.get("local-ssh:terminal")!, send = shell.listeners.get("local-ssh:terminal:send")!;
	await read(shell.event(), windowsPilot);
	const delayed = authorize(shell.event(), windowsPilot, alias);
	shell.lifecycle.emit("did-start-navigation");
	resolveWarning(true);
	expect(await delayed).toBe(false);
	expect(await open(shell.event(), windowsPilot, alias, "shell-input")).toBeNull();
	expect(await authorize(shell.event(), windowsPilot, alias)).toBe(true);
	owner = replacement.sender;
	expect(await open(replacement.event(), windowsPilot, alias, "shell-input")).toBeNull();
	expect(await authorize(replacement.event(), windowsPilot, alias)).toBe(true);
	replacement.lifecycle.emit("did-start-navigation");
	expect(await open(replacement.event(), windowsPilot, alias, "shell-input")).toBeNull();
	expect(await authorize(replacement.event(), windowsPilot, alias)).toBe(true);
	expect(await open(replacement.event(), windowsPilot, alias, "shell-input")).toBe(1);
	replacement.lifecycle.emit("render-process-gone");
	send(replacement.event(), 1, JSON.stringify({ ch: "terminal", id: alias, type: "data", data: "aGk=" }));
	expect(ssh.process.kill).toHaveBeenCalledTimes(1);
	expect(ssh.input).toHaveLength(1);
	expect(launch).toHaveBeenCalledTimes(1);
});

it.each(["removed", "rotated", "wrong host", "failed", "changed profile"])("closes only a plain shell on an authoritative %s refresh", async reason => {
	const ipc = fakeShell(), first = fakeSsh(), second = fakeSsh();
	const launch = vi.fn().mockReturnValueOnce(first.process).mockReturnValueOnce(second.process);
	const alias = "qa-shell-" + "a".repeat(64), hostB = { ...windowsPilot, host: "other.example.invalid" };
	const bId = "h_22222222-2222-2222-2222-222222222222";
	const snapshot = { ...data, shells: [{ id: alias }] };
	const run = vi.fn(async (selected: { host: string }) => JSON.stringify(selected.host === hostB.host ? { ...snapshot, hostId: bId } : snapshot));
	const bridge = createSshBridge(run);
	registerSshRead(ipc.ipc, () => ipc.sender, bridge, createSshTerminal(launch));
	const read = ipc.handlers.get("local-ssh:read")!, open = ipc.handlers.get("local-ssh:terminal")!;
	await read(ipc.event(), windowsPilot);
	expect(await open(ipc.event(), windowsPilot, alias, "shell")).toBe(1);
	const marker = JSON.stringify({ ch: "terminal", id: alias, type: "data", data: "UUE=" });
	let release!: (raw: string) => void;
	const held = new Promise<string>(resolve => { release = resolve; });
	run.mockReturnValueOnce(held);
	const refreshing = read(ipc.event(), windowsPilot);
	expect(await read(ipc.event(), windowsPilot)).toBeNull(); // busy, not a completed refresh
	run.mockRejectedValueOnce(new Error("unreachable"));
	expect(await read(ipc.event(), hostB)).toBeNull();
	expect(first.process.kill).not.toHaveBeenCalled();
	first.process.stdout.write(marker + "\n");
	await settled();
	expect(ipc.sender.send).toHaveBeenLastCalledWith("local-ssh:terminal:1", marker, undefined);
	release(JSON.stringify(snapshot));
	expect(await refreshing).toEqual(snapshot);
	expect(first.process.kill).not.toHaveBeenCalled(); // same verified alias
	if (reason === "failed") run.mockRejectedValueOnce(new Error("unreachable"));
	else if (reason !== "changed profile") run.mockResolvedValueOnce(JSON.stringify(reason === "removed" ? data : reason === "rotated" ? { ...snapshot, shells: [{ id: "qa-shell-" + "b".repeat(64) }] } : { ...snapshot, hostId: bId }));
	const completed = await read(ipc.event(), reason === "changed profile" ? pilot : windowsPilot);
	if (reason === "changed profile") expect(completed).toEqual(snapshot);
	expect(first.process.kill).toHaveBeenCalledTimes(1);
	expect(ipc.sender.send).toHaveBeenLastCalledWith("local-ssh:terminal:1", null, undefined);
	expect(await open(ipc.event(), windowsPilot, alias, "shell")).toBeNull();
	await read(ipc.event(), hostB);
	expect(await open(ipc.event(), hostB, alias, "shell")).toBe(2);
	first.process.stdout.end(marker + "\n");
	first.exit(0);
	await settled();
	expect(ipc.sender.send).toHaveBeenCalledTimes(2);
	expect(second.process.kill).not.toHaveBeenCalled();
	ipc.listeners.get("local-ssh:disconnect")!(ipc.event(), hostB);
});

it("closes a plain shell when an authoritative catalog list removes its saved host only", async () => {
	const ipc = fakeShell(), child = fakeSsh();
	const alias = "qa-shell-" + "a".repeat(64), saved = { ...windowsPilot, hostId: data.hostId };
	const snapshot = { ...data, shells: [{ id: alias }] };
	let rows = [saved];
	const catalog = { list: vi.fn(async () => rows), register: vi.fn(async () => saved), refresh: vi.fn(async () => saved) };
	const bridge = createSshBridge(async () => JSON.stringify(snapshot), catalog);
	registerSshRead(ipc.ipc, () => ipc.sender, bridge, createSshTerminal(() => child.process));
	const read = ipc.handlers.get("local-ssh:read")!, open = ipc.handlers.get("local-ssh:terminal")!, list = ipc.handlers.get("local-ssh:catalog")!;
	await read(ipc.event(), windowsPilot, data.hostId);
	expect(await open(ipc.event(), windowsPilot, alias, "shell")).toBe(1);
	expect(await list(ipc.event())).toEqual([saved]);
	expect(child.process.kill).not.toHaveBeenCalled();
	rows = [];
	expect(await list(ipc.event())).toEqual([]);
	expect(child.process.kill).toHaveBeenCalledTimes(1);
	expect(ipc.sender.send).toHaveBeenLastCalledWith("local-ssh:terminal:1", null, undefined);
	expect(await open(ipc.event(), windowsPilot, alias, "shell")).toBeNull();
});
