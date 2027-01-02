import {
	boardKanbanColumnOrder,
	getKanbanColumnView,
	getSessionStatusView,
	SessionCardView,
	SessionsBoardGridView,
} from "@aoagents/product-ui";
import { useEffect, useState } from "react";
import { fleetAt, hosts, hostsAt, hostStates, projects } from "./fleet";
import { demoFormat, demoLocale, demoMessages } from "./messages";

const lights = { Active: "bg-success", Idle: "bg-amber-400", Offline: "bg-red-400" };
const columns = boardKanbanColumnOrder.map((column) => getKanbanColumnView(column));
const control = "rounded-md border border-border-strong bg-surface px-3 py-1.5 hover:bg-interactive-hover";
export function FleetDemo({ language = navigator.language }: { language?: string }) {
	const locale = demoLocale(language);
	const labels = demoMessages(locale);
	const stateLabel = { Active: labels.active, Idle: labels.idle, Offline: labels.offline };
	const cardLabels = {
		formatTime: (timestamp: string) => timestamp.slice(11, 19),
		updatedAt: (timestamp: string) => demoFormat(labels.clock, { time: timestamp.slice(11, 19) }),
		intakeIssue: (id: string) => id,
		pr: {
			short: "PR",
			states: { open: labels.open, draft: labels.draft, closed: labels.closed, merged: labels.merged },
		},
	};
	const [replay, setReplay] = useState(0);
	const [tick, setTick] = useState(0);
	const [paused, setPaused] = useState(false);
	const [seconds, setSeconds] = useState(2);
	const [seed, setSeed] = useState(1);
	const [project, setProject] = useState("");
	const [host, setHost] = useState("");
	const [group, setGroup] = useState<"status" | "host" | "project">("status");
	const [state, setState] = useState("");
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
		setState("");
		setGroup("status");
	}

	const fleet = fleetAt(tick, seed);
	const visible = fleet.filter(
		(row) =>
			(!project || project === row.project) &&
			(!host || host === row.host) &&
			(!state || state === row.hostState),
	);
	const worker = visible.find((row) => row.id === selected);

	function renderCard(session: (typeof fleet)[number]) {
		return (
			<div
				key={session.id}
				className={selected === session.id ? "rounded-lg ring-2 ring-amber-300" : undefined}
			>
				<SessionCardView
					branchLabel={
						group === "status" ? undefined : (
							<span className="truncate text-muted-foreground">
								{session.id} · {group === "project" ? session.host : session.project}
							</span>
						)
					}
					externalLink={() => null}
					labels={cardLabels}
					onOpen={() => setSelected(session.id)}
					renderAvatar={() => (
						<span
							className={`size-2 shrink-0 rounded-full ${session.hostState === "Active" ? getSessionStatusView(session.status).dotClassName : lights[session.hostState]}`}
						/>
					)}
					session={session}
				/>
			</div>
		);
	}

	return (
		<main lang={locale} className="flex h-screen flex-col bg-background text-xs text-foreground">
			<header className="flex shrink-0 flex-wrap items-center justify-between gap-2 bg-amber-300 px-5 py-2 text-sm text-black">
				<strong>{labels.banner}</strong>
				<span>{labels.disclaimer}</span>
			</header>
			<div className="flex flex-wrap items-center gap-3 border-b border-border-strong px-4 py-2">
				<strong>{labels.simHosts}</strong>
				{hostsAt(tick, seed).map(({ name, state }) => (
					<button
						key={name}
						aria-label={`${name} ${stateLabel[state]}`}
						aria-pressed={host === name}
						className={`${control} flex items-center gap-2 aria-pressed:ring-2 aria-pressed:ring-amber-300`}
						onClick={() => setHost(host === name ? "" : name)}
					>
						<span className={`size-2 rounded-full ${lights[state]}`} />
						{name}
						<span className="text-muted-foreground">{stateLabel[state]}</span>
					</button>
				))}
				<select
					className={control + " ml-auto"}
					aria-label={labels.hostStatus}
					value={state}
					onChange={(e) => setState(e.target.value)}
				>
					<option value="">{labels.allHostStates}</option>
					{hostStates.map((name) => (
						<option key={name} value={name}>{stateLabel[name]}</option>
					))}
				</select>
			</div>
			<div className="flex flex-wrap items-center gap-2 border-b border-border-strong px-4 py-3">
				<strong className="mr-2 text-sm">
					{demoFormat(labels.workers, { visible: visible.length, total: fleet.length })}
				</strong>
				<select
					className={control}
					aria-label={labels.groupBy}
					value={group}
					onChange={(e) => setGroup(e.target.value as typeof group)}
				>
					<option value="status">{labels.byStatus}</option>
					<option value="host">{labels.byHost}</option>
					<option value="project">{labels.byProject}</option>
				</select>
				<select
					className={control}
					aria-label={labels.project}
					value={project}
					onChange={(e) => setProject(e.target.value)}
				>
					<option value="">{labels.allProjects}</option>
					{projects.map((name) => (
						<option key={name}>{name}</option>
					))}
				</select>
				<select className={control} aria-label={labels.host} value={host} onChange={(e) => setHost(e.target.value)}>
					<option value="">{labels.allHosts}</option>
					{hosts.map((name) => (
						<option key={name}>{name}</option>
					))}
				</select>
				<span className="ml-auto mr-2 tabular-nums">{demoFormat(labels.step, { n: tick })}</span>
				<select
					className={control}
					aria-label={labels.seed}
					value={seed}
					onChange={(e) => {
						setSeed(Number(e.target.value));
						reset();
					}}
				>
					{[1, 2, 3].map((n) => (
						<option key={n} value={n}>
							{demoFormat(labels.seedValue, { n })}
						</option>
					))}
				</select>
				<select
					className={control}
					aria-label={labels.stepDuration}
					value={seconds}
					onChange={(e) => setSeconds(Number(e.target.value))}
				>
					{[1, 2, 5].map((n) => (
						<option key={n} value={n}>
							{demoFormat(labels.duration, { n })}
						</option>
					))}
				</select>
				<button className={control} onClick={() => setPaused(!paused)}>
					{paused ? labels.resume : labels.pause}
				</button>
				<button className={control} onClick={reset}>
					{labels.reset}
				</button>
			</div>
			<div className={paused ? "min-h-0 flex-1 [&_*]:[animation-play-state:paused]" : "min-h-0 flex-1"}>
				{!visible.length ? (
					<p className="p-6">{labels.noWorkers}</p>
				) : group === "status" ? (
					<SessionsBoardGridView
						key={replay}
						columns={columns}
						labels={{ columnAria: (label) => label }}
						sessions={visible}
						renderSessionCard={renderCard}
					/>
				) : (
					<div className="flex h-full divide-x divide-border-strong overflow-x-auto">
						{(group === "host" ? hosts : projects).map((name) => {
							const rows = visible.filter((row) => row[group] === name);
							if (!rows.length) return null;
							return (
								<section key={name} aria-label={name} className="flex min-w-60 flex-1 flex-col">
									<h2 className="flex h-12 shrink-0 items-center justify-between border-b border-border-strong px-4 font-medium">
										{name}
										<span className="text-muted-foreground">{rows.length}</span>
									</h2>
									<div className="board-scrollbar flex flex-col gap-2.5 overflow-y-auto p-3">
										{rows.map(renderCard)}
									</div>
								</section>
							);
						})}
					</div>
				)}
			</div>
			<footer className="flex shrink-0 flex-wrap items-center gap-3 border-t border-border-strong bg-surface px-5 py-4">
				<strong>{labels.events}</strong>
				{worker ? (
					<>
						<span className="font-mono">
							{worker.id} · {worker.project} · {worker.host} ({stateLabel[worker.hostState]})
						</span>
						<span>{worker.events.join(" → ")}</span>
					</>
				) : (
					labels.inspectWorker
				)}
			</footer>
		</main>
	);
}
