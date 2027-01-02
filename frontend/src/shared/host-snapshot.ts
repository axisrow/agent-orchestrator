import type { components } from "../api/schema";
import type { PassiveSshBinding } from "./ssh-host-health";
import type { SshHealthView } from "./ssh-health-view";

export interface DockerTarget {
	containerId: string;
	hostId: string;
}

export interface ManualClaudeTarget {
	worker: string;
	generation: string;
	start: boolean;
}

export const isQaShellId = (id: unknown): id is string => typeof id === "string" && /^qa-shell-[a-f0-9]{64}$/.test(id);

export const isShellInputGeneration = (value: unknown): value is string => typeof value === "string" && /^shell-input-[a-f0-9]{64}$/.test(value);

export interface RemoteShellSummary { id: string; inputGeneration?: string }
export interface RemoteShellInput { shell: string; generation: string }

export interface RemoteInputTarget {
	session: string;
	generation: string;
	grantId: string;
	expiresAt: string;
}

// Optional, verified read-only facts. Missing fields are unknown, not idle.
export const remoteActivityStates = ["active", "idle", "waiting_input", "blocked", "exited", "unknown"] as const;
export const remoteSessionStatuses = ["working", "pr_open", "draft", "ci_failed", "waiting_for_ci", "review_pending", "merge_blocked", "changes_requested", "commented", "approved", "mergeable", "merged", "needs_input", "exited", "idle", "terminated", "no_signal", "unknown_error"] as const;
export const remoteReadinessStates = ["checking", "ready", "unavailable"] as const;
export const remoteProvisionStates = ["provisioning", "ready", "failed"] as const;

export interface RemoteSessionState {
	statusReadiness?: typeof remoteReadinessStates[number];
	status?: typeof remoteSessionStatuses[number];
	provisionState?: typeof remoteProvisionStates[number];
	isTerminated?: boolean;
	activity?: {
		state?: typeof remoteActivityStates[number];
		lastActivityAt?: string;
		turnStalled?: boolean;
	};
	lastEventAt?: string;
}

// Missing, null, malformed and unknown status facts can describe an old
// read-only row, but they cannot authorize a manual or interactive action.
export function hasRemoteWorkerAuthority(session: RemoteSessionState): boolean {
	const state = session.activity?.state;
	return session.isTerminated === false && state !== undefined && state !== "unknown" && remoteActivityStates.includes(state);
}

// Raw exited activity fences terminal attachment even while display readiness
// is being checked. Derived status is only authoritative once ready.
export function remoteWorkerEnded(session: RemoteSessionState) {
	if (session.isTerminated === true) return "terminated";
	if (session.activity?.state === "exited") return "exited";
	if (session.statusReadiness !== "ready") return undefined;
	if (session.isTerminated === undefined && session.status === "terminated") return "terminated";
	if (session.status === "exited") return "exited";
	return undefined;
}

export type RemoteSessionSummary = RemoteSessionState & {
	id: string;
	projectId: string;
	manual?: ManualClaudeTarget;
	interactive?: RemoteInputTarget;
};

export interface HostSnapshot {
	hostId: string;
	osFamily?: "unix" | "windows";
	endpointAgent?: "claude-code";
	taskProject?: string;
	apiVersion: 1;
	projects: { id: string; name: string }[];
	sessions: RemoteSessionSummary[];
	shells?: RemoteShellSummary[];
}

export interface LocalDocker {
	target(): Promise<DockerTarget | null>;
	read(): Promise<HostSnapshot | null>;
}

export interface SshTarget {
	host: string;
	port: number;
	user: string;
	/** Explicit read-only remote QA pilot; absent retains the local Docker bridge. */
	profile?: "pilot" | "windows-pilot";
}

// Auto is a transient discovery request; never a catalog or terminal target.
export type SshAutoRequest = Omit<SshTarget, "profile"> & { profile: "auto" };
export type SshConnectRequest = SshTarget | SshAutoRequest;

export interface SshCatalogEntry extends SshTarget {
	hostId: string;
	label?: string;
	/** Positive Auto evidence pinned to the concrete profile; absent on legacy/manual entries. */
	autoOSFamily?: HostSnapshot["osFamily"];
}

export type ListSshHosts = () => Promise<SshCatalogEntry[] | null>;
// Only the main process can construct one of these from an exact, bounded
// locally recognized OpenSSH diagnostic. Details is canonical text, not stderr.
export interface SshFailureDiagnostic {
	kind: "diagnostic";
	stage: "ssh-keygen" | "ssh";
	exitCode: 1 | 255;
	details: string;
}

export type SshHostFailure = "agent-unavailable" | "catalog-unavailable" | "identity-mismatch" | "unverified" | "auto-platform" | SshFailureDiagnostic;
export type SshAutoReply = { target: SshTarget; snapshot: HostSnapshot } | { failure: SshHostFailure };
export type ReadSshAuto = (target: SshAutoRequest, expectedHostId?: string, label?: string) => Promise<SshAutoReply | null>;
export type SshBoundReply = { target: SshTarget; snapshot: HostSnapshot; health: SshHealthView; autoOSFamily?: HostSnapshot["osFamily"] } | { failure: SshHostFailure };
export type ReadSshBound = (target: SshConnectRequest, expectedHostId?: string, label?: string) => Promise<SshBoundReply | null>;
export type ReadSshHealth = (target: SshTarget, binding: PassiveSshBinding) => Promise<SshHealthView | null>;
export type ReadSshHost = (target: SshTarget, expectedHostId?: string, label?: string) => Promise<HostSnapshot | null>;

export type EndpointInput = components["schemas"]["SetAgentEndpointRequest"];
export type EndpointStatus = components["schemas"]["AgentEndpointStatus"];
export type EndpointRequest = { action: "get" } | { action: "clear" } | { action: "save" | "models"; body: EndpointInput };
export type EndpointReply = { endpoint: EndpointStatus } | { models: string[] } | { code: string; requestId?: string };
export type SshEndpoint = (target: SshTarget, hostId: string, request: EndpointRequest) => Promise<EndpointReply | null>;
export type SshTaskReply = { sessionId: string } | { code: string };
export type SshTask = (target: SshTarget, hostId: string, projectId: string, requestId: string) => Promise<SshTaskReply | null>;

/** Local attachment retirement is not a remote terminal exit or stop. */
export type SshTerminalRetirement = Readonly<{
	kind: "local-health-retired";
	binding: PassiveSshBinding;
	attachmentId: number;
	reason: "unreachable" | "refused";
}>;

// One opened bridge carries one session's terminal frames in both directions.
export interface SshTerminalBridge {
	open(target: SshTarget, sessionId: string, mode?: "manual" | "shell" | "interactive" | "shell-input", binding?: PassiveSshBinding): Promise<number | null>;
	authorizeShellInput?(target: SshTarget, shellId: string): Promise<boolean>;
	cancelShellInput?(target: SshTarget): void;
	send(id: number, frame: string): void;
	close(id: number): void;
	/** A null frame means the SSH channel ended; sshFailed is set when ssh itself reported the failure. */
	onFrame(id: number, listener: (frame: string | null, sshFailed?: boolean, retirement?: SshTerminalRetirement) => void): () => void;
}
