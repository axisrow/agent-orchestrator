import { expect, test } from "@playwright/test";
import type { AoBridge } from "../src/preload";
import { installFakeBridge } from "./support/fake-bridge";

test("Get started offers remote setup by keyboard without signing in or pairing @P0", async ({ page }) => {
	await installFakeBridge(page);
	await page.addInitScript(() => {
		Object.assign(window, { __aoFakeAgent: { snapshot: () => [] } });
	});
	await page.goto("/#/");
	const card = page.getByRole("button", { name: "Connect to a remote host" });
	await expect(card).toBeVisible();
	await page.evaluate(() => {
		const { cloud, remotes } = (window as unknown as { ao: AoBridge }).ao;
		const unexpected = async () => {
			document.body.dataset.remoteAction = "unexpected";
			throw new Error("Unexpected remote action");
		};
		cloud.signIn = remotes.list = remotes.add = remotes.connect = unexpected;
	});
	const workspace = page.getByRole("button", { name: "Open a workspace" });
	await workspace.focus();
	await page.keyboard.press("Tab");
	await expect(card).toBeFocused();
	await page.keyboard.press("Enter");
	const dialog = page.getByRole("dialog", { name: "Connect to a remote host" });
	await expect(dialog).toContainText("AO Cloud");
	await expect(dialog).toContainText("work locally");
	await expect(dialog.getByRole("textbox")).toHaveCount(0);
	await page.keyboard.press("Escape");
	await expect(dialog).toHaveCount(0);
	await expect(card).toBeFocused();
	await page.keyboard.press("Space");
	await dialog.getByRole("button", { name: "Cancel" }).click();
	await expect(card).toBeFocused();
	await expect(page.locator("body")).not.toHaveAttribute("data-remote-action", "unexpected");
	await expect(page.getByText("Get started", { exact: true })).toBeVisible();
});
