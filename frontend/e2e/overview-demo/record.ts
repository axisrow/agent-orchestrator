import { execFileSync } from "node:child_process";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { expect, test, type Locator } from "@playwright/test";
import { installFakeAgent } from "../support/fake-bridge";
import { milestones, plan, plannedCount, prompt, snapshot } from "./scene";

const fps = 30;
const seconds = 60;
const chapters = [
	[
		0,
		"90 agents are already at work",
		"Nine projects are running in parallel. Each blue dot represents one simulated worker.",
	],
	[5, "Start a new project from Overview", "The other nine projects keep running."],
	[9, "One prompt", "Describe the app and let the orchestrator plan the work."],
	[15, "From one idea to ten tasks", "The orchestrator breaks Super App into independent tasks."],
	[20, "Ten new workers join the team", "Each worker takes one task. Watch the count climb from 90 to 100."],
	[25, "Follow one change through review", "Payments opens pull request #503. Automated checks start."],
	[27, "The payment test catches a bug", "A customer should only be charged once, even if the request times out."],
	[30, "The worker fixes the bug", "It updates the same pull request without another prompt."],
	[35, "The test runs again", "The worker pauses while the checks run. The rest of the team continues."],
	[38, "All 24 tests pass", "The payment service now handles retries safely."],
	[40, "Automated review begins", "The eye icon shows that the reviewer is inspecting the change."],
	[44, "Approved for merge", "The green check marks an approved review. Other pull requests are ready too."],
	[48, "Merge, then archive", "Workers close automatically as their pull requests merge."],
	[
		55,
		"10 tasks completed. 90 agents still working.",
		"Super App is complete. The original nine projects are still running.",
	],
] as const;

