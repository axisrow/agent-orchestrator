import { fireEvent, render, screen } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { appI18n } from "../../i18n";
import { ProxyRow } from "./GeneralSettingsSection";

const { update, useSettings, useUpdateProxyURL } = vi.hoisted(() => ({
	update: vi.fn(),
	useSettings: vi.fn(),
	useUpdateProxyURL: vi.fn(),
}));

vi.mock("../../hooks/useSettings", () => ({
	useSettings,
	useUpdateProxyURL,
}));

function mockSettings(partial: Record<string, unknown>) {
	vi.mocked(useSettings).mockReturnValue({
		settings: partial as never,
		isLoading: false,
		error: undefined,
	});
	vi.mocked(useUpdateProxyURL).mockReturnValue({
		update,
		saving: false,
		error: undefined,
	});
}

beforeEach(async () => {
	await appI18n.changeLanguage("en");
	update.mockReset();
});

describe("ScmProxyRow", () => {
	it("labels the field by the user's job, not internal SCM vocabulary", () => {
		mockSettings({ scmProxyUrl: "", scmProxyActiveLayer: "direct" });
		render(<ProxyRow target="scm" />);
		expect(screen.getByText("GitHub & GitLab proxy")).toBeInTheDocument();
	});

	it("shows the active layer line for each resolution layer", () => {
		mockSettings({ scmProxyUrl: "socks5h://127.0.0.1:10808", scmProxyActiveLayer: "setting" });
		const { unmount } = render(<ProxyRow target="scm" />);
		expect(screen.getByText(/Active now: socks5h:\/\/127\.0\.0\.1:10808/)).toBeInTheDocument();
		unmount();

		mockSettings({ scmProxyUrl: "", scmProxyActiveLayer: "env" });
		render(<ProxyRow target="scm" />);
		expect(screen.getByText(/Active now: proxy environment variables/)).toBeInTheDocument();
		unmount();

		mockSettings({ scmProxyUrl: "", scmProxyActiveLayer: "direct" });
		render(<ProxyRow target="scm" />);
		expect(screen.getByText(/Active now: direct connection/)).toBeInTheDocument();
	});

	it("hides the active-layer line when the daemon predates the field", () => {
		mockSettings({ scmProxyUrl: "" });
		render(<ProxyRow target="scm" />);
		expect(screen.queryByText(/Active now:/)).not.toBeInTheDocument();
	});
});

describe("Codex proxy", () => {
	it("hides the setting on older daemons", () => {
		mockSettings({ scmProxyUrl: "" });
		render(<ProxyRow target="codex" />);
		expect(screen.queryByRole("button", { name: "Edit Codex proxy" })).not.toBeInTheDocument();
	});

	it("edits and clears the Codex URL independently of SCM", () => {
		mockSettings({ codexProxyUrl: "http://old.test:80", scmProxyUrl: "http://scm.test:8080", scmProxyActiveLayer: "direct" });
		render(<ProxyRow target="codex" />);
		expect(useUpdateProxyURL).toHaveBeenCalledWith("codex");
		expect(screen.getByText("http://old.test:80")).toBeInTheDocument();
		expect(screen.queryByText(/Active now:/)).not.toBeInTheDocument();
		for (const value of ["socks5h://localhost:1080", ""]) {
			fireEvent.click(screen.getByRole("button", { name: "Edit Codex proxy" }));
			const input = screen.getByRole("textbox", { name: "Codex proxy" });
			fireEvent.change(input, { target: { value } });
			fireEvent.blur(input);
			expect(update).toHaveBeenLastCalledWith(value);
		}
	});
});
