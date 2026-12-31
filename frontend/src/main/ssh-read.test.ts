import { PassThrough } from "node:stream";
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
	const sender = { isDestroyed: () => false, send: vi.fn(), mainFrame } as unknown as WebContents;
	return {
		handlers, listeners, sender, ipc,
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
	const run = vi.fn(async () => JSON.stringify({ ...data, sessions: [{ id: "s1", projectId: "p", manual }] }));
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
	run.mockResolvedValueOnce(JSON.stringify({ ...data, sessions: [{ id: "s2", projectId: "p", manual }] }));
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
			{ id: "s1", projectId: "p", manual: { worker: "s1", generation: "old", start: true } },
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
	const manual = { worker: "s1", generation: "old", start: true };
	const bridge = createSshBridge(async () => JSON.stringify({ ...data, endpointAgent: "claude-code", taskProject: "p", sessions: [{ id: "s1", projectId: "p", manual }] }));
	registerSshRead(shell.ipc, () => shell.sender, bridge, createSshTerminal(launch));
	const open = shell.handlers.get("local-ssh:terminal")!;
	const endpoint = shell.handlers.get("local-ssh:endpoint")!;
	const read = shell.handlers.get("local-ssh:read")!;
	const verified = { ...data, sessions: [{ id: "s1", projectId: "p" }] };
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

it.each([
	[255, "ssh: connect to host qa.example.invalid port 2222: Operation timed out", "tcp", "timeout"],
	[255, "ssh: connect to host qa.example.invalid port 2222: Connection refused", "tcp", "refused"],
	[255, "Connection timed out during banner exchange", "banner", "timeout"],
	[255, "Host key verification failed.", "host-key", "verification-failed"],
	[255, "fixture@qa.example.invalid: Permission denied (publickey).", "auth", "publickey-denied"],
	[1, "private command error", "snapshot", "command-exit"],
	[255, "ssh: connect to host qa.example.invalid port 22: Operation timed out", "unknown", "unclassified"],
	[255, "fixture@other.invalid: Permission denied (publickey).", "unknown", "unclassified"],
	[255, "Host key verification failed.\n" + "x".repeat(4096), "unknown", "unclassified"],
	[255, "", "unknown", "unclassified"],
])("journals only safe SSH evidence for %i (%#)", async (exitCode, stderr, phase, code) => {
	vi.stubEnv("SSH_AUTH_SOCK", "/private/agent");
	try {
		const invoke = vi.fn().mockResolvedValueOnce({ stdout: "private key" }).mockRejectedValueOnce({
			code: exitCode, stderr: stderr + "\r\npassword=secret", stdout: "token", message: "/private/path",
		});
		const bridge = createSshBridge(undefined, invoke);
		expect(await bridge.read(pilot)).toBeNull();
		expect(invoke).toHaveBeenCalledTimes(2);
		const report = bridge.report();
		expect(report).not.toMatch(/private|token|secret|fixture|qa\.example|other\.invalid|2222|Permission denied|password|Host key/);
		expect(JSON.parse(report)[0]).toMatchObject({ route: "direct", events: [
			{ stage: "agent-env", result: "ok" },
			{ stage: "ssh-keygen", result: "ok" },
			{ stage: "ssh", result: "failed", phase, code, exitCode, durationMs: expect.any(Number) },
		] });
	} finally { vi.unstubAllEnvs(); }
});

it("keeps agent and trust preflight failures separate without starting SSH", async () => {
	const invoke = vi.fn().mockRejectedValueOnce({ code: 1, stderr: "" });
	const bridge = createSshBridge(undefined, invoke);
	vi.stubEnv("SSH_AUTH_SOCK", "");
	try {
		await bridge.read(pilot);
		vi.stubEnv("SSH_AUTH_SOCK", "/private/agent");
		await bridge.read(pilot);
		expect(invoke).toHaveBeenCalledTimes(1);
		expect(invoke.mock.calls[0][0]).toBe("/usr/bin/ssh-keygen");
		const [agent, lookup] = JSON.parse(bridge.report());
		expect(agent.events).toMatchObject([{ phase: "agent", code: "socket-unset" }]);
		expect(lookup.events.at(-1)).toMatchObject({ phase: "known_hosts", code: "no-match" });
	} finally { vi.unstubAllEnvs(); }
});

it("exports snapshot recovery history only to the requesting shell without another probe", async () => {
	const raw = JSON.stringify(data);
	const run = vi.fn().mockResolvedValueOnce(raw).mockResolvedValueOnce("private")
		.mockRejectedValueOnce({ code: "ETIMEDOUT", message: "private" }).mockResolvedValue(raw);
	const bridge = createSshBridge(run);
	const shell = fakeShell();
	registerSshRead(shell.ipc, () => shell.sender, bridge);
	const report = shell.handlers.get("local-ssh:report")!;
	expect(report(shell.event({}))).toBeNull();
	expect(report(shell.event(shell.sender, {}))).toBeNull();
	expect(report(shell.event(), target)).toBeNull();
	expect(report(shell.event())).toBe("[]");
	for (const item of [target, target, target, pilot, target]) await bridge.read(item);
	const json = report(shell.event()) as string;
	expect(run).toHaveBeenCalledTimes(5);
	expect(json).not.toMatch(/private|127\.0\.0\.1|fixture|demo|h_01234567|ETIMEDOUT/);
	const [first, invalid, unknown, other, recovery] = JSON.parse(json);
	expect(first.failingSince).toBeUndefined();
	expect(invalid.events.at(-1)).toMatchObject({ stage: "verify-snapshot", phase: "snapshot", code: "unverified" });
	expect(unknown.events.at(-1)).toMatchObject({ phase: "unknown", code: "unclassified" });
	expect(other.targetId).not.toBe(first.targetId);
	expect(other.recoveredAt).toBeUndefined();
	expect(invalid.finishedAt).toMatch(/Z$/);
	expect(recovery).toMatchObject({ id: 5, targetId: first.targetId, failingSince: invalid.finishedAt, recoveredAt: recovery.finishedAt });
	expect(recovery.events.at(-1)).toMatchObject({ stage: "verify-snapshot", result: "ok" });
});

it("bounds history and drops disconnected reads", async () => {
	const bridge = createSshBridge(async () => JSON.stringify(data));
	const stale = bridge.read(target);
	bridge.disconnect();
	await stale;
	expect(bridge.report()).toBe("[]");
	for (let i = 0; i < 65; i++) await bridge.read(target);
	const report = JSON.parse(bridge.report());
	expect(report).toHaveLength(64);
	expect(report[0].id).toBe(2);
});
