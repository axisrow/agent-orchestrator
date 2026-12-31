import { act, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { fleetAt } from "./fleet";

afterEach(() => {
	vi.useRealTimers();
	vi.unstubAllGlobals();
	vi.restoreAllMocks();
});

it("replays 100 distinct workers from the same seed across all eight phases", () => {
	const start = fleetAt(0, 1);
	expect(start).toHaveLength(100);
	expect(new Set(start.map(({ id }) => id)).size).toBe(100);
	expect(fleetAt(0, 1)).toEqual(start);
	expect(fleetAt(0, 2)).not.toEqual(start);
	const cycle = Array.from({ length: 32 }, (_, tick) => fleetAt(tick, 1)[0].displayStatus);
	expect(new Set(cycle).size).toBe(8);
	expect(fleetAt(32, 1).map((w) => w.events)).toEqual(start.map((w) => w.events));
});

it("plays, filters, inspects and resets the board without touching live data or transports", async () => {
	const access = vi.fn(() => {
		throw new Error("Live access from demo");
	});
	for (const name of ["fetch", "WebSocket", "EventSource", "XMLHttpRequest"]) {
		vi.stubGlobal(name, access);
	}
	vi.stubGlobal("ao", new Proxy({}, { get: access }));
	vi.spyOn(Storage.prototype, "getItem").mockImplementation(access);
	vi.spyOn(Storage.prototype, "setItem").mockImplementation(access);
	const { FleetDemo } = await import("./FleetDemo");
	vi.useFakeTimers();
	render(<FleetDemo />);
	const snapshot = () => screen.getAllByTestId("board-session-card").map((card) => card.textContent);
	const initial = snapshot();
	expect(initial).toHaveLength(100);
	expect(screen.getByText(/DEMO · Simulated data only/)).toBeVisible();
	expect(screen.getAllByTestId("board-column")).toHaveLength(4);
	const advance = (ms: number) => act(() => vi.advanceTimersByTime(ms));
	advance(2000);
	expect(snapshot()).not.toEqual(initial);
	fireEvent.click(screen.getByText("Pause"));
	advance(6000);
	expect(screen.getByText("Step 1")).toBeVisible();
	fireEvent.change(screen.getByLabelText("Project"), { target: { value: "cedar-atlas" } });
	expect(snapshot()).toHaveLength(20);
	fireEvent.change(screen.getByLabelText("Host"), { target: { value: "sim-east" } });
	expect(snapshot()).toHaveLength(5);
	fireEvent.click(screen.getAllByTestId("board-session-card")[0]);
	expect(screen.getByRole("contentinfo")).toHaveTextContent(/sim-\d+ · cedar-atlas · sim-east.*Queued/);
	fireEvent.change(screen.getByLabelText("Step duration"), { target: { value: "1" } });
	fireEvent.click(screen.getByText("Resume"));
	advance(1000);
	expect(screen.getByText("Step 2")).toBeVisible();
	fireEvent.click(screen.getByText("Reset"));
	advance(3000);
	expect(snapshot()).toEqual(initial);
	expect(screen.getByText("Step 0")).toBeVisible();
	fireEvent.change(screen.getByLabelText("Seed"), { target: { value: "2" } });
	expect(snapshot()).not.toEqual(initial);
	expect(access).not.toHaveBeenCalled();
});
