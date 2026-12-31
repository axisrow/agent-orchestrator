import {
	boardKanbanColumnOrder,
	getKanbanColumnView,
	getSessionStatusView,
	SessionCardView,
	SessionsBoardGridView,
} from "@aoagents/product-ui";
import { useEffect, useState } from "react";
import { fleetAt, hosts, projects } from "./fleet";

const columns = boardKanbanColumnOrder.map((column) => getKanbanColumnView(column));
const control = "rounded-md border border-border-strong bg-surface px-3 py-1.5 hover:bg-interactive-hover";
const cardLabels = {
	formatTime: (timestamp: string) => timestamp.slice(11, 19),
	updatedAt: (timestamp: string) => `Simulation clock · ${timestamp.slice(11, 19)}`,
	intakeIssue: (id: string) => id,
	pr: {
		short: "PR",
		states: { open: "Open", draft: "Draft", closed: "Closed", merged: "Merged" },
	},
};

export function FleetDemo() {
	const [replay, setReplay] = useState(0);
	const [tick, setTick] = useState(0);
	const [paused, setPaused] = useState(false);
	const [seconds, setSeconds] = useState(2);
	const [seed, setSeed] = useState(1);
	const [project, setProject] = useState("");
	const [host, setHost] = useState("");
	const [selected, setSelected] = useState("");

	useEffect(() => {
		if (paused) return;
		const timer = setInterval(() => setTick((t) => t + 1), seconds * 1000);
		return () => clearInterval(timer);
	}, [paused, seconds]);

	function reset() {
		setReplay((n) => n + 1);
		setPaused(true);
		setTick(0);
		setSelected("");
		setProject("");
		setHost("");
	}

	const fleet = fleetAt(tick, seed);
	const visible = fleet.filter(
		(row) => (!project || project === row.project) && (!host || host === row.host),
	);
	const worker = visible.find((row) => row.id === selected);

	return (
		<main className="flex h-screen flex-col bg-background text-xs text-foreground">
			<header className="flex shrink-0 flex-wrap items-center justify-between gap-2 bg-amber-300 px-5 py-2 text-sm text-black">
				<strong>SuperAO DEMO · Simulated data only</strong>
				<span>No tasks sent · No live agents, CI or verification</span>
			</header>
			<div className="flex flex-wrap items-center gap-2 border-b border-border-strong px-4 py-3">
				<strong className="mr-2 text-sm">
					{visible.length} / {fleet.length} workers
				</strong>
				<select
					className={control}
					aria-label="Project"
					value={project}
					onChange={(e) => setProject(e.target.value)}
				>
					<option value="">All projects</option>
					{projects.map((name) => (
						<option key={name}>{name}</option>
					))}
				</select>
				<select className={control} aria-label="Host" value={host} onChange={(e) => setHost(e.target.value)}>
					<option value="">All hosts</option>
					{hosts.map((name) => (
						<option key={name}>{name}</option>
					))}
				</select>
				<span className="ml-auto mr-2 tabular-nums">Step {tick}</span>
				<select
					className={control}
					aria-label="Seed"
					value={seed}
					onChange={(e) => {
						setSeed(Number(e.target.value));
						reset();
					}}
				>
					{[1, 2, 3].map((n) => (
						<option key={n} value={n}>
							Seed {n}
						</option>
					))}
				</select>
				<select
					className={control}
					aria-label="Step duration"
					value={seconds}
					onChange={(e) => setSeconds(Number(e.target.value))}
				>
					{[1, 2, 5].map((n) => (
						<option key={n} value={n}>
							{n}s / step
						</option>
					))}
				</select>
				<button className={control} onClick={() => setPaused(!paused)}>
					{paused ? "Resume" : "Pause"}
				</button>
				<button className={control} onClick={reset}>
					Reset
				</button>
			</div>
			<div className={paused ? "min-h-0 flex-1 [&_*]:[animation-play-state:paused]" : "min-h-0 flex-1"}>
				<SessionsBoardGridView
					key={replay}
					columns={columns}
					labels={{ columnAria: (label) => label }}
					sessions={visible}
					renderSessionCard={(session) => (
						<div className={selected === session.id ? "rounded-lg ring-2 ring-amber-300" : undefined}>
							<SessionCardView
								externalLink={() => null}
								labels={cardLabels}
								onOpen={() => setSelected(session.id)}
								renderAvatar={() => (
									<span
										className={`size-2 shrink-0 rounded-full ${getSessionStatusView(session.status).dotClassName}`}
									/>
								)}
								session={session}
							/>
						</div>
					)}
				/>
			</div>
			<footer className="flex shrink-0 flex-wrap items-center gap-3 border-t border-border-strong bg-surface px-5 py-4">
				<strong>Simulated events</strong>
				{worker ? (
					<>
						<span className="font-mono">
							{worker.id} · {worker.project} · {worker.host}
						</span>
						<span>{worker.events.join(" → ")}</span>
					</>
				) : (
					"Select a worker to inspect its current cycle."
				)}
			</footer>
		</main>
	);
}
