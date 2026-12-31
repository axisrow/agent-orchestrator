import type { components } from "../api/schema";

export interface DockerTarget {
	containerId: string;
	hostId: string;
}

export interface ManualClaudeTarget {
	worker: string;
	generation: string;
	start: boolean;
}

export interface HostSnapshot {
	hostId: string;
	endpointAgent?: "claude-code";
	taskProject?: string;
	apiVersion: 1;
	projects: { id: string; name: string }[];
	sessions: { id: string; projectId: string; manual?: ManualClaudeTarget }[];
}

export interface LocalDocker {
	target(): Promise<DockerTarget | null>;
	read(): Promise<HostSnapshot | null>;
}

export interface SshTarget {
	host: string;
	port: number;
	user: string;
}

export interface SshCatalogEntry extends SshTarget {
	hostId: string;
	label?: string;
}

export type ListSshHosts = () => Promise<SshCatalogEntry[] | null>;
export type ReadSshHost = (target: SshTarget, expectedHostId?: string) => Promise<HostSnapshot | null>;

export type EndpointInput = components["schemas"]["SetAgentEndpointRequest"];
export type EndpointStatus = components["schemas"]["AgentEndpointStatus"];
export type EndpointRequest = { action: "get" } | { action: "clear" } | { action: "save" | "models"; body: EndpointInput };
export type EndpointReply = { endpoint: EndpointStatus } | { models: string[] } | { code: string; requestId?: string };
export type SshEndpoint = (target: SshTarget, hostId: string, request: EndpointRequest) => Promise<EndpointReply | null>;
export type SshTaskReply = { sessionId: string } | { code: string };
export type SshTask = (target: SshTarget, hostId: string, projectId: string, requestId: string) => Promise<SshTaskReply | null>;

// One opened bridge carries one session's terminal frames in both directions.
export interface SshTerminalBridge {
	open(target: SshTarget, sessionId: string, mode?: "manual"): Promise<number | null>;
	send(id: number, frame: string): void;
	close(id: number): void;
	/** A null frame means the SSH channel ended; sshFailed is set when ssh itself reported the failure. */
	onFrame(id: number, listener: (frame: string | null, sshFailed?: boolean) => void): () => void;
}
