import { QueryClient } from "@tanstack/react-query";
import { Outlet, RouterProvider, createMemoryHistory, createRootRoute, createRoute, createRouter } from "@tanstack/react-router";
import { act, fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { appI18n } from "../i18n";
import { RouteUnavailable, createAppRouter } from "../router";

it("is wired as the router's default not-found component", () => {
	expect(createAppRouter(new QueryClient()).options.defaultNotFoundComponent).toBe(RouteUnavailable);
});

// Only the root matches this address: the fix used to render the stock
// "Not Found" with none of the app shell mounted.
it("keeps an unknown address until Home is selected and only reports categories", async () => {
	const rootRoute = createRootRoute({ component: () => <Outlet /> });
	const homeRoute = createRoute({
		getParentRoute: () => rootRoute,
		path: "/",
		component: () => <div>home screen</div>,
	});
	const router = createRouter({
		routeTree: rootRoute.addChildren([homeRoute]),
		history: createMemoryHistory({ initialEntries: ["/nowhere?token=private"] }),
		defaultNotFoundComponent: RouteUnavailable,
	});
	const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
	render(<RouterProvider router={router} />);
	expect(await screen.findByRole("alert")).toHaveTextContent("Page unavailable");
	expect(router.state.location.pathname).toBe("/nowhere");
	expect(warn.mock.calls.filter(([name]) => name === "ao.navigation.unavailable")).toEqual([
		["ao.navigation.unavailable", { source: "deep-link", route: "unknown", reason: "unsupported-route" }],
	]);
	warn.mockRestore();
	try {
		await act(() => appI18n.changeLanguage("ru"));
		expect(screen.getByRole("alert")).toHaveTextContent("Страница недоступна");
		expect(screen.getByRole("button", { name: "Назад" })).toBeDisabled();
		fireEvent.click(screen.getByRole("button", { name: "На главную" }));
	} finally {
		await act(() => appI18n.changeLanguage("en"));
	}

	expect(await screen.findByText("home screen")).toBeInTheDocument();
	expect(screen.queryByText("Not Found")).toBeNull();
	expect(router.state.location.pathname).toBe("/");
});

// A known section with an unknown page under it: the not-found lands inside
// the layout's Outlet and must recover the same way.
it("recognizes a projectless link under a matched layout and lets Back recover", async () => {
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
		history: createMemoryHistory({ initialEntries: ["/", "/projects/sessions/x"] }),
		defaultNotFoundComponent: RouteUnavailable,
	});
	const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
	render(<RouterProvider router={router} />);
	fireEvent.click(await screen.findByRole("button", { name: "Go back" }));
	expect(warn.mock.calls.filter(([name]) => name === "ao.navigation.unavailable")).toEqual([
		["ao.navigation.unavailable", { source: "deep-link", route: "session", reason: "missing-project" }],
	]);
	warn.mockRestore();

	expect(await screen.findByText("home screen")).toBeInTheDocument();
	expect(screen.queryByText("project screen")).toBeNull();
	expect(screen.queryByText("Not Found")).toBeNull();
	expect(router.state.location.pathname).toBe("/");
});
