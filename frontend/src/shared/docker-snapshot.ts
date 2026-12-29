export interface DockerTarget {
	containerId: string;
	hostId: string;
}

export interface DockerSnapshot {
	hostId: string;
	apiVersion: 1;
	projects: { id: string; name: string }[];
	sessions: { id: string; projectId: string }[];
}

export interface LocalDocker {
	target(): Promise<DockerTarget | null>;
	read(): Promise<DockerSnapshot | null>;
}
