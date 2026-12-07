import { QueryClient } from "@tanstack/react-query";
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from "@tanstack/react-router";
import { render, screen } from "@testing-library/react";
import { beforeEach, expect, it } from "vitest";
import { RedirectNotFound, createAppRouter } from "../router";
import { useUiStore } from "../stores/ui-store";

const TOAST_TITLE = "That page does not exist. Opened Home instead.";

beforeEach(() => {
	useUiStore.setState({ globalToast: null, globalToasts: [], globalToastSequence: 0 });
});

it("is wired as the router's default not-found component", () => {
	expect(createAppRouter(new QueryClient()).options.defaultNotFoundComponent).toBe(RedirectNotFound);
});

// Only the root matches this address: the fix used to render the stock
// "Not Found" with none of the app shell mounted.
it("sends an unknown address Home instead of the stock Not Found", async () => {
	const rootRoute = createRootRoute({ component: () => <Outlet /> });
	const homeRoute = createRoute({
		getParentRoute: () => rootRoute,
		path: "/",
		component: () => <div>home screen</div>,
	});
	const router = createRouter({
		routeTree: rootRoute.addChildren([homeRoute]),
		history: createMemoryHistory({ initialEntries: ["/nowhere"] }),
		defaultNotFoundComponent: RedirectNotFound,
	});
	render(<RouterProvider router={router} />);

	expect(await screen.findByText("home screen")).toBeInTheDocument();
	expect(screen.queryByText("Not Found")).toBeNull();
	expect(router.state.location.pathname).toBe("/");
	expect(useUiStore.getState().globalToasts.map((toast) => toast.title)).toContain(TOAST_TITLE);
});

// A known section with an unknown page under it: the not-found lands inside
// the layout's Outlet and must recover the same way.
it("does the same when the unknown address sits under a matched layout", async () => {
	const rootRoute = createRootRoute({ component: () => <Outlet /> });
	const homeRoute = createRoute({
		getParentRoute: () => rootRoute,
		path: "/",
		component: () => <div>home screen</div>,
	});
	const layoutRoute = createRoute({ getParentRoute: () => rootRoute, path: "/projects", component: () => <Outlet /> });
	const projectRoute = createRoute({
		getParentRoute: () => layoutRoute,
		path: "/projects/$projectId",
		component: () => <div>project screen</div>,
	});
	const router = createRouter({
		routeTree: rootRoute.addChildren([homeRoute, layoutRoute.addChildren([projectRoute])]),
		history: createMemoryHistory({ initialEntries: ["/projects/sessions/x"] }),
		defaultNotFoundComponent: RedirectNotFound,
	});
	render(<RouterProvider router={router} />);

	expect(await screen.findByText("home screen")).toBeInTheDocument();
	expect(screen.queryByText("project screen")).toBeNull();
	expect(screen.queryByText("Not Found")).toBeNull();
	expect(router.state.location.pathname).toBe("/");
	expect(useUiStore.getState().globalToasts.map((toast) => toast.title)).toContain(TOAST_TITLE);
});
