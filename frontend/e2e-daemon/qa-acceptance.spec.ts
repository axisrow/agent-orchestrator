import { expect, test } from "@playwright/test";
import { installFakeBridge } from "../e2e/support/fake-bridge";
import { openInspector } from "../e2e/support/open-inspector";

const apiPort = Number(process.env.AO_QA_API_PORT ?? 39124);
const api = `http://127.0.0.1:${apiPort}`;
const sid = "qa-test-worker";
const projectId = "qa-test-project";
const url = "https://github.com/example/test-fixture/pull/7";
const head = "a".repeat(40);
const previousHead = "b".repeat(40);

// Real renderer, synthetic daemon API and bridge. Never access a real PR or
// daemon, never attempt to merge. The Go daemon gate is tested separately.
test("QA must be known before offering merge, and a current pass unlocks it", async ({ page, baseURL }, testInfo) => {
	const now = new Date().toISOString();
	const facts = { url, number: 7, state: "open", ci: "passing", review: "approved", mergeability: "mergeable", reviewComments: false, updatedAt: now };
	const pr = {
		...facts, htmlUrl: url, provider: "github", title: "Synthetic QA PR", repo: "example/test-fixture", author: "fixture",
		sourceBranch: "qa-test", targetBranch: "main", headSha: head, additions: 1, deletions: 0, changedFiles: 1,
		ci: { state: "passing", failingChecks: [], autoInjectCI: true },
		review: { decision: "approved", hasUnresolvedHumanComments: false, unresolvedBy: [] },
		mergeability: { state: "mergeable", reasons: [], prUrl: url, conflictFiles: [] },
		observedAt: now, lastSeenAt: now, ciObservedAt: now, reviewObservedAt: now,
	};
	const project = {
		id: projectId, name: "QA fixture", kind: "single_repo", path: "/tmp/qa-fixture", repo: "example/test-fixture", defaultBranch: "main",
		config: { qaMode: "manual", worker: { agent: "codex" }, orchestrator: { agent: "codex" } },
	};
	const worker = {
		id: sid, projectId, displayName: "QA fixture worker", harness: "codex", kind: "worker", mode: "chat", status: "mergeable",
		statusReadiness: "ready", activity: { state: "idle" }, branch: "qa-test", createdAt: now, updatedAt: now, prs: [facts],
		autoInjectReview: true, autoInjectCI: true, autoReviewEnabled: false,
	};
	const older = {
		id: "old", prUrl: url, targetSha: previousHead, sessionId: sid, qaSessionId: "old-qa", status: "complete", verdict: "passed",
		createdAt: now, triggerSource: "manual", scenarios: [{ outcome: "passed", title: "Old run", action: "fixture", expected: "12", actual: "12", evidence: "old proof" }],
	};
	const current = {
		...older, id: "new", qaSessionId: "new-qa", targetSha: head,
		scenarios: [{ outcome: "passed", title: "Current run", action: "fixture", expected: "12", actual: "12", evidence: "current proof" }],
	};
	let stage: "ready" | "running" | "done" = "ready";
	let calls = 0;
	let firstQARequestSeen = false;
	let releaseFirstQA!: () => void;
	const holdFirstQA = new Promise<void>((resolve) => { releaseFirstQA = resolve; });
	const errors: string[] = [];
	page.on("pageerror", (error) => errors.push(String(error)));
	await page.context().route("**/*", async (route) => {
		const request = route.request();
		const requestUrl = new URL(request.url());
		if (requestUrl.origin === baseURL) return route.continue();
		if (requestUrl.origin !== api) return route.abort();
		const path = requestUrl.pathname;
		const method = request.method();
		const headers = { "Access-Control-Allow-Origin": "*", "Access-Control-Allow-Headers": "*", "Access-Control-Allow-Methods": "GET,POST,OPTIONS" };
		const json = (data: unknown, status = 200) => route.fulfill({ status, headers, json: data });
		if (method === "OPTIONS") return route.fulfill({ status: 204, headers });
		if (path === "/api/v1/projects") return json({ projects: [project] });
		if (path === "/api/v1/sessions") return json({ sessions: [worker] });
		if (path === `/api/v1/projects/${projectId}`) return json({ status: "ok", project });
		if (path === `/api/v1/sessions/${sid}`) return json({ session: worker });
		if (path === `/api/v1/sessions/${sid}/pr`) return json({ sessionId: sid, prs: [pr], linkedPrs: [] });
		if (path === `/api/v1/sessions/${sid}/reviews`) return json({ reviews: [] });
		if (path === `/api/v1/sessions/${sid}/qa`) {
			if (!firstQARequestSeen) {
				firstQARequestSeen = true;
				await holdFirstQA;
			}
			const run = stage === "ready" ? undefined : stage === "running" ? { ...current, status: "running", verdict: "", scenarios: [] } : current;
			return json({ mode: "manual", runs: run ? [run, older] : [older], prs: [{ prUrl: url, targetSha: head, canStart: !run, autoStart: false, staleRun: older, run }] });
		}
		if (path === `/api/v1/sessions/${sid}/qa/trigger` && method === "POST") {
			calls++;
			expect(request.postDataJSON()).toEqual({ prUrl: url });
			stage = "running";
			return json({});
		}
		if (path.includes("/merge") && method === "POST") throw new Error("Unexpected merge request");
		return json({ error: { code: "NOT_FOUND", message: "fixture unavailable" } }, 404);
	});
	await installFakeBridge(page, { daemonState: "ready", daemonPort: apiPort });
	await page.goto(`/#/projects/${projectId}/sessions/${sid}`);
	try {
		const inspector = await openInspector(page);
		const card = inspector.locator("article").filter({ hasText: "PR #7" });
		const merge = card.getByRole("button", { name: "Merge PR #7" });
		await expect(card).toBeVisible();
		await expect.poll(() => firstQARequestSeen).toBe(true);
		await expect(card.getByText("Synthetic QA PR")).toBeVisible();
		await card.screenshot({ path: testInfo.outputPath("qa-loading.png") });
		await expect(merge).toHaveCount(0);
		releaseFirstQA();
		await expect(card.getByRole("button", { name: "Run QA" })).toBeVisible();
		await expect(merge).toHaveCount(0);
		await card.getByText("Previous runs (1)", { exact: false }).click();
		await expect(card.getByText(/Outdated/).first()).toBeVisible();
		await card.getByText(/Scenarios and evidence/).click();
		await expect(card.getByText("old proof")).toBeVisible();
		await card.getByRole("button", { name: "Run QA" }).click();
		await expect.poll(() => calls).toBe(1);
		await expect(card.getByText("Testing…")).toBeVisible();
		await expect(merge).toHaveCount(0);
		stage = "done";
		await expect(card.getByText("Passed", { exact: true })).toBeVisible({ timeout: 10_000 });
		await expect(merge).toBeVisible();
		await card.getByText(/Scenarios and evidence/).first().click();
		await expect(card.getByText("current proof")).toBeVisible();
		await card.screenshot({ path: testInfo.outputPath("qa-passed.png") });
		expect(errors).toEqual([]);
	} finally {
		releaseFirstQA();
	}
});
