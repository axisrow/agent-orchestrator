// @vitest-environment node
import { expect, it, vi } from "vitest";
import type { SshTerminalBridge, SshTarget, SshTerminalRetirement } from "../../shared/host-snapshot";
import { sshTerminalSocket } from "./ssh-terminal-socket";
import { createTerminalMux, type MuxConnectionState } from "./terminal-mux";

const target: SshTarget = { host: "127.0.0.1", port: 24817, user: "fixture" };
const settle = () => new Promise<void>((resolve) => { setTimeout(resolve, 0); });

function fakeBridge(id: number | null) {
	const receive = new Map<number, (frame: string | null, sshFailed?: boolean, retirement?: SshTerminalRetirement) => void>();
	const sent: string[] = [];
	const bridge: SshTerminalBridge = {
		open: vi.fn(async () => id),
		send: (_id, frame) => { sent.push(frame); },
		close: vi.fn(),
		onFrame: (handle, listener) => { receive.set(handle, listener); return () => { receive.delete(handle); }; },
	};
	return { bridge, sent, receive };
}

function overSsh(bridge: SshTerminalBridge) {
	return createTerminalMux(
		"ssh", sshTerminalSocket(bridge, target, "s1", "refused", "unreachable") as unknown as typeof WebSocket,
	);
}

it("sends manual input and resize only through the selected worker's bridge", async () => {
	const { bridge, sent, receive } = fakeBridge(7);
	const socket = sshTerminalSocket(bridge, target, "s1", "refused", "unreachable", true);
	const mux = createTerminalMux("ssh", socket as unknown as typeof WebSocket);
	mux.open("s1", 80, 24);
	await settle();
	expect(bridge.open).toHaveBeenCalledWith(target, "s1", "manual");
	receive.get(7)!('{"ch":"system","type":"ready","generation":"manual-claude-1"}');
	receive.get(7)!('{"ch":"terminal","id":"s1","type":"opened"}');
	mux.sendInput("s1", "\x1b[B");
	mux.resize("s1", 96, 32);
	expect(sent.map(frame => JSON.parse(frame))).toEqual([
		{ ch: "terminal", id: "s1", type: "open", cols: 80, rows: 24 },
		{ ch: "terminal", id: "s1", type: "data", data: "G1tC" },
		{ ch: "terminal", id: "s1", type: "resize", cols: 96, rows: 32 },
	]);
	mux.dispose();
});

it("carries the daemon's frames over one bridge and closes it when the channel ends", async () => {
	const { bridge, sent, receive } = fakeBridge(7);
	const mux = overSsh(bridge);
	const output: string[] = [];
	const states: MuxConnectionState[] = [];
	mux.onData("s1", (bytes) => { output.push(new TextDecoder().decode(bytes)); });
	mux.onConnectionChange((state) => { states.push(state); });
	mux.resize("s1", 100, 30);
	await settle();
	// Nothing reaches SSH until the host has answered.
	expect(sent).toEqual([]);
	expect(states).toEqual([]);
	receive.get(7)!('{"ch":"system","type":"ready"}');
	expect(states).toEqual(["open"]);
	receive.get(7)!('{"ch":"terminal","id":"s1","type":"opened"}');
	receive.get(7)!('{"ch":"terminal","id":"s1","type":"data","data":"aGk="}');
	expect(output).toEqual(["hi"]);
	expect(sent).toEqual([JSON.stringify({ ch: "terminal", type: "resize", id: "s1", cols: 100, rows: 30 })]);
	receive.get(7)!(null);
	expect(states).toEqual(["open", "closed"]);
	expect(bridge.close).toHaveBeenCalledWith(7);
	mux.sendInput("s1", "later");
	expect(sent).toHaveLength(1);
	mux.dispose();
});

it.each([
	{ name: "a bridge refused by the main process", answered: false, sshFailed: false, error: "refused" },
	{ name: "a host that closed before its first frame", answered: true, sshFailed: false, error: "refused" },
	{ name: "a failed SSH connection", answered: true, sshFailed: true, error: "unreachable" },
])("reports $name once instead of a drop the attachment would retry", async ({ answered, sshFailed, error }) => {
	const { bridge, sent, receive } = fakeBridge(answered ? 7 : null);
	const mux = overSsh(bridge);
	const errors: string[] = [];
	const states: MuxConnectionState[] = [];
	mux.onError("s1", (message) => { errors.push(message); });
	mux.onConnectionChange((state) => { states.push(state); });
	mux.open("s1", 80, 24);
	await settle();
	if (answered) receive.get(7)!(null, sshFailed);
	expect(errors).toEqual([error]);
	expect(states).toEqual(["open", "closed"]);
	expect(sent).toEqual([]);
	// A bridge that was opened is released with the pane.
	if (answered) expect(bridge.close).toHaveBeenCalledWith(7);
	else expect(bridge.close).not.toHaveBeenCalled();
});

it("refuses a host whose first frame is not the relay's, such as a snapshot-only account", async () => {
	// A forced command that allows only `ao remote-host snapshot` answers the
	// terminal request with the snapshot and exit status 0.
	const { bridge, sent, receive } = fakeBridge(7);
	const mux = overSsh(bridge);
	const errors: string[] = [];
	const states: MuxConnectionState[] = [];
	mux.onError("s1", (message) => { errors.push(message); });
	mux.onConnectionChange((state) => { states.push(state); });
	mux.open("s1", 80, 24);
	await settle();
	receive.get(7)!(JSON.stringify({
		hostId: "h_01234567-1234-1234-1234-123456789abc", apiVersion: 1,
		projects: [{ id: "p", name: "demo" }], sessions: [{ id: "s1", projectId: "p" }],
	}));
	expect(errors).toEqual(["refused"]);
	expect(states).toEqual(["open", "closed"]);
	expect(sent).toEqual([]);
	expect(bridge.close).toHaveBeenCalledWith(7);
	// The pane has let go of the bridge, so the exit that follows goes unheard.
	expect(receive.has(7)).toBe(false);
});

