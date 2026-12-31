import { createHashHistory, createRouter, ErrorComponent, useRouter, useRouterState } from "@tanstack/react-router";
import type { ErrorComponentProps } from "@tanstack/react-router";
import { useTranslation } from "react-i18next";
import { useEffect } from "react";
import { isCancelledError } from "@tanstack/react-query";
import type { QueryClient } from "@tanstack/react-query";
import { DaemonStartupLoader } from "./components/DaemonStartupLoader";
import { routeTree } from "./routeTree.gen";
import { reportNavigationFailure } from "./lib/navigation-failure";

export function AppPendingFallback() {
	const isInitialLoad = useRouterState({ select: (state) => state.resolvedLocation === undefined });
	return isInitialLoad ? <DaemonStartupLoader /> : null;
}

// A query cancelled by navigation/teardown loses its race against unmount and
// lands in the router boundary; rendering the stock crash screen for it would
// blank the whole window over a benign cancellation. Render nothing instead —
// the boundary's resetKey clears the error state on the next navigation.
export function RouteErrorFallback({ error }: ErrorComponentProps) {
	if (isCancelledError(error) || (error instanceof Error && error.name === "AbortError")) {
		return null;
	}
	return <ErrorComponent error={error} />;
}

// An unmatched address can render outside the shell, so supply both exits here.
export function RouteUnavailable() {
	const router = useRouter();
	const { t } = useTranslation();
	const pathname = useRouterState({ select: (state) => state.location.pathname });
	useEffect(() => {
		// Legacy projectless links can reach us with the empty segment collapsed.
		const projectless = /^\/projects\/+sessions\/[^/]+\/?$/.test(pathname)
			|| /^\/host\/[^/]+\/project\/+session\/[^/]+\/?$/.test(pathname);
		reportNavigationFailure(projectless
			? { source: "deep-link", route: "session", reason: "missing-project" }
			: { source: "deep-link", route: "unknown", reason: "unsupported-route" });
	}, [pathname]);
	return (
		<main className="grid h-full place-content-center gap-4 text-center">
			<h1 role="alert">{t("route.unavailable")}</h1>
			<div className="flex justify-center gap-4">
				<button type="button" disabled={!router.history.canGoBack()} onClick={() => router.history.back()}>{t("titlebar.goBack")}</button>
				<button type="button" onClick={() => void router.navigate({ to: "/", replace: true })}>{t("shell.goHome")}</button>
			</div>
		</main>
	);
}

// Hash history is required for Electron's file:// renderer origin — browser
// history would break on hard reload since there is no server to serve paths.
export function createAppRouter(queryClient: QueryClient) {
	return createRouter({
		history: createHashHistory(),
		routeTree,
		context: { queryClient },
		defaultPreload: "intent",
		// Parent route loaders probe the daemon before ShellLayout can mount.
		// Render the same viewport-wide startup screen during that gap so the
		// native window never exposes an empty frame before its shell appears.
		// Once a location has resolved, later route loads must not bring startup
		// branding back over an already-running app.
		defaultPendingComponent: AppPendingFallback,
		defaultPendingMs: 0,
		// A cancelled query losing the teardown race must not blank the window.
		defaultErrorComponent: RouteErrorFallback,
		defaultNotFoundComponent: RouteUnavailable,
		// The router's default keeps a shown pending component up for at least
		// 500ms. With pendingMs 0 it always shows, so every launch and reload
		// held the startup screen for half a second after the data had arrived.
		defaultPendingMinMs: 0,
		// Always re-run loaders when a route is preloaded or visited so React
		// Query's cache is the single source of truth for staleness.
		defaultPreloadStaleTime: 0,
		scrollRestoration: true,
	});
}
