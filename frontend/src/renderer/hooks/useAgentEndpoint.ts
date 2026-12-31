import { useQueryClient } from "@tanstack/react-query";
import type { EndpointReply, EndpointRequest, SshTarget } from "../../shared/host-snapshot";
import { apiErrorCode, apiErrorRequestId, getApiBaseUrl } from "../lib/api-client";
import { clientForSessionHost } from "../lib/host-clients";
import { agentAuthPlansQueryKey } from "./useAgentAuth";
import { invalidateAgentModelCatalogs } from "./useAgentModelsQuery";
import { agentReadinessQueryKey } from "./useAgentReadinessQuery";

export type EndpointTarget = { hostId: string; target: SshTarget };
const agent = "claude-code";
const path = { agent };
const route = "/api/v1/agents/{agent}/endpoint";

// Like the upstream account method, writes bypass the React Query cache.
// A remote target can only use its selected SSH connection, never loopback.
export async function requestEndpoint(remote: EndpointTarget | undefined, request: EndpointRequest, expected?: string): Promise<(EndpointReply & { hostId: string }) | null> {
	try {
		if (remote) {
			if (expected && expected !== remote.hostId) return null;
			const result = await window.ao?.sshEndpoint?.(remote.target, remote.hostId, request);
			return result && { ...result, hostId: remote.hostId } || null;
		}
		const base = getApiBaseUrl();
		if (!/^http:\/\/127\.0\.0\.1:\d+$/.test(base)) return null;
		const client = clientForSessionHost();
		const options = { redirect: "error", cache: "no-store" } as const;
		if (request.action !== "get") {
			const { data } = await client.GET("/api/v1/identity", options);
			if (!expected || data?.hostId !== expected || base !== getApiBaseUrl()) return null;
		}
		const params = { path, header: { "X-AO-Expected-Host-ID": expected ?? "" } };
		const { data, error } = request.action === "get"
			? await client.GET(route, { ...options, params: { path } })
			: request.action === "clear" ? await client.DELETE(route, { ...options, params })
			: request.action === "models" ? await client.POST("/api/v1/agents/{agent}/endpoint/models", { ...options, params, body: request.body })
			: await client.PUT(route, { ...options, params, body: request.body });
		if (error) return { code: apiErrorCode(error) ?? "", requestId: apiErrorRequestId(error), hostId: expected ?? "" };
		return data?.agentId === agent && data.hostId && (!expected || data.hostId === expected) ? data : null;
	} catch { return null; }
}

export function useRefreshAfterEndpointChange() {
	const client = useQueryClient();
	return () => {
		void client.invalidateQueries({ queryKey: agentAuthPlansQueryKey });
		void client.invalidateQueries({ queryKey: agentReadinessQueryKey });
		void invalidateAgentModelCatalogs(client, agent);
	};
}
