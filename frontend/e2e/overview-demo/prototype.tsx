// Loaded by the recorder only. There is deliberately no daemon task submission.
import { useState } from "react";
import { createRoot } from "react-dom/client";
import { createPortal } from "react-dom";
import {
	ArrowUp,
	Check,
	CircleCheck,
	CircleX,
	Eye,
	GitMerge,
	ListTree,
	Plus,
	Wrench,
	MessageCircleQuestion,
	GitPullRequest,
	Send,
	PencilLine,
} from "lucide-react";
import { Button } from "../../src/renderer/components/ui/button";
import { Dialog, DialogContent, DialogTitle, DialogDescription } from "../../src/renderer/components/ui/dialog";
import { type Answers, plan, plannedCount, prompt, timings as at } from "./scene";
import type { WorkspaceSession } from "../../src/renderer/types/workspace";
import "./prototype.css";

function NewTask() {
	const [open, setOpen] = useState(false);
	const [value, setValue] = useState("");
	return (
		<>
			<Button size="sm" onClick={() => setOpen(true)} disabled={!!window.demoPrompt}>
				<Plus /> New task
			</Button>
			<Dialog open={open} onOpenChange={setOpen}>
				<DialogContent className="story-dialog">
					<DialogTitle>New task</DialogTitle>
					<DialogDescription>What would you like to build?</DialogDescription>
					<form
						onSubmit={(event) => {
							event.preventDefault();
							if (value !== prompt) return;
							window.demoPrompt = value;
							setOpen(false);
						}}
					>
						<textarea
							autoFocus
							aria-label="Task"
							placeholder="Describe your idea…"
							value={value}
							onChange={(event) => setValue(event.target.value)}
						/>
						<div>
							<span>
								<ListTree size={17} /> Automatic planning
							</span>
							<Button type="submit" disabled={!value.trim()}>
								Start task <ArrowUp />
							</Button>
						</div>
					</form>
				</DialogContent>
			</Dialog>
		</>
	);
}

function Question({ login }: { login: boolean }) {
	const [text, setText] = useState("");
	return (
		<div className="question">
			<div className="speaker">
				<MessageCircleQuestion size={20} />
				{login ? "Authentication" : "Notifications"} <span>Waiting for your input</span>
			</div>
			<b>{login ? "How should people sign in?" : "Which alerts should be on by default?"}</b>
			{login ? (
				<div className="choices">
					{["Email link", "Email and password", "Google only"].map((choice) => (
						<Button
							key={choice}
							variant="outline"
							onClick={() => {
								window.demoAnswers.login = choice;
							}}
						>
							{choice}
						</Button>
					))}
				</div>
			) : (
				<form
					onSubmit={(event) => {
						event.preventDefault();
						if (text.trim()) window.demoAnswers.notifications = text.trim();
					}}
				>
					<input
						aria-label="Reply to Notifications"
						placeholder="Reply to Notifications…"
						value={text}
						onChange={(event) => setText(event.target.value)}
					/>
					<Button type="submit" disabled={!text.trim()}>
						Send <Send />
					</Button>
				</form>
			)}
		</div>
	);
}

function ReviewSummary({ time }: { time: number }) {
	const [verdict, risk, owner, Icon] =
		time < at.changes
			? ["In review", "Checking whether retries can affect other stores.", "AO reviewer", Eye]
			: time < at.revision
				? [
						"Changes requested",
						"Two stores with the same order number could block each other’s payments.",
						"Payments worker",
						PencilLine,
					]
				: time < at.secondReview
					? [
							"Fix in progress",
							"The worker is separating payments by store and adding a regression test.",
							"Payments worker",
							Wrench,
						]
					: time < at.approved
						? [
								"Reviewing revision",
								"All 25 tests passed. The reviewer is checking the new version.",
								"AO reviewer",
								Eye,
							]
						: [
								"AO approved",
								"Both stores can now accept payment for the same order number.",
								"Check merge permissions",
								CircleCheck,
							];
	return (
		<div className="review-panel" data-verdict={verdict}>
			<div className="review-head">
				<GitPullRequest size={20} /> Payments <em>PR #503</em>
				<span className={time >= at.approved ? "ok" : time >= at.changes && time < at.secondReview ? "warn" : ""}>
					<Icon size={16} /> {verdict}
				</span>
			</div>
			<p>{risk}</p>
			<div className="review-meta">
				<span>
					Next step <b>{owner}</b>
				</span>
				<span>
					{time < at.approved
						? "No action needed from you"
						: time < at.github
							? "GitHub approval pending"
							: "GitHub approval received"}
				</span>
			</div>
		</div>
	);
}