it("shows a relay that failed before its stream as its own error", async () => {
	const { bridge, sent, receive } = fakeBridge(7);
	const mux = overSsh(bridge);
	const errors: string[] = [];
	mux.onError("s1", (message) => { errors.push(message); });
	mux.open("s1", 80, 24);
	await settle();
	receive.get(7)!('{"ch":"terminal","id":"s1","type":"error","error":"session not found on this host"}');
	expect(errors).toEqual(["session not found on this host"]);
	expect(sent).toEqual([]);
	expect(bridge.close).toHaveBeenCalledWith(7);
});

it("releases a bridge that answers after the pane already closed", async () => {
	let answer: (id: number | null) => void = () => undefined;
	const close = vi.fn();
	const bridge: SshTerminalBridge = {
		open: () => new Promise<number | null>((resolve) => { answer = resolve; }),
		send: vi.fn(),
		close,
		onFrame: vi.fn(),
	};
	const socket = new (sshTerminalSocket(bridge, target, "s1", "refused", "unreachable"))();
	socket.close();
	answer(9);
	await settle();
	expect(close).toHaveBeenCalledWith(9);
	expect(bridge.onFrame).not.toHaveBeenCalled();
});

it("opens the explicit standalone QA shell as a read-only shell selection", async () => {
 const {bridge,receive,sent}=fakeBridge(7);
 const socket=sshTerminalSocket(bridge,target,"qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","refused","unreachable",false,true);
 const mux=createTerminalMux("ssh",socket as unknown as typeof WebSocket);
 const output:string[]=[];
 mux.onData("qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",bytes=>output.push(new TextDecoder().decode(bytes)));
 mux.open("qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",80,24);
 await settle();
 expect(bridge.open).toHaveBeenCalledWith(target,"qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","shell");
 receive.get(7)!('{"ch":"system","type":"ready"}');
 receive.get(7)!('{"ch":"terminal","id":"qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","type":"opened"}');
 receive.get(7)!('{"ch":"terminal","id":"qa-shell-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","type":"data","data":"T0s="}');
 expect(output).toEqual(["OK"]);
 expect(sent).toHaveLength(1);
 mux.dispose();
});

const healthBinding = { hostId: "h_01234567-1234-1234-1234-123456789abc", targetKey: "local:fixture@127.0.0.1:24817", epoch: 5 };
const notice: SshTerminalRetirement = { kind: "local-health-retired", binding: healthBinding, attachmentId: 7, reason: "unreachable" };

it("local health retirement yields one terminal error, never remote exit or stale send", async () => {
	const { bridge, sent, receive } = fakeBridge(7);
	const Socket = sshTerminalSocket(bridge, target, "s1", "refused", "unreachable", false, false, false, false, healthBinding);
	const mux = createTerminalMux("ssh", Socket as unknown as typeof WebSocket);
	const errors: string[] = [], exits: number[] = [], states: MuxConnectionState[] = [];
	mux.onError("s1", message => errors.push(message));
	mux.onExit("s1", () => exits.push(1));
	mux.onConnectionChange(state => states.push(state));
	mux.open("s1", 80, 24);
	await settle();
	expect(bridge.open).toHaveBeenCalledWith(target, "s1", undefined, healthBinding);
	const deliver = receive.get(7)!;
	deliver('{"ch":"system","type":"ready"}');
	deliver('{"ch":"terminal","id":"s1","type":"opened"}');
	const sentBefore = sent.length;
	deliver(null, false, { ...notice, attachmentId: 8 });
	deliver(null, false, { ...notice, binding: { ...healthBinding, epoch: 4 } });
	expect(errors).toEqual([]);
	expect(states).toEqual(["open"]);
	deliver(null, false, notice);
	expect(errors).toEqual(["SSH view closed locally; remote worker status unknown. Reconnect to verify the host."]);
	expect(exits).toEqual([]);
	expect(states).toEqual(["open", "closed"]);
	expect(bridge.close).not.toHaveBeenCalled();
	mux.sendInput("s1", "later");
	deliver(null, true);
	deliver(null, false, notice);
	expect(errors).toHaveLength(1);
	expect(sent).toHaveLength(sentBefore);
	expect(receive.has(7)).toBe(false);
	mux.dispose();
});

it("local retirement before relay ready releases no queued open frame", async () => {
	const { bridge, sent, receive } = fakeBridge(7);
	const Socket = sshTerminalSocket(bridge, target, "s1", "refused", "unreachable", false, false, false, false, healthBinding);
	const mux = createTerminalMux("ssh", Socket as unknown as typeof WebSocket);
	const errors: string[] = [], exits: number[] = [];
	mux.onError("s1", message => errors.push(message));
	mux.onExit("s1", () => exits.push(1));
	mux.open("s1", 80, 24);
	await settle();
	receive.get(7)!(null, false, notice);
	expect(errors).toEqual(["SSH view closed locally; remote worker status unknown. Reconnect to verify the host."]);
	expect(exits).toEqual([]);
	expect(sent).toEqual([]);
	expect(bridge.close).not.toHaveBeenCalled();
	mux.dispose();
});
