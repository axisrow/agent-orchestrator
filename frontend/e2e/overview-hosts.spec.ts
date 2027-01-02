import { expect, test } from "@playwright/test";
import type { AoBridge } from "../src/preload";
import { installFakeAgent } from "./support/fake-bridge";

test("the logo opens the host overview from Get started without projects", async ({ page }) => {
	await installFakeAgent(page);
	await page.addInitScript(() => {
		window.__aoFakeAgent!.snapshot = () => [];
	});
	await page.route("**/api/v1/**", (route) => route.fulfill({ status: 404, json: {} }));
	await page.route("**/api/v1/system/processes", (route) => route.fulfill({
		json: { disabled: false, trees: [], host: { usedBytes: 2 ** 32, totalBytes: 2 ** 34 } },
	}));
	await page.goto("/");
	await expect(page.getByText("Get started", { exact: true })).toBeVisible();
	await page.screenshot({ path: test.info().outputPath("start.png") });
	await page.getByRole("button", { name: "Open overview" }).click();
	await expect(page).toHaveURL(/overview/);
	const hosts = page.getByRole("region", { name: "Hosts" });
	await expect(hosts.getByText("This computer")).toBeVisible();
	await expect(hosts.getByText("4 GB / 16 GB")).toBeVisible();
	await expect(hosts.getByText("0", { exact: true })).toBeVisible();
	await expect(hosts.getByText("Unknown")).toHaveCount(2);
	await page.screenshot({ path: test.info().outputPath("overview.png") });
});

test("developer mode opens the existing Remote hosts settings with authentication intact", async ({ page }) => {
	await installFakeAgent(page);
	await page.addInitScript(() => {
		window.__aoFakeAgent!.snapshot = () => [];
		localStorage.setItem("ao.developerMode", "true");
	});
	await page.route("**/api/v1/**", (route) => route.fulfill({ status: 404, json: {} }));
	await page.goto("/");
	await page.getByRole("button", { name: "Open overview" }).click();
	const hosts = page.getByRole("region", { name: "Hosts" });
	await expect(hosts.getByText("Unknown")).toHaveCount(4);
	await page.screenshot({ path: test.info().outputPath("partial.png") });
	await hosts.getByRole("button", { name: "Connect to a remote host" }).press("Enter");
	await expect(page.getByText("Sign in to connect remote hosts.")).toBeVisible();
	await page.keyboard.press("Escape");
	await expect(hosts).toBeVisible();
});

test("empty Overview offers remote setup without developer mode or implicit pairing @P0", async ({ page }) => {
	await installFakeAgent(page);
	await page.addInitScript(() => {
		window.__aoFakeAgent!.snapshot = () => [];
	});
	await page.route("**/api/v1/**", (route) => route.fulfill({ status: 404, json: {} }));
	await page.goto("/");
	await page.getByRole("button", { name: "Open overview" }).click();
	const hosts = page.getByRole("region", { name: "Hosts" });
	const setup = hosts.getByRole("button", { name: "Connect to a remote host" });
	await expect(setup).toBeVisible();
	await page.evaluate(() => {
		const { cloud, remotes } = (window as unknown as { ao: AoBridge }).ao;
		const unexpected = async () => {
			document.body.dataset.remoteAction = "unexpected";
			throw new Error("Unexpected remote action");
		};
		cloud.signIn = remotes.list = remotes.add = remotes.connect = unexpected;
	});
	await setup.press("Enter");
	const dialog = page.getByRole("dialog", { name: "Connect to a remote host" });
	await expect(dialog).toContainText("work locally");
	await page.screenshot({ path: test.info().outputPath("overview-setup.png") });
	await dialog.getByRole("button", { name: "Cancel" }).click();
	await expect(dialog).toHaveCount(0);
	await expect(setup).toBeFocused();
	await expect(page).toHaveURL(/overview/);
	await expect(page.locator("body")).not.toHaveAttribute("data-remote-action", "unexpected");
});