function Run({ time, workers }: { time: number; workers: WorkspaceSession[] }) {
	const archived = workers.filter((w) => w.isTerminated).length;
	const merged = workers.filter((w) => w.prs[0]?.state === "merged").length;
	if (archived === plan.length)
		return (
			<div className="run-card complete">
				<CircleCheck size={32} />
				<div>
					<b>Super App · 10 tasks complete</b>
					<small>All ten tasks met their demo acceptance criteria.</small>
				</div>
				<strong>{merged} PRs merged</strong>
				<strong>{archived} workers archived</strong>
			</div>
		);
	if (time < at.start)
		return (
			<div className="run-card">
				<ListTree />
				<div>
					<b>Planning Super App</b>
					<small>“{window.demoPrompt}”</small>
				</div>
				<strong>{plannedCount(time)} / 10 planned</strong>
			</div>
		);
	if (time < 22)
		return (
			<div className="run-card">
				<ListTree />
				<div>
					<b>Starting workers</b>
					<small>“{window.demoPrompt}”</small>
				</div>
				<strong>{workers.length} / 10 started</strong>
			</div>
		);
	if (!window.demoAnswers.login) return <Question login />;
	if (time < 28)
		return (
			<div className="run-card complete">
				<Check />
				<div>
					<b>Authentication resumed</b>
					<small>You chose “{window.demoAnswers.login}”. The worker is adding passwordless sign-in.</small>
				</div>
			</div>
		);
	if (time < at.review) {
		const [Icon, label, detail, tone] =
			time < at.failed
				? [ListTree, "Checks running", "Testing retries after a payment timeout.", ""]
				: time < at.fixing
					? [CircleX, "CI failed", "Retry test failed. One order produced two charges.", "failure"]
					: time < at.recheck
						? [Wrench, "Fixing duplicate charges", "The worker is preventing duplicate charges on retries.", ""]
						: time < at.passed
							? [ListTree, "Running tests again", "Replaying the same payment request twice.", ""]
							: [CircleCheck, "Checks passed", "Two requests, one charge. All 24 tests passed.", "complete"];
		return (
			<div className={`run-card ${tone}`}>
				<Icon />
				<div>
					<b>
						Payments <em>#503</em> · {label}
					</b>
					<small>{detail}</small>
				</div>
				<strong>Progress card · Prototype</strong>
			</div>
		);
	}
	if (time < at.merged) return <ReviewSummary time={time} />;
	if (time < at.showQuestion)
		return (
			<div className="run-card merged">
				<GitMerge />
				<div>
					<b>Payments #503 merged</b>
					<small>GitHub approval and merge permission are simulated.</small>
				</div>
				<strong>{merged} PRs merged</strong>
			</div>
		);
	if (!window.demoAnswers.notifications) return <Question login={false} />;
	if (time < 65)
		return (
			<div className="run-card complete">
				<Check />
				<div>
					<b>Notifications resumed</b>
					<small>You replied “{window.demoAnswers.notifications}”</small>
				</div>
			</div>
		);
	const remaining = workers.filter((w) => !w.isTerminated);
	const details =
		time < 70
			? "Notifications and Integration tests are running their final checks."
			: time < 72
				? "Sign-in, checkout and receipt delivery passed. Reviewing PR #510."
				: time < 73
					? "Integration tests approved. Waiting for merge."
					: "PR #510 merged. Archiving the last worker.";
	return (
		<div className="run-card complete">
			<GitMerge />
			<div>
				<b>{remaining.length === 1 ? "Integration tests · PR #510" : "Finishing Super App"}</b>
				<small>{details}</small>
			</div>
			<strong>{merged} PRs merged</strong>
			<strong>{archived} / 10 archived</strong>
		</div>
	);
}

declare global {
	interface Window {
		demoPrompt?: string;
		demoAnswers: Answers;
		showRun: (time: number, workers: WorkspaceSession[]) => void;
	}
}

window.demoAnswers = {};
const trigger = document.createElement("div");
document.querySelector(".overview-sticky-titlebar h1")!.after(trigger);
createRoot(trigger).render(<NewTask />);

window.showRun = (time, workers) => {
	const project = document.querySelector('section[data-project-id="super-app"]')!;
	const info = document.createElement("div");
	const queue = document.createElement("div");
	project.querySelector("[data-project-row]")!.after(info);
	project.append(queue);
	const root = createRoot(info);
	window.showRun = (now, sessions) => {
		const planned = plannedCount(now);
		root.render(
			<>
				<Run time={now} workers={sessions} />
				{createPortal(
					plan.slice(sessions.length, planned).map((task) => (
						<div className="planned" key={task}>
							<span />
							{task}
							<small>Planned</small>
						</div>
					)),
					queue,
				)}
			</>,
		);
	};
	window.showRun(time, workers);
};
