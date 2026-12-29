export interface DockerTarget {
	containerId: string;
	hostId: string;
}

export interface HostSnapshot {
	hostId: string;
	apiVersion: 1;
	projects: { id: string; name: string }[];
	sessions: { id: string; projectId: string }[];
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

export type ReadSshHost = (target: SshTarget) => Promise<HostSnapshot | null>;
