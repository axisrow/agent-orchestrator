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

type SshTestState = { opened: unknown[][]; sent: string[]; closed: number[] };
type SshTestWindow = Window & { __aoSshTest: SshTestState };
type SshTestXterm = { buffer: { active: { getLine: (line: number) => { translateToString: (trimRight?: boolean) => string } | undefined } } };

test("a verified SSH session shows its terminal for viewing only @P0", async ({ page }, testInfo) => {
	await installFakeBridge(page);
	await page.addInitScript(() => {
		Object.assign(window, { __aoFakeAgent: { snapshot: () => [] } });
	});
	await page.addInitScript(() => {
		const state: SshTestState = { opened: [], sent: [], closed: [] };
		(window as unknown as SshTestWindow).__aoSshTest = state;
		const ao = (window as unknown as { ao: AoBridge }).ao;
		ao.readSshHost = async () => ({
			hostId: "h_01234567-1234-1234-1234-123456789abc", apiVersion: 1,
			projects: [{ id: "p", name: "demo" }], sessions: [{ id: "s1", projectId: "p" }],
		});
		ao.sshTerminal = {
			open: async (target, session) => {
				state.opened.push([target, session]);
				return 7;
			},
			send: (_id, frame) => { state.sent.push(frame); },
			close: (id) => { state.closed.push(id); },
			onFrame: (_id, listener) => {
				setTimeout(() => {
					listener('{"ch":"system","type":"ready"}');
					listener('{"ch":"terminal","id":"s1","type":"opened"}');
					listener(`{"ch":"terminal","id":"s1","type":"data","data":"${btoa("hello from the SSH host")}"}`);
				}, 0);
				return () => undefined;
			},
		};
	});
	const state = () => page.evaluate(() => (window as unknown as SshTestWindow).__aoSshTest);
	const terminal = page.locator("[aria-label='Session terminal']");
	// The dev-only xterm handle sits on the host inside the labelled shell.
	const firstLine = () => terminal.locator(".terminal-xterm-host").evaluate((element) => {
		const xterm = (element as HTMLElement & { __aoXtermForTest?: SshTestXterm }).__aoXtermForTest;
		return xterm?.buffer.active.getLine(0)?.translateToString(true) ?? "";
	});

	await page.goto("/#/");
	await page.getByRole("button", { name: "Connect to a remote host" }).click();
	const form = page.getByRole("dialog", { name: "Connect to a remote host" }).locator("form").filter({ has: page.locator('input[name="user"]') });
	await form.locator('input[name="port"]').fill("24817");
	await form.locator('input[name="user"]').fill("fixture");
	await form.getByRole("button", { name: "Connect" }).click();
	await expect(page).toHaveURL(/\/ssh\/h_01234567-1234-1234-1234-123456789abc/);
	// The list is read-only: nothing was asked of the terminal bridge yet.
	expect((await state()).opened).toEqual([]);

	await page.getByRole("button", { name: "demo · p" }).click();
	await expect(page.getByText("p · s1")).toBeVisible();
	await page.screenshot({ path: testInfo.outputPath("ssh-session-list.png") });
	await page.getByRole("button", { name: "Open terminal" }).click();
	await expect(page).toHaveURL(/session=s1/);
	await expect.poll(async () => (await state()).opened).toEqual([[{ host: "127.0.0.1", port: 24817, user: "fixture" }, "s1"]]);
	await expect.poll(firstLine).toBe("hello from the SSH host");
	await page.screenshot({ path: testInfo.outputPath("ssh-session-terminal.png") });

	// Viewing never becomes typing: the pane refuses input before the bridge.
	await terminal.getByRole("textbox", { name: "Terminal input" }).focus();
	await page.keyboard.type("rm -rf /");
	await page.keyboard.press("Enter");
	await page.waitForTimeout(300);
	expect((await state()).sent.filter((frame) => frame.includes('"type":"data"'))).toEqual([]);

	await page.getByRole("button", { name: "Back" }).click();
	await expect(page.getByRole("button", { name: "Open terminal" })).toBeVisible();
	await expect(terminal).toHaveCount(0);
	await expect.poll(async () => (await state()).closed).toEqual([7]);
});
