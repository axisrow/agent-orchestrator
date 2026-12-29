import type { SshTarget, SshTerminalBridge } from "../../shared/host-snapshot";

type Handler = (event: { data?: string }) => void;

// The part of WebSocket that createTerminalMux uses, carried by the main
// process's SSH bridge instead of a socket. The bridge speaks the daemon's own
// mux frames, so parsing, dispatch and pings stay in createTerminalMux.
export class SshTerminalSocket {
	static readonly OPEN = 1;
	readyState = 0;
	private handlers = new Map<string, Set<Handler>>();
	private bridge: SshTerminalBridge;
	private id: number | null = null;
	private off: (() => void) | null = null;

	constructor(
		bridge: SshTerminalBridge,
		target: SshTarget,
		sessionId: string,
		private refused: string,
		private unreachable: string,
	) {
		this.bridge = bridge;
		bridge.open(target, sessionId).then(
			(id) => {
				// Closed while the main process was still answering.
				if (this.readyState !== 0) {
					if (id !== null) bridge.close(id);
					return;
				}
				if (id === null) return this.refuse();
				this.id = id;
				this.off = bridge.onFrame(id, (frame, sshFailed) => {
					if (this.readyState === 0) {
						// The host answered without a terminal: the account may not
						// run the relay. That is a refusal, not a line that dropped.
						if (frame === null) return this.refuse(sshFailed === true);
						// The first frame means SSH, the host and the daemon all answered.
						this.readyState = 1;
						this.emit("open");
					}
					if (frame === null) return this.close();
					if (this.readyState === 1) this.emit("message", frame);
				});
			},
			() => {
				if (this.readyState === 0) this.refuse();
			},
		);
	}

	addEventListener(type: string, handler: Handler) {
		const handlers = this.handlers.get(type) ?? new Set<Handler>();
		handlers.add(handler);
		this.handlers.set(type, handlers);
	}

	send(frame: string) {
		if (this.readyState === 1 && this.id !== null) this.bridge.send(this.id, frame);
	}

	close() {
		if (this.readyState === 3) return;
		this.readyState = 3;
		this.off?.();
		if (this.id !== null) this.bridge.close(this.id);
		this.emit("close");
	}

	// A bridge the main process or the host refused is reported as an error,
	// never as a plain drop, which the attachment would retry forever.
	private refuse(sshFailed = false) {
		// Detach the bridge first: the "open" below releases the queued open
		// frame, which a host that refused must never receive.
		const id = this.id;
		this.id = null;
		this.readyState = 1;
		this.emit("open");
		this.emit("message", JSON.stringify({ ch: "terminal", type: "error", error: sshFailed ? this.unreachable : this.refused }));
		this.close();
		if (id !== null) this.bridge.close(id);
	}

	private emit(type: string, data?: string) {
		this.handlers.get(type)?.forEach((handler) => handler({ data }));
	}
}

// createTerminalMux builds its transport with new, so bind the target here.
export function sshTerminalSocket(
	bridge: SshTerminalBridge,
	target: SshTarget,
	sessionId: string,
	refused: string,
	unreachable: string,
) {
	return class extends SshTerminalSocket {
		constructor() {
			super(bridge, target, sessionId, refused, unreachable);
		}
	};
}
