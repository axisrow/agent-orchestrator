import { act, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { fleetAt } from "./fleet";
import { APP_LOCALES } from "../../shared/ui-locale";
import { demoFormat, demoLocale, demoMessages } from "./messages";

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
	const cycle = Array.from({ length: 32 }, (_, tick) => fleetAt(tick, 1)[0])
		.filter((row) => row.hostState === "Active")
		.map((row) => row.displayStatus);
	expect(new Set(cycle).size).toBe(8);
	expect(fleetAt(32, 1).map((w) => w.events)).toEqual(start.map((w) => w.events));
});

it("rotates host states and freezes the event history during idle and offline steps", () => {
	for (const seed of [1, 2, 3]) {
		const cycle = Array.from({ length: 32 }, (_, tick) => fleetAt(tick, seed));
		for (const frame of cycle) {
			expect(frame.filter((row) => row.hostState === "Active")).toHaveLength(50);
			expect(frame.filter((row) => row.hostState === "Idle")).toHaveLength(25);
			expect(frame.filter((row) => row.hostState === "Offline")).toHaveLength(25);
		}
		for (let i = 0; i < 4; i++) {
			expect(new Set(cycle.map((frame) => frame[i].hostState))).toEqual(
				new Set(["Active", "Idle", "Offline"]),
			);
		}
	}
	const last = fleetAt(15, 1)[0];
	for (const tick of [16, 23, 24, 31]) {
		const row = fleetAt(tick, 1)[0];
		expect(row.events).toEqual(last.events);
		expect(row.updatedAt).toEqual(last.updatedAt);
		expect(row.displayStatus).toBe(tick < 24 ? "Host idle" : "Host offline");
	}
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
	render(<FleetDemo language="en" />);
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
	const choose = (label: string, value: string) =>
		fireEvent.change(screen.getByLabelText(label), { target: { value } });
	choose("Group by", "host");
	const groups = () =>
		screen
			.getAllByRole("region")
			.map((section) => within(section).getAllByTestId("board-session-card").length);
	expect(groups()).toEqual([25, 25, 25, 25]);
	fireEvent.click(screen.getByRole("button", { name: "Linux VPS Offline" }));
	expect(groups()).toEqual([25]);
	choose("Host status", "Active");
	expect(screen.getByText("No workers match these filters.")).toBeVisible();
	choose("Host", "");
	expect(groups()).toEqual([25, 25]);
	choose("Host status", "");
	choose("Group by", "project");
	expect(groups()).toEqual([20, 20, 20, 20, 20]);
	fireEvent.change(screen.getByLabelText("Project"), { target: { value: "cedar-atlas" } });
	expect(snapshot()).toHaveLength(20);
	fireEvent.change(screen.getByLabelText("Host"), { target: { value: "Mac" } });
	expect(snapshot()).toHaveLength(5);
	fireEvent.click(screen.getAllByTestId("board-session-card")[0]);
	expect(screen.getByRole("contentinfo")).toHaveTextContent(/sim-\d+ · cedar-atlas · Mac.*Queued/);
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

it("provides complete localized demo chrome and preserves the explicit simulation disclaimer", async () => {
	const english = demoMessages("en");
	for (const locale of APP_LOCALES) {
		const labels = demoMessages(locale);
		expect(Object.keys(labels).sort()).toEqual(Object.keys(english).sort());
		expect(Object.values(labels).every((label) => label.trim().length > 0)).toBe(true);
		expect(demoFormat(labels.workers, { visible: 100, total: 100 })).toContain("100");
	}
	expect(demoLocale("ru-RU")).toBe("ru");
	expect(demoLocale("unknown")).toBe("en");
	const { FleetDemo } = await import("./FleetDemo");
	render(<FleetDemo language="ru-RU" />);
	expect(screen.getByText("SuperAO ДЕМО · Только симуляция")).toBeVisible();
	expect(screen.getByText("Задачи не отправляются · Нет реальных агентов, CI и проверок")).toBeVisible();
	expect(screen.getAllByTestId("board-session-card")).toHaveLength(100);
	const state = screen.getByLabelText("Статус хоста");
	fireEvent.change(state, { target: { value: "Offline" } });
	expect(screen.getAllByTestId("board-session-card")).toHaveLength(25);
});