test("Overview · 100 agents", async ({ page, baseURL }) => {
	execFileSync("ffmpeg", ["-version"]);
	const errors: string[] = [];
	page.on("pageerror", (e) => errors.push(e.message));
	await page.route("**/*", (route) =>
		route
			.request()
			.url()
			.startsWith(baseURL + "/")
			? route.continue()
			: route.abort(),
	);
	await installFakeAgent(page);
	await page.addInitScript(() => {
		localStorage.setItem("ao.theme", "dark");
		localStorage.setItem("ao.sidebar.open", "false");
	});
	await page.goto("/#/overview");
	await page.getByRole("heading", { name: "Overview" }).waitFor();
	const rows = page.locator("[data-session-row]");
	const controls = page.getByRole("group", { name: "Workers" }).getByRole("button");
	await page.evaluate(async () => {
		await import("/e2e/overview-demo/prototype.tsx" as string);
	});
	const newTask = page.getByRole("button", { name: "New task", exact: true });
	const start = page.getByRole("button", { name: "Start task" });
	const input = page.getByRole("textbox", { name: "Task" });
	const payment = page.locator('[data-session-row][data-session-id="super-503"]');
	await expect(newTask).toBeVisible();
	const list = page.locator("main:has(> .overview-sticky-titlebar)");

	// The footer and pointer are recording annotations. All status cells and filters belong to AO.
	await page.addStyleTag({
		content: `
		.app-shell-root { height: calc(100vh - 100px) !important }
		#demo { position:fixed; inset:auto 0 0; height:100px; background:#101826; color:white;
			display:flex; align-items:center; gap:26px; padding:0 32px; border-top:1px solid #2e405b }
		#demo strong { font:700 14px system-ui; letter-spacing:2px; color:#9dcaff;
			border:1px solid #456a94; padding:6px 12px; border-radius:8px }
		#demo b { display:block; font-size:24px; line-height:1.35; letter-spacing:-.4px }
		#demo small { font-size:15px; line-height:1.6; color:#c6d3e6 }
		#demo section { margin-left:auto; display:grid; grid-template-columns:repeat(10,6px); gap:2px }
		#demo i { width:6px; height:6px; border-radius:50% }
		#pointer { position:fixed; width:20px; height:26px; pointer-events:none; z-index:2147483647;
			filter:drop-shadow(0 1px 3px #000); top:0; left:0; display:none }
	`,
	});
	await page.evaluate(() => {
		document.body.insertAdjacentHTML(
			"beforeend",
			`
			<footer id="demo"><strong>DEMO</strong><div><b></b><small></small></div>
				<section>${"<i></i>".repeat(100)}</section></footer>
			<svg id="pointer" viewBox="0 0 20 26"><path d="M1 1L18 15H11L15 23L11 25L7 16L1 21Z"
				fill="white" stroke="#131a26" stroke-width="1.5" stroke-linejoin="round"/></svg>`,
		);
	});

	const originalIds = snapshot(0).flatMap((p) => p.sessions.map((s) => s.id));
	const superIds = plan.map((_, i) => `super-${501 + i}`);
	async function update(time: number) {
		const projects = snapshot(time);
		const sessions = projects.flatMap((p) => p.sessions);
		const visible = sessions.filter((s) => !s.isTerminated);
		const active = visible.filter((s) => s.activity?.state === "active");
		const archived = sessions.filter((s) => s.isTerminated);
		const added = sessions.filter((s) => s.workspaceId === "super-app");
		expect(active.filter((s) => s.workspaceId !== "super-app").map((s) => s.id)).toEqual(originalIds);
		expect(added.map((s) => s.id)).toEqual(superIds.slice(0, added.length));
		await page.evaluate(async (data) => {
			window.__aoFakeAgent!.snapshot = () => data;
			await window.__qc!.invalidateQueries({ queryKey: ["workspaces"] });
			const workers = data.flatMap((p) => p.sessions);
			const ordered = [
				...workers.filter((s) => s.workspaceId !== "super-app"),
				...workers.filter((s) => s.workspaceId === "super-app"),
			];
			document.querySelectorAll<HTMLElement>("#demo i").forEach((el, i) => {
				const w = ordered[i];
				el.style.background = !w
					? "#354052"
					: w.isTerminated
						? "#61dfa9"
						: w.activity?.state === "idle"
							? "#8995a8"
							: i < 90
								? "#5aaaff"
								: "#c2a4ff";
			});
		}, projects);
		await expect(rows).toHaveCount(visible.length);
		expect(await rows.evaluateAll((els) => els.map((el) => el.getAttribute("data-session-id")))).toEqual(
			visible.map((s) => s.id),
		);
		await expect(controls.locator("span")).toHaveText(
			[active.length, 0, visible.length - active.length, 0, 0].map(String),
		);
		await expect(list.locator('[data-session-marker="running"]')).toHaveCount(active.length);
		if (time < 15) return;
		await expect(page.locator('section[data-project-id="super-app"]')).toBeVisible();
		await page.evaluate(({ time, added }) => window.showRun(time, added), { time, added });
		if (time <= 23) {
			const pending = plan.slice(added.length, plannedCount(time));
			await expect(page.locator(".planned")).toHaveCount(pending.length);
			if (pending.length) await expect(page.locator(".planned")).toHaveText(pending.map((title) => title + "Planned"));
		}
		if (time >= 23 && time <= 25) expect(active).toHaveLength(100);
		if (time >= 25 && time < 49) {
			await expect(payment.getByRole("link")).toHaveAttribute("href", "https://example.invalid/super-app/pull/503");
			const icon =
				time < 27
					? "clock-3"
					: time < 35
						? "circle-x"
						: time < 40
							? "clock-3"
							: time < 44
								? "eye"
								: time < 48
									? "circle-check"
									: "git-merge";
			await expect(payment.locator(".lucide-" + icon)).toBeVisible();
		}
		if (archived.length)
			await expect(page.getByTestId("overview-archived-count")).toHaveText(`Archived (${archived.length})`);
		if (time >= 55) {
			expect(archived.map((s) => s.id)).toEqual(superIds);
			expect(visible.map((s) => s.id)).toEqual(originalIds);
			await expect(page.getByText("Super App complete", { exact: true })).toBeVisible();
			await expect(page.getByText("10 PRs merged", { exact: true })).toBeVisible();
			await expect(page.getByText("10 workers archived", { exact: true })).toBeVisible();
		}
	}

	await update(0);
	await expect(page.locator("[data-project-row]")).toHaveCount(9);
	await page.evaluate(() => document.fonts.ready);
	await page.waitForTimeout(600);

	let x = 840,
		y = 380;
	async function moveTo(target: Locator, fraction: number) {
		const box = (await target.boundingBox())!;
		x += (box.x + box.width / 2 - x) * fraction;
		y += (box.y + box.height / 2 - y) * fraction;
		await page.mouse.move(x, y);
	}
	const frames = await mkdtemp(join(tmpdir(), "ao-overview-"));
	try {
		for (let frame = 0; frame < fps * seconds; frame++) {
			const time = frame / fps;
			const chapter = chapters.find(([start]) => time === start);
			if (chapter) {
				console.log(chapter[1]);
				await page.evaluate(([, title, subtitle]) => {
					document.querySelector("#demo b")!.textContent = title;
					document.querySelector("#demo small")!.textContent = subtitle;
				}, chapter);
			}
			if (time >= 1 && time <= 6) {
				const scroll = 480 * Math.sin((Math.PI * (time - 1)) / 5) ** 2;
				await list.evaluate((el, top) => {
					el.scrollTop = top;
				}, scroll);
			}
			if (time >= 6.5 && time < 8) await moveTo(newTask, 1 / (8 * fps - frame));
			if (time === 8) {
				await newTask.click();
				await expect(input).toBeFocused();
			}
			if (time >= 9 && time < 13) {
				const index = frame - 9 * fps;
				if (index % 5 === 0 && index / 5 < prompt.length) await input.pressSequentially(prompt[index / 5]);
			}
			if (time >= 12.5 && time < 15) await moveTo(start, 1 / (15 * fps - frame));
			if (time === 15) {
				await expect(input).toHaveValue(prompt);
				await start.click();
				await expect(input).toBeHidden();
				expect(await page.evaluate(() => window.demoPrompt)).toBe(prompt);
				await page.mouse.move(0, 0);
			}
			if (
				(time >= 15 && time <= 19 && (frame - 15 * fps) % 12 === 0) ||
				(time >= 20 && time <= 25 && frame % 10 === 0) ||
				(time >= 26 && time < 48 && frame % fps === 0) ||
				(time >= 48 && time <= 55 && frame % 6 === 0)
			)
				await update(time);
			const milestone = milestones.find(([at]) => time === at);
			if (milestone) {
				await expect(page.locator(".run-card")).toContainText(milestone[1]);
				await expect(page.locator(".pipeline .failed")).toHaveCount(time >= 27 && time < 38 ? 1 : 0);
			}
			if (chapter) await expect(page.locator("body")).not.toContainText(/\p{Script=Cyrillic}/u);
			// Seek the spinners per frame so recording speed doesn't change playback.
			await page.evaluate(
				({ x, y, time }) => {
					if (!document.querySelector("main.sidebar-hidden")) throw new Error("Sidebar reopened");
					for (const animation of document.getAnimations()) {
						if (animation instanceof CSSAnimation && animation.animationName === "spin") {
							animation.pause();
							animation.currentTime = time * 1000;
						}
					}
					const pointer = document.getElementById("pointer")!;
					pointer.style.display = time >= 6.5 && time < 15 ? "block" : "none";
					pointer.style.transform = `translate(${x}px,${y}px)`;
				},
				{ x, y, time },
			);
			await page.screenshot({ path: join(frames, `${frame}.jpg`), quality: 96, type: "jpeg" });
		}
		expect(errors).toEqual([]);
		const output = resolve("test-results/overview-super-app.mp4");
		execFileSync("ffmpeg", [
			"-v",
			"error",
			"-y",
			"-framerate",
			String(fps),
			"-i",
			join(frames, "%d.jpg"),
			"-vf",
			"scale=in_range=full:out_range=tv",
			"-c:v",
			"libx264",
			"-crf",
			"16",
			"-pix_fmt",
			"yuv420p",
			"-color_range",
			"tv",
			"-movflags",
			"+faststart",
			output,
		]);
		// Chromium can drop a composited footer tile even when its DOM is visible.
		const badge = execFileSync(
			"ffmpeg",
			[
				"-v",
				"error",
				"-i",
				output,
				"-vf",
				"crop=138:72:38:970,signalstats,metadata=print:key=lavfi.signalstats.YMAX:file=-",
				"-f",
				"null",
				"-",
			],
			{ encoding: "utf8" },
		);
		const peaks = Array.from(badge.matchAll(/YMAX=(\d+)/g), (match) => Number(match[1]));
		expect(peaks).toHaveLength(fps * seconds);
		expect(Math.min(...peaks), "Missing DEMO badge in the encoded video").toBeGreaterThan(90);
		console.log(output);
	} finally {
		await rm(frames, { recursive: true, force: true });
	}
});
