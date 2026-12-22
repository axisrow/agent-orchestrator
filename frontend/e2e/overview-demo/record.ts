import { execFileSync } from "node:child_process";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { expect, test, type Locator } from "@playwright/test";
import { installFakeAgent } from "../support/fake-bridge";
import { plan, plannedCount, prompt, reply, snapshot, timings as at } from "./scene";

const fps = 30;
const seconds = 80;
const labels = {
	available: "Available in AO",
	branch: "Demo branch only",
	concept: "Not in AO yet",
};
const chapters = [
	[
		0,
		"branch",
		"#511",
		"Worker counters and PR icons",
		"90 simulated sessions across nine projects. Only 26 agents are working.",
	],
	[5, "concept", "#534", "Start a group from Overview", "Today, New task opens a single worker in a selected project."],
	[
		12,
		"concept",
		"#512",
		"Turn one prompt into a plan",
		"The proposed queue needs plan approval. This demo assumes it was granted.",
	],
	[
		17,
		"concept",
		"#512",
		"Launch workers as tasks become ready",
		"AO can start individual workers. Group scheduling is simulated.",
	],
	[
		22,
		"concept",
		"#535",
		"Answer a worker in Overview",
		"Chat already supports questions. Here, you can reply without leaving the list.",
	],
	[
		28,
		"available",
		"",
		"Track pull requests and CI",
		"AO tracks checks on linked PRs. This payment failure is simulated.",
	],
	[
		33,
		"available",
		"",
		"Send failed checks to the worker",
		"With CI feedback enabled, the worker can fix the issue and push again.",
	],
	[
		38,
		"concept",
		"#536",
		"Review at a glance",
		"AO already runs reviews. This summary would bring the result into Overview.",
	],
	[
		45,
		"concept",
		"#536",
		"Follow the fix without opening the PR",
		"See who owns the next step and whether you need to act.",
	],
	[
		51,
		"concept",
		"#531",
		"Unattended merge",
		"Merge is simulated. AO approval alone cannot authorize it.",
	],
	[
		56,
		"concept",
		"#535",
		"Reply from the same queue",
		"Notifications paused for your answer while the other workers continued.",
	],
	[
		62,
		"concept",
		"#535",
		"Confirm the worker resumed",
		"The question clears after delivery. A new turn confirms work has resumed.",
	],
	[
		65,
		"concept",
		"#532",
		"Archive only eligible workers",
		"The proposed policy requires confirmed idle status and no open PRs.",
	],
	[
		70,
		"concept",
		"#532",
		"One task left",
		"Ending a session after merge is an existing option. Archiving without stopping it is proposed.",
	],
	[
		75,
		"concept",
		"#534",
		"10 tasks completed. 90 sessions remain.",
		"This group report is a prototype. All results in the demo are simulated.",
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
	// The modal hides background controls from the accessibility tree.
	const controls = page.locator('[role="group"][aria-label="Workers"] button');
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
		#demo div { min-width:0 }
		#demo b { display:flex; align-items:center; gap:14px; font-size:22px; line-height:1.5; letter-spacing:-.35px }
		#demo em { font:600 14px/1.5 system-ui; letter-spacing:.1px; padding:2px 9px;
			color:#ffcf8b; background:#47321f; border-radius:6px; white-space:nowrap }
		#demo em[data-kind="available"] { color:#82edbe; background:#163d34 }
		#demo em[data-kind="branch"] { color:#bcd8ff; background:#203e61 }
		#demo small { font-size:15px; line-height:1.6; color:#c6d3e6 }
		#demo output { margin-left:auto; text-align:right; color:#b5c8e3; font-size:14px; font-variant-numeric:tabular-nums }
		#demo output span { display:block; font-size:22px; font-weight:600; color:white }
		#demo section { display:grid; grid-template-columns:repeat(10,6px); gap:2px }
		#demo i { width:6px; height:6px; border-radius:50% }
		#pointer { position:fixed; width:20px; height:26px; pointer-events:none; z-index:2147483647;
			filter:drop-shadow(0 1px 3px #000); top:0; left:0; display:none }
	`,
	});
	await page.evaluate(() => {
		document.body.insertAdjacentHTML(
			"beforeend",
			`
			<footer id="demo"><strong>DEMO</strong><div><b><em></em><span></span></b><small></small></div>
				<output><span></span>sessions</output><section>${"<i></i>".repeat(100)}</section></footer>
			<svg id="pointer" viewBox="0 0 20 26"><path d="M1 1L18 15H11L15 23L11 25L7 16L1 21Z"
				fill="white" stroke="#131a26" stroke-width="1.5" stroke-linejoin="round"/></svg>`,
		);
	});

	const originalIds = snapshot(0).flatMap((p) => p.sessions.map((s) => s.id));
	const superIds = plan.map((_, i) => `super-${501 + i}`);
	const auth = page.locator('[data-session-row][data-session-id="super-501"]');
	const notifications = page.locator('[data-session-row][data-session-id="super-508"]');
	const loginButton = page.getByRole("button", { name: "Email link", exact: true });
	const answer = page.getByRole("textbox", { name: "Reply to Notifications" });
	const send = page.getByRole("button", { name: "Send", exact: true });
	const review = page.locator(".review-panel");
	const finishOrder: string[] = [];
	async function update(time: number) {
		const answers = await page.evaluate(() => window.demoAnswers);
		const projects = snapshot(time, answers);
		const sessions = projects.flatMap((p) => p.sessions);
		const visible = sessions.filter((s) => !s.isTerminated);
		const added = sessions.filter((s) => s.workspaceId === "super-app");
		const archived = sessions.filter((s) => s.isTerminated);
		const states = visible.map((w) => w.activity!.state);
		const counts = ["active", "waiting", "idle", "unknown", "exited"].map(
			(key) =>
				states.filter((state) => (key === "waiting" ? state === "waiting_input" || state === "blocked" : state === key))
					.length,
		);
		expect(visible.filter((s) => s.workspaceId !== "super-app").map((s) => s.id)).toEqual(originalIds);
		expect(added.map((s) => s.id)).toEqual(superIds.slice(0, added.length));
		expect(counts.every((n) => n > 0)).toBe(true);
		for (const worker of archived) {
			expect(worker.prs[0]).toMatchObject({ state: "merged", ci: "passing", review: "approved" });
			if (!finishOrder.includes(worker.id)) finishOrder.push(worker.id);
		}
		expect(archived).toHaveLength(finishOrder.length);
		await page.evaluate(async (data) => {
			window.__aoFakeAgent!.snapshot = () => data;
			await window.__qc!.invalidateQueries({ queryKey: ["workspaces"] });
			const workers = data.flatMap((p) => p.sessions);
			document.querySelector("#demo output span")!.textContent = String(workers.filter((w) => !w.isTerminated).length);
			const ordered = [
				...workers.filter((s) => s.workspaceId !== "super-app"),
				...workers.filter((s) => s.workspaceId === "super-app"),
			];
			const colors = {
				active: "#5aaaff",
				waiting_input: "#ff9a54",
				blocked: "#ff9a54",
				idle: "#7e8ba0",
				unknown: "#d3b3ff",
				exited: "#ea767b",
			};
			document.querySelectorAll<HTMLElement>("#demo i").forEach((el, i) => {
				const w = ordered[i];
				el.style.background = !w ? "#293242" : w.isTerminated ? "#61dfa9" : colors[w.activity!.state];
			});
		}, projects);
		await expect(rows).toHaveCount(visible.length);
		expect(await rows.evaluateAll((els) => els.map((el) => el.getAttribute("data-session-id")))).toEqual(
			visible.map((s) => s.id),
		);
		await expect(controls.locator("span")).toHaveText(counts.map(String));
		await expect(list.locator('[data-session-marker="running"]')).toHaveCount(counts[0]);
		if (time < at.plan) return;
		await expect(list.locator('section[data-project-id="super-app"]')).toBeVisible();
		await page.evaluate(({ time, added }) => window.showRun(time, added), { time, added });
		const pending = plan.slice(added.length, plannedCount(time));
		await expect(page.locator(".planned")).toHaveCount(pending.length);
		if (pending.length) await expect(page.locator(".planned")).toHaveText(pending.map((title) => title + "Planned"));
		if (time === 22) {
			expect(visible).toHaveLength(100);
			await expect(auth).toContainText("Input Needed");
			await expect(loginButton).toBeVisible();
		}
		if (time === 26) await expect(auth).toContainText("Working");
		if (time >= at.notifications && time < 62) await expect(notifications).toContainText("Input Needed");
		if (time === 62) await expect(notifications).toContainText("Working");
		if (time >= 28 && time < 56) {
			await expect(payment.getByRole("link")).toHaveAttribute("href", "https://example.invalid/super-app/pull/503");
			const icon = [
				[at.failed, "clock-3"],
				[at.recheck, "circle-x"],
				[at.review, "clock-3"],
				[at.changes, "eye"],
				[at.secondReview, "pencil-line"],
				[at.approved, "eye"],
				[at.github, "clock-3"],
				[at.merged, "circle-check"],
			] as const;
			const expectedIcon = icon.find(([until]) => time < until)?.[1] ?? "git-merge";
			await expect(payment.locator(".lucide-" + expectedIcon)).toBeVisible();
		}
		if (time >= at.review && time < at.merged) {
			await expect(review).toBeInViewport({ ratio: 1 });
			const verdict =
				time < at.changes
					? "In review"
					: time < at.revision
						? "Changes requested"
						: time < at.secondReview
							? "Fix in progress"
							: time < at.approved
								? "Reviewing revision"
								: "AO approved";
			await expect(review).toHaveAttribute("data-verdict", verdict);
			await expect(review.locator("pre,code")).toHaveCount(0);
			if (time === at.approved) await expect(review).toContainText("GitHub approval pending");
			if (time === at.github) await expect(review).toContainText("GitHub approval received");
		}
		if (archived.length)
			await expect(page.getByTestId("overview-archived-count")).toHaveText(`Archived (${archived.length})`);
		if (time === 41) await expect(review).toContainText("block each other");
		if (time === 48) await expect(review).toContainText("All 25 tests passed");
		if (time === 70) await expect(page.locator(".run-card")).toContainText("checkout");
		if (time === at.complete) {
			expect(finishOrder).toEqual([
				"super-502",
				"super-505",
				"super-504",
				"super-509",
				"super-506",
				"super-501",
				"super-503",
				"super-507",
				"super-508",
				"super-510",
			]);
			expect(visible.map((s) => s.id)).toEqual(originalIds);
			await expect(page.getByText("Super App · 10 tasks complete", { exact: true })).toBeVisible();
			await expect(page.getByText("10 PRs merged", { exact: true })).toBeVisible();
			await expect(page.getByText("10 workers archived", { exact: true })).toBeVisible();
		}
	}
	await update(0);
	await expect(page.locator("[data-project-row]")).toHaveCount(9);
	await page.evaluate(() => document.fonts.ready);
	await page.waitForTimeout(600);

	// Vary the pauses without introducing randomness into a replay.
	const keys = new Map<number, [Locator, string]>();
	function typeAt(startTime: number, field: Locator, text: string) {
		let frame = Math.round(startTime * fps);
		const delays = [3, 5, 2, 4, 3, 2, 5];
		for (const [i, letter] of Array.from(text).entries()) {
			keys.set(frame, [field, letter]);
			frame += letter === " " ? 7 : delays[i % delays.length];
		}
	}
	typeAt(7, input, prompt);
	typeAt(58.2, answer, reply);

	let x = 840,
		y = 380;
	let from = { x, y };
	async function moveTo(target: Locator, progress: number) {
		if (progress === 0) from = { x, y };
		const box = (await target.boundingBox())!;
		const t = progress * progress * (3 - 2 * progress);
		x = from.x + (box.x + box.width / 2 - from.x) * t;
		y = from.y + (box.y + box.height / 2 - from.y) * t + 14 * Math.sin(Math.PI * progress);
		await page.mouse.move(x, y);
	}
	const frames = await mkdtemp(join(tmpdir(), "ao-overview-"));
	try {
		for (let frame = 0; frame < fps * seconds; frame++) {
			const time = frame / fps;
			const chapter = chapters.find(([start]) => time === start);
			if (chapter) {
				const [, kind, issue, title, subtitle] = chapter;
				const label = [labels[kind], issue].filter(Boolean).join(" · ");
				console.log(label, title);
				await page.evaluate(
					({ kind, label, title, subtitle }) => {
						const badge = document.querySelector<HTMLElement>("#demo em")!;
						badge.textContent = label;
						badge.dataset.kind = kind;
						document.querySelector("#demo b span")!.textContent = title;
						document.querySelector("#demo small")!.textContent = subtitle;
					},
					{ kind, label, title, subtitle },
				);
				await expect(page.locator("#demo em")).toHaveText(label);
			}
			if (time >= 0.5 && time <= 4.5) {
				const scroll = 370 * Math.sin((Math.PI * (time - 0.5)) / 4) ** 2;
				await list.evaluate((el, top) => {
					el.scrollTop = top;
				}, scroll);
			}
			if (time >= 4.5 && time < 6) await moveTo(newTask, (time - 4.5) / 1.5);
			if (time === 6) {
				await newTask.click();
				await expect(input).toBeFocused();
			}
			const key = keys.get(frame);
			if (key) await key[0].pressSequentially(key[1]);
			if (time >= 10 && time < 12) await moveTo(start, (time - 10) / 2);
			if (time === at.plan) {
				await expect(input).toHaveValue(prompt);
				await start.click();
				await expect(input).toBeHidden();
				expect(await page.evaluate(() => window.demoPrompt)).toBe(prompt);
				await page.mouse.move(0, 0);
			}
			if (time >= 24.5 && time < 26) await moveTo(loginButton, (time - 24.5) / 1.5);
			if (time === 26) {
				await loginButton.click();
				expect(await page.evaluate(() => window.demoAnswers.login)).toEqual("Email link");
			}
			if (time >= 57 && time < 58) await moveTo(answer, time - 57);
			if (time === 58) await answer.click();
			if (time >= 61 && time < 62) await moveTo(send, time - 61);
			if (time === 62) {
				await expect(answer).toHaveValue(reply);
				await send.click();
				expect(await page.evaluate(() => window.demoAnswers.notifications)).toBe(reply);
			}
			if ((time >= 12 && time <= 16 && (frame - 12 * fps) % 12 === 0) || frame % 15 === 0) await update(time);
			if (chapter) await expect(page.locator("body")).not.toContainText(/\p{Script=Cyrillic}/u);
			// Seek the spinners per frame so recording speed doesn't change playback.
			await page.evaluate(
				({ x, y, time }) => {
					const badge = document.querySelector<HTMLElement>("#demo em")!;
					if (
						!badge.innerText ||
						badge.parentElement!.scrollWidth > badge.parentElement!.clientWidth ||
						badge.parentElement!.parentElement!.offsetHeight > 90
					)
						throw new Error("Missing or clipped feature label");
					if (!document.querySelector("main.sidebar-hidden")) throw new Error("Sidebar reopened");
					for (const animation of document.getAnimations()) {
						if (animation instanceof CSSAnimation && animation.animationName === "spin") {
							animation.pause();
							animation.currentTime = time * 1000;
						}
					}
					const pointer = document.getElementById("pointer")!;
					pointer.style.display =
						(time >= 4.5 && time < 12) || (time >= 24.5 && time < 26) || (time >= 57 && time < 62) ? "block" : "none";
					pointer.style.transform = `translate(${x}px,${y}px)`;
				},
				{ x, y, time },
			);
			await page.screenshot({ path: join(frames, `${frame}.jpg`), quality: 96, type: "jpeg" });
		}
		expect(errors).toEqual([]);
		const output = resolve("test-results/overview-availability.mp4");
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
			"-threads",
			"4",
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
