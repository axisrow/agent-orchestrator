import { execFileSync } from "node:child_process";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { expect, test, type Locator } from "@playwright/test";
import { installFakeAgent } from "../support/fake-bridge";
import { snapshot } from "./scene";

const fps = 30;
const seconds = 25;
const chapters = [
	[0, "100 агентов работают одновременно", "Симуляция в 10 проектах. Каждая точка справа — один агент."],
	[3, "У каждого PR свой статус", "Часы — нужно ревью. Глаз — идёт проверка. Карандаш — нужны правки."],
	[9, "Как меняется загрузка команды", "Одни агенты заканчивают работу, другие ждут вашего ответа."],
	[15, "12 агентов ждут ответа", "Фильтр оставляет только тех, кто ждёт решения или ввода."],
	[18, "Ревью пройдено, но агент ждёт решения", "Галочка — одобрение PR. Щит — запрос разрешения."],
	[21, "100 агентов в одном обзоре", "62 работают, 12 ждут ответа, 18 простаивают, 8 завершили работу."],
] as const;

test("Обзор · 100 агентов", async ({ page, baseURL }) => {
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
	await page.addInitScript(() => localStorage.setItem("ao.theme", "dark"));
	await page.goto("/#/overview");
	await page.getByRole("heading", { name: "Overview" }).waitFor();
	await page.evaluate(async () => {
		const { appI18n } = await import("/src/renderer/i18n/instance.ts" as string);
		await appI18n.changeLanguage("ru");
		await document.fonts.ready;
	});
	const rows = page.locator("[data-session-row]");
	const controls = page.getByRole("group", { name: "Воркеры" }).getByRole("button");
	const waitButton = controls.filter({ hasText: "Ждут ответа" });
	const reviewLink = page.locator('[data-session-row][data-session-id="worker-2"]').getByRole("link");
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
			<footer id="demo"><strong>ДЕМО</strong><div><b></b><small></small></div>
				<section>${"<i></i>".repeat(100)}</section></footer>
			<svg id="pointer" viewBox="0 0 20 26"><path d="M1 1L18 15H11L15 23L11 25L7 16L1 21Z"
				fill="white" stroke="#131a26" stroke-width="1.5" stroke-linejoin="round"/></svg>`,
		);
	});

	async function update(step: number) {
		const projects = snapshot(step);
		const sessions = projects.flatMap((p) => p.sessions);
		expect(new Set(sessions.map((s) => s.id)).size).toBe(100);
		const states = sessions.map((s) => s.activity!.state);
		const counts = ["active", "waiting", "idle", "unknown", "exited"].map(
			(key) => states.filter((s) => (key === "waiting" ? s === "waiting_input" || s === "blocked" : s === key)).length,
		);
		await page.evaluate(async (data) => {
			window.__aoFakeAgent!.snapshot = () => data;
			await window.__qc!.invalidateQueries({ queryKey: ["workspaces"] });
			const colors = {
				active: "#5aaaff",
				blocked: "#ff914c",
				waiting_input: "#ff914c",
				idle: "#8995a8",
				exited: "#ff6778",
				unknown: "#454e60",
			};
			const all = data.flatMap((p) => p.sessions);
			document.querySelectorAll<HTMLElement>("#demo i").forEach((el, i) => {
				el.style.background = colors[all[i].activity!.state];
			});
		}, projects);
		await expect(rows).toHaveCount(100);
		expect(await rows.evaluateAll((els) => els.map((el) => el.getAttribute("data-session-id")))).toEqual(
			sessions.map((s) => s.id),
		);
		await expect(controls.locator("span")).toHaveText(counts.map(String));
		await expect(list.locator('[data-session-marker="running"]')).toHaveCount(counts[0]);
		if (step === -1) expect(counts).toEqual([100, 0, 0, 0, 0]);
		if (step === 10) expect(counts).toEqual([62, 12, 18, 0, 8]);
	}
	await update(-1);
	await expect(page.locator("[data-project-row]")).toHaveCount(10);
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
			if (time === 3) {
				await update(0);
				await expect(reviewLink.locator(".lucide-eye")).toBeVisible();
				await expect(list.locator(".lucide-clock-3").first()).toBeVisible();
				await expect(list.locator(".lucide-pencil-line").first()).toBeVisible();
			}
			if (time >= 4 && time <= 9) {
				const scroll = 720 * Math.sin((Math.PI * (time - 4)) / 5) ** 2;
				await list.evaluate((el, top) => {
					el.scrollTop = top;
				}, scroll);
			}
			if (time >= 9 && time < 15 && frame % 18 === 0) await update(1 + (frame - 9 * fps) / 18);
			if (time >= 15 && time < 16) await moveTo(waitButton, 1 / (16 * fps - frame));
			if (time === 16) {
				await waitButton.click();
				const waiting = snapshot(10)
					.flatMap((p) => p.sessions)
					.filter((s) => s.status === "needs_input")
					.map((s) => s.id);
				await expect(rows).toHaveCount(12);
				expect(await rows.evaluateAll((els) => els.map((el) => el.getAttribute("data-session-id")))).toEqual(waiting);
			}
			if (time >= 17 && time < 18) await moveTo(reviewLink, 1 / (18 * fps - frame));
			if (time === 18) {
				await expect(reviewLink.locator(".lucide-circle-check")).toBeVisible();
				await expect(page.getByRole("tooltip")).toContainText("Одобрено");
			}
			if (time >= 20 && time < 21) await moveTo(waitButton, 1 / (21 * fps - frame));
			if (time === 21) {
				await waitButton.click();
				await expect(rows).toHaveCount(100);
			}
			// Seek the spinners per frame so recording speed doesn't change playback.
			await page.evaluate(
				({ x, y, time }) => {
					for (const animation of document.getAnimations()) {
						if (animation instanceof CSSAnimation && animation.animationName === "spin") {
							animation.pause();
							animation.currentTime = time * 1000;
						}
					}
					const pointer = document.getElementById("pointer")!;
					pointer.style.display = time >= 15 && time < 21.3 ? "block" : "none";
					pointer.style.transform = `translate(${x}px,${y}px)`;
				},
				{ x, y, time },
			);
			await page.screenshot({ path: join(frames, `${frame}.jpg`), quality: 96, type: "jpeg" });
		}
		expect(errors).toEqual([]);
		const output = resolve("test-results/overview-100.mp4");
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
		const badge = execFileSync("ffmpeg", [
			"-v", "error", "-i", output, "-vf",
			"crop=138:72:38:970,signalstats,metadata=print:key=lavfi.signalstats.YMAX:file=-",
			"-f", "null", "-",
		], { encoding: "utf8" });
		const peaks = Array.from(badge.matchAll(/YMAX=(\d+)/g), (match) => Number(match[1]));
		expect(peaks).toHaveLength(fps * seconds);
		expect(Math.min(...peaks), "Missing ДЕМО badge in the encoded video").toBeGreaterThan(90);
		console.log(output);
	} finally {
		await rm(frames, { recursive: true, force: true });
	}
});
