import type { SshTarget, SshTerminalBridge, SshTerminalRetirement } from "../../shared/host-snapshot";
import type { PassiveSshBinding } from "../../shared/ssh-host-health";
import { sameSshHealthBinding } from "../../shared/ssh-health-view";

type Handler = (event: { data?: string }) => void;

// What the relay's first frame says: true is its ready frame, a string is the
// error of a relay that failed before its stream, "other" is not the relay.
function opening(frame: string): true | string | "other" {
	try {
		const { ch, type, error } = JSON.parse(frame) as { ch?: unknown; type?: unknown; error?: unknown };
		if (ch === "system" && type === "ready") return true;
		if (ch === "terminal" && type === "error") return typeof error === "string" && error ? error : "terminal unavailable";
	} catch {
		// Not a frame the relay wrote.
	}
	return "other";
}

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
		manual = false,
		shell = false,
		interactive = false,
		shellInput = false,
		private expectedHealthBinding?: PassiveSshBinding,
	) {
		this.bridge = bridge;
		const mode = shellInput ? "shell-input" : shell ? "shell" : manual ? "manual" : interactive ? "interactive" : undefined;
		(expectedHealthBinding ? bridge.open(target, sessionId, mode, expectedHealthBinding) : bridge.open(target, sessionId, mode)).then(
			(id) => {
				// Closed while the main process was still answering.
				if (this.readyState !== 0) {
					if (id !== null) bridge.close(id);
					return;
				}
				if (id === null) return this.refuse();
				this.id = id;
				this.off = bridge.onFrame(id, (frame, sshFailed, retirement) => {
					if (retirement !== undefined) {
						if (frame === null && this.acceptRetirement(retirement)) this.retireLocally();
						return;
					}
					if (this.readyState === 0) {
						// The relay answers with its ready frame, or with a terminal
						// error when it failed before the stream. Any other first frame
						// means it never ran: an account forced to `ao remote-host
						// snapshot` answers with the snapshot and exit status 0.
						if (frame === null) return this.refuse(sshFailed === true);
						const first = opening(frame);
						if (first === "other") return this.refuse();
						if (typeof first === "string") return this.end(first);
						// SSH, the host and the daemon all answered.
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

	// A health notice is local, distinct from a pane exit or SSH EOF.
	// Main binds it to the exact attachment owner; a bound-mode renderer
	// independently checks the accepted connection receipt too.
	private acceptRetirement(notice: SshTerminalRetirement): boolean {
		return this.readyState !== 3 && this.id !== null && notice?.kind === "local-health-retired" &&
			notice.attachmentId === this.id && (notice.reason === "unreachable" || notice.reason === "refused") &&
			!!notice.binding && typeof notice.binding.hostId === "string" && typeof notice.binding.targetKey === "string" &&
			Number.isSafeInteger(notice.binding.epoch) && notice.binding.epoch >= 0 &&
			(!this.expectedHealthBinding || sameSshHealthBinding(this.expectedHealthBinding, notice.binding));
	}

	private retireLocally() {
		// The main process has already closed this local relay. Drop the id
		// before releasing an opening mux; no queued frame can reach it, no
		// remote exit is synthesized, and pane error stops auto-reconnect.
		this.id = null;
		if (this.readyState === 0) {
			this.readyState = 1;
			this.emit("open");
		}
		this.emit("message", JSON.stringify({ ch: "terminal", type: "error", error: "SSH view closed locally; remote worker status unknown. Reconnect to verify the host." }));
		this.close();
	}

	// A bridge the main process or the host refused is reported as an error,
	// never as a plain drop, which the attachment would retry forever.
	private refuse(sshFailed = false) {
		this.end(sshFailed ? this.unreachable : this.refused);
	}

	private end(message: string) {
		// Detach the bridge first: the "open" below releases the queued open
		// frame, which a host that gave no terminal must never receive.
		const id = this.id;
		this.id = null;
		this.readyState = 1;
		this.emit("open");
		this.emit("message", JSON.stringify({ ch: "terminal", type: "error", error: message }));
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
	manual = false,
	shell = false,
	interactive = false,
	shellInput = false,
	expectedHealthBinding?: PassiveSshBinding,
) {
	return class extends SshTerminalSocket {
		constructor() {
			super(bridge, target, sessionId, refused, unreachable, manual, shell, interactive, shellInput, expectedHealthBinding);
		}
	};
}
