// Loaded by the recorder only. There is deliberately no daemon task submission.
import { useState } from "react";
import { createRoot } from "react-dom/client";
import { createPortal } from "react-dom";
import { ArrowUp, Check, CircleCheck, CircleX, Eye, GitMerge, ListTree, Plus, Wrench } from "lucide-react";
import { Button } from "../../src/renderer/components/ui/button";
import { Dialog, DialogContent, DialogTitle, DialogDescription } from "../../src/renderer/components/ui/dialog";
import { milestones, plan, plannedCount, prompt } from "./scene";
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

function Run({ time, workers }: { time: number; workers: WorkspaceSession[] }) {
	const archived = workers.filter((w) => w.isTerminated).length;
	const merged = workers.filter((w) => w.prs[0]?.state === "merged").length;
	const planned = plannedCount(time);
	if (archived === 10)
		return (
			<div className="run-card complete">
				<CircleCheck size={32} />
				<div>
					<b>Super App complete</b>
					<small>All 10 tasks passed their checks and reviews.</small>
				</div>
				<strong>{merged} PRs merged</strong>
				<strong>{archived} workers archived</strong>
			</div>
		);
	if (time >= 49)
		return (
			<div className="run-card complete">
				<GitMerge />
				<div>
					<b>Archiving completed work</b>
					<small>Each worker closes after its pull request merges.</small>
				</div>
				<strong>{merged} PRs merged</strong>
				<strong>{archived} / 10 archived</strong>
			</div>
		);
	if (time < 25)
		return (
			<div className="run-card">
				<ListTree />
				<div>
					<b>
						{time < 20
							? "Planning Super App"
							: workers.length === 10
								? "All ten workers are running"
								: "Starting workers"}
					</b>
					<small>“{window.demoPrompt}”</small>
				</div>
				<strong>{time < 20 ? `${planned} / 10 planned` : `${workers.length} / 10 running`}</strong>
			</div>
		);
	const step = milestones.filter(([at]) => time >= at).length - 1;
	const [, label, description] = milestones[step];
	const Icon = [ListTree, CircleX, Wrench, ListTree, CircleCheck, Eye, CircleCheck, GitMerge][step];
	const color = step === 1 ? "failure" : step === 7 ? "merged" : step === 4 || step === 6 ? "complete" : "";
	return (
		<div className={`run-card ${color}`}>
			<Icon />
			<div>
				<b>
					Payments <em>#{workers[2].prs[0].number}</em> · {label}
				</b>
				<small>{description}</small>
			</div>
			<div className="pipeline">
				{["CI", "Fix", "Retest", "Review", "Merge"].map((stage, i) => {
					if (i === 0 && step >= 1 && step < 4) {
						return (
							<span key={stage} className="failed">
								<CircleX size={14} />
								{stage}
							</span>
						);
					}
					const current = [0, 0, 1, 2, 2, 3, 3, 4][step];
					const done = i < current || (i === current && [4, 6, 7].includes(step));
					return (
						<span key={stage} className={done ? "done" : i === current ? "current" : ""}>
							{done ? <Check size={14} /> : null}
							{stage}
						</span>
					);
				})}
			</div>
		</div>
	);
}

declare global {
	interface Window {
		demoPrompt?: string;
		showRun: (time: number, workers: WorkspaceSession[]) => void;
	}
}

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
