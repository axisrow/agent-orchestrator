// Minimal dependencies for executing the real useConversationCommands mutation
// without mounting React, starting a daemon or loading a network client.
import { mock } from "node:test";

export const POST = mock.fn(async () => ({ response: { status: 204 } }));
export const clientForSessionHost = () => ({ POST });
export const useMutation = ({ mutationFn }) => ({ mutateAsync: mutationFn });
export const useQuery = ({ initialData }) => ({ data: initialData });
export const useCallback = callback => callback;
export const sessionUiKey = id => id;
export const noop = () => {};
export {
	noop as apiErrorCode, noop as apiErrorMessage, noop as infiniteQueryOptions,
	noop as recordDirectWorkerInteraction, noop as subscribeWorkspaceFileChanges,
	noop as useEffect, noop as useInfiniteQuery, noop as useIsMutating,
	noop as useRestoreSession, noop as useState,
	noop as workspaceQueryKeyForHost,
};

export function useQueryClient() {
	const cache = new Map();
	return {
		getQueryData: key => cache.get(key),
		setQueryData: (key, value) => cache.set(key, value),
	};
}
