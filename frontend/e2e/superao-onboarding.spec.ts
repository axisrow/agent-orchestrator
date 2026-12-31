import { expect, test } from "@playwright/test";
import type { AoBridge } from "../src/preload";
import { agentReadiness } from "../src/renderer/test/agent-readiness-fixtures";
import { installFakeAgent } from "./support/fake-bridge";

test("SuperAO resumes, skips and reopens setup on an empty desktop @P0", async ({ page }) => {
	await installFakeAgent(page, { emptyWorkspace: true, superLaunch: "fresh" });
	await page.goto("/#/");
	const setup = page.getByTestId("first-run-onboarding");
	await setup.getByRole("button", { name: "This computer" }).click();
	await expect(setup.getByText("Check local tools")).toBeVisible();
	await page.reload();
	await expect(setup.getByText("Check local tools")).toBeVisible();
	await setup.getByRole("button", { name: "Continue" }).click();
	await expect(setup.getByText("Start your first project")).toBeVisible();
	await setup.getByRole("button", { name: "Back" }).click();
	await setup.getByRole("button", { name: "Skip" }).click();
	await page.reload();
	await page.getByRole("button", { name: "Set up SuperAO" }).click();
	await expect(setup.getByText("Where do you want to work?")).toBeVisible();
});

for (const [label, options] of [
	["standard AO", { emptyWorkspace: true }],
	["existing empty SuperAO", { emptyWorkspace: true, superLaunch: "existing" }],
	["existing project", { superLaunch: "fresh" }],
] as const) {
	test(label + " opens without setup @P0", async ({ page }) => {
		await installFakeAgent(page, options);
		await page.goto("/#/");
		await expect(page.getByText("Star Us", { exact: true })).toBeVisible();
		await expect(page.getByTestId("first-run-onboarding")).toHaveCount(0);
		expect(await page.evaluate(() => localStorage.getItem("superao.firstRun.page"))).toBeNull();
	});
}

test("local setup stops for approval before creating a project or starting an agent @P0", async ({ page }) => {
	const selectedPath = "/repos/first-project";
	await installFakeAgent(page, { emptyWorkspace: true, superLaunch: "fresh" });
	const writes: string[] = [];
	await page.route("http://127.0.0.1:8080/api/v1/**", async (route) => {
		const pathname = new URL(route.request().url()).pathname;
		if (pathname === "/api/v1/agents/readiness" || pathname === "/api/v1/agents/readiness/ensure") {
			await route.fulfill({ json: { agents: [agentReadiness("codex", "Codex")] } });
			return;
		}
		if (pathname === "/api/v1/imports/validate") {
			await route.fulfill({ json: {
				importKind: "project", isValid: true, blockingErrors: [], nextStep: "continue", childRepos: [],
				root: { repoPath: selectedPath, isRepo: true, hasCommit: true, hasOrigin: true, isEmptyFolder: false, needsGitInit: false, requiredActions: [], blockingErrors: [] },
			} });
			return;
		}
		if (route.request().method() === "POST") writes.push(pathname);
		await route.fulfill({ json: { agents: [], jobs: [], plans: [] } });
	});
	await page.goto("/#/");
	await page.evaluate((path) => {
		const bridge = (window as unknown as { ao: AoBridge }).ao;
		bridge.app.chooseDirectory = async () => path;
		bridge.app.getRepositoryBranch = async () => "main";
	}, selectedPath);
	const setup = page.getByTestId("first-run-onboarding");
	await setup.getByRole("button", { name: "This computer" }).click();
	await setup.getByRole("button", { name: "Continue" }).click();
	await setup.getByRole("button", { name: "Open a local folder" }).click();
	await expect(page.getByRole("button", { name: "Create and start", exact: true })).toBeVisible();
	await expect(setup).toHaveCount(0);
	expect(writes.filter((path) => /^\/api\/v1\/(projects|orchestrators|sessions|import)(\/|$)/.test(path))).toEqual([]);
});

test("remote guidance allows a local start without changing settings @P0", async ({ page }) => {
	await installFakeAgent(page, { emptyWorkspace: true, superLaunch: "fresh" });
	await page.goto("/#/");
	const setup = page.getByTestId("first-run-onboarding");
	await setup.getByRole("button", { name: "Remote hosts" }).click();
	await expect(setup.getByText(/enable Developer mode/)).toBeVisible();
	await setup.getByRole("button", { name: "This computer" }).click();
	await expect(setup.getByText("Check local tools")).toBeVisible();
});
