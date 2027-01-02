import { OverviewReview } from "./OverviewReview";
import { OverviewHosts } from "./OverviewHosts";
import { StandaloneReviews } from "./StandaloneReviews";
import { useMemo, useState, type ReactNode } from "react";
import { useNavigate } from "@tanstack/react-router";
import { useTranslation } from "react-i18next";
import { Archive, ChevronRight, Folder, FolderOpen, GitPullRequest, Loader2, PanelRightOpen, Trash2, TriangleAlert, X } from "lucide-react";
import { getKanbanColumnView, sessionLifecycleState, sessionLifecycleStateView } from "@aoagents/product-ui";
import { ConfirmDialog } from "./ConfirmDialog";
import { ReportHistory } from "./ReportHistory";
import { OverviewOrphans, OverviewResources } from "./OverviewResources";
import { OrchestratorIcon } from "./icons";
import { NavRowHighlight } from "./NavRowHighlight";
import { AppLink } from "./AppLink";
import { Tooltip, TooltipContent, TooltipTrigger } from "./ui/tooltip";
import { Badge } from "./ui/badge";
import { Button } from "./ui/button";
import { Checkbox } from "./ui/checkbox";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "./ui/select";
import { Skeleton } from "./ui/skeleton";
import { useTerminateSession } from "../hooks/useTerminateSession";
import { useCleanupWorktrees, useWorktreesQuery, type WorktreeUsage } from "../hooks/useWorktrees";
import { useStuckDeliveriesBySession } from "../hooks/useStuckDeliveries";
import { useProcessInventoryQuery } from "../hooks/useProcessInventoryQuery";
import { useWorkspaceQuery } from "../hooks/useWorkspaceQuery";
import type { KanbanColumn, WorkspaceSession, WorkspaceSummary } from "../types/workspace";
import { sortedPRs } from "../types/workspace";
import { apiErrorMessage } from "../lib/api-client";
import { formatBytes } from "../lib/format-bytes";
import { formatTimeCompact, formatTimeTerse } from "../lib/format-time";
import { projectNavigateTarget, sessionNavigateTarget } from "../lib/navigate-to-session";
import { prCanMerge, sessionPRDisplaySummaries } from "../lib/pr-display";
import { getOrchestratorStatusDotView, getSessionStatusDotView, getSessionStatusView } from "../lib/session-presentation";
import { hidesShellTopbar } from "../lib/platform";
import { useUiStore } from "../stores/ui-store";
import type { MessageKey } from "../i18n";
import { cn } from "../lib/utils";

type StatusFilter = "all" | "running" | "idle" | "blocked" | "exited" | "waiting" | "unknown" | "gate" | "test" | "quota";

// One column of the issue's lifecycle: what the daemon's kanbanColumn already
// answers. Spawning is the pre-worktree provisioning slice of "building".
const STAGE_FILTERS: KanbanColumn[] = ["building", "validating", "needs_review", "ready", "archive"];

// Row chrome mirrors the left Projects panel (issue #330): the same 32px rows
// and hover-reveal action buttons. A copy of the sidebar's action-button class
// so the overview carries the identical visual language without importing the
// sidebar's module graph.
const ROW_ACTION_BUTTON_CLASS =
	"sidebar-icon-action grid size-6 shrink-0 place-items-center rounded-md !bg-transparent text-passive hover:!bg-interactive-hover focus:!bg-transparent focus-visible:!bg-interactive-hover active:!bg-interactive-hover data-[state=open]:!bg-interactive-hover hover:text-foreground focus-visible:text-foreground disabled:pointer-events-none disabled:opacity-50 data-[state=open]:text-foreground [&_svg]:size-icon-md";

// Keep termination safeguards on the shared lifecycle. Only the overview
// distinguishes missing telemetry and confirmed reasons for waiting.
function overviewState(session: WorkspaceSession) {
	const state = sessionLifecycleState(session);
	if (session.isTerminated) return "exited";
	if (session.statusReadiness && session.statusReadiness !== "ready") return "unknown";
	if (state === "exited" || state === "provisioning" || session.provisionState === "failed") return state;
	if (session.activity?.state === "blocked") return "gate";
	const reason = session.turnFailure?.reason;
	if (session.activity?.state === "waiting_input" && (reason === "usage_limit" || reason === "rate_limit")) return "quota";
	if (state === "idle") {
		const missingActivity = session.qaWaitUnavailable || !session.activity || session.activity.state === "unknown" || session.status === "no_signal";
		if (!missingActivity && session.activity?.state === "idle" && (session.qaWait || session.watchedCI?.state === "pending")) return "test";
		if (!missingActivity && session.activity?.state === "idle" && session.stackMergeGateUrl) return "gate";
		// The daemon confirmed a failed turn, even if its cause is unknown.
		// Keep genuine working, wait, and gate facts above this presentation.
		if (session.status === "unknown_error") return "failed";
		if (missingActivity) return "unknown";
	}
	return state;
}

function workerBucket(state: ReturnType<typeof overviewState>) {
	if (state === "running" || state === "idle" || state === "exited") return state;
	if (state === "unknown" || state === "provisioning") return "unknown";
	return "waiting";
}

function matchesStatusFilter(session: WorkspaceSession, filter: StatusFilter): boolean {
	if (filter === "all") return true;
	if (session.kind !== "worker" || isArchivedRow(session)) return false;
	const state = overviewState(session);
	if (filter === "blocked") return state === "blocked" || state === "waiting_input" || state === "gate" || state === "quota" || state === "failed";
	return filter === state || filter === workerBucket(state);
}

const waitLabels = { gate: "overview.waitGate", test: "overview.waitCheck", quota: "overview.waitQuota" } as const;

// Whether the session's merge gate is open, and the one fact holding it shut
// when it is not. Reads the same facts the PR card's ao merge flow reads:
// PR open, checks green, no conflicts, review approved (or not required), no
// unresolved comments. Returns undefined when no fact holds a verdict —
// a closed PR shows the split-archive phrase, and an unknown CI state (the
// fork maps cancelled checks to unknown) must not read as provider-blocked.
function overviewMergeGate(session: WorkspaceSession, t: (key: MessageKey, values?: Record<string, unknown>) => string): string | undefined {
	const [pr] = sessionPRDisplaySummaries(session);
	if (!pr) return undefined;
	if (pr.state === "merged") return t("displayStatus.merged");
	if (pr.state === "closed") return t("displayStatus.closedWithoutMerge");
	if (pr.state === "draft") return t("overview.gateDraft");
	if (session.qaWait?.prUrl === pr.url) return t("overview.waitTest");
	if (session.watchedCI?.prUrl === pr.url && session.watchedCI.state === "pending") return t("overview.waitCI");
	if (prCanMerge(pr)) return t("overview.gateOpen");
	if (pr.review.decision === "changes_requested") return t("overview.gateChanges");
	if (pr.review.decision === "review_required") return t("overview.gateReview");
	if (pr.review.hasUnresolvedHumanComments) return t("overview.gateComments");
	if (pr.ci.state === "failing") return t("overview.gateCi");
	if (pr.mergeability.state === "conflicting") return t("overview.gateConflicts");
	if (pr.ci.state === "pending") return t("overview.gateChecks");
	if (pr.ci.state === "unknown") return undefined;
	return t("overview.gateProvider");
}

// A terminated session is history, whatever signals it still carries (issue
// #350, owner directive: the default list holds only current sessions). Its
// debts — undelivered messages, a kept dirty worktree — surface as project
// band counters instead of propping up a dead row; the "show archived" toggle
// reveals the rows themselves.
function isArchivedRow(session: WorkspaceSession): boolean {
	return Boolean(session.isTerminated);
}

// Count the dirty-worktree debt a project carries: terminated sessions whose
// teardown kept a dirty worktree because cleanup would have discarded changes.
function dirtyWorktreeCount(sessions: WorkspaceSession[]): number {
	return sessions.filter((session) => session.isTerminated && session.workspaceCleanup === "preserved_dirty").length;
}

function translator(t: (key: MessageKey, values?: Record<string, unknown>) => string) {
	return (key: string, values?: Record<string, unknown>) => t(key as MessageKey, values);
}

export function OverviewPage() {
	const { t } = useTranslation();
	const navigate = useNavigate();
	const showPageTitle = hidesShellTopbar();
	const workspacesQuery = useWorkspaceQuery({ includeCloud: false, refetchOnWindowFocus: true });
	const worktreesQuery = useWorktreesQuery();
	const cleanup = useCleanupWorktrees();
	const stuckBySession = useStuckDeliveriesBySession();
	const inventoryQuery = useProcessInventoryQuery();
	const [projectFilter, setProjectFilter] = useState("all");
	const [statusFilter, setStatusFilter] = useState<StatusFilter>("all");
	const [stageFilter, setStageFilter] = useState<KanbanColumn | "all">("all");
	const [runningOnly, setRunningOnly] = useState(false);
	const [showArchived, setShowArchived] = useState(false);
	const [collapsedProjects, setCollapsedProjects] = useState<ReadonlySet<string>>(new Set());
	const [selectedIds, setSelectedIds] = useState<ReadonlySet<string>>(new Set());
	const [cleanupTarget, setCleanupTarget] = useState<WorkspaceSummary | null>(null);
	const [terminateTargets, setTerminateTargets] = useState<WorkspaceSession[]>([]);
	const showGlobalToast = useUiStore((state) => state.showGlobalToast);

	const workspaces = workspacesQuery.data ?? [];
	const worktreesBySession = useMemo(() => {
		const bySession = new Map<string, WorktreeUsage>();
		for (const ws of worktreesQuery.data ?? []) bySession.set(ws.sessionId, ws);
		return bySession;
	}, [worktreesQuery.data]);
	const orphanTrees = useMemo(
		() => (inventoryQuery.data?.trees ?? []).filter((tree) => tree.state === "orphan"),
		[inventoryQuery.data],
	);

	// Worker status filters always exclude history, just like the counts.
	const archivesVisible = showArchived || stageFilter === "archive";

	const groups = useMemo(() => {
		const visible = workspaces.filter((project) => projectFilter === "all" || project.id === projectFilter);
		return visible.map((project) => {
			let hiddenArchived = 0;
			const matches = project.sessions.filter((session) => {
				if (!matchesStatusFilter(session, statusFilter)) return false;
				if (stageFilter !== "all" && (session.kanbanColumn ?? "building") !== stageFilter) return false;
				// Running only narrows (issue #342): it never re-reveals a row the
				// visibility rule hides, and running sessions are never terminated
				// so the rule below cannot hide one of them.
				if (runningOnly && (session.kind !== "worker" || overviewState(session) !== "running")) return false;
				if (!archivesVisible && isArchivedRow(session)) {
					hiddenArchived += 1;
					return false;
				}
				return true;
			});
			const orchestrators = matches.filter((session) => session.kind === "orchestrator");
			const workers = matches.filter((session) => session.kind !== "orchestrator");
			let bytes = 0;
			let reclaimable = 0;
			let undelivered = 0;
			for (const session of project.sessions) {
				undelivered += stuckBySession.get(session.id) ?? 0;
				const ws = worktreesBySession.get(session.id);
				if (!ws) continue;
				bytes += ws.bytes;
				if (ws.terminated) reclaimable += 1;
			}
			return {
				project,
				sessions: [...orchestrators, ...workers],
				bytes,
				reclaimable,
				undelivered,
				dirtyWorktrees: dirtyWorktreeCount(project.sessions),
				hiddenArchived,
			};
		});
	}, [workspaces, projectFilter, statusFilter, stageFilter, runningOnly, archivesVisible, stuckBySession, worktreesBySession]);
	const hiddenArchivedCount = groups.reduce((total, group) => total + group.hiddenArchived, 0);
	const counts = useMemo(() => {
		const totals = { running: 0, waiting: 0, idle: 0, unknown: 0, exited: 0, gate: 0, test: 0, quota: 0 };
		for (const { sessions } of groups) {
			for (const session of sessions) {
				if (session.kind !== "worker" || isArchivedRow(session)) continue;
				const state = overviewState(session);
				totals[workerBucket(state)]++;
				if (state === "gate" || state === "test" || state === "quota") totals[state]++;
			}
		}
		return totals;
	}, [groups]);

	// Only rows the screen currently shows may join a batch: the selection is
	// intersected with the visible (filtered, non-terminated) session ids, so a
	// filter change or a termination silently drops the row instead of letting
	// Terminate reach a session the user can no longer see.
	const selectableIds = useMemo(
		() => groups.flatMap((group) => group.sessions.filter((session) => !session.isTerminated).map((session) => session.id)),
		[groups],
	);
	const selectableIdSet = useMemo(() => new Set(selectableIds), [selectableIds]);
	const selectedSessions = useMemo(
		() =>
			workspaces
				.flatMap((project) => project.sessions)
				.filter((session) => selectedIds.has(session.id) && selectableIdSet.has(session.id)),
		[workspaces, selectableIdSet, selectedIds],
	);
	const allSelected = selectableIds.length > 0 && selectableIds.every((id) => selectedIds.has(id));
	const someSelected = selectableIds.some((id) => selectedIds.has(id));

	const toggleSelectAll = () => {
		setSelectedIds((current) => {
			const next = new Set(current);
			if (allSelected) {
				for (const id of selectableIds) next.delete(id);
			} else {
				for (const id of selectableIds) next.add(id);
			}
			return next;
		});
	};

	const toggleSelect = (id: string) => {
		setSelectedIds((current) => {
			const next = new Set(current);
			if (next.has(id)) next.delete(id);
			else next.add(id);
			return next;
		});
	};

	const cleanupTargetStats = useMemo(() => {
		if (!cleanupTarget) return { count: 0, size: 0 };
		let count = 0;
		let size = 0;
		for (const session of cleanupTarget.sessions) {
			const ws = worktreesBySession.get(session.id);
			if (ws?.terminated) {
				count += 1;
				size += ws.bytes;
			}
		}
		return { count, size };
	}, [cleanupTarget, worktreesBySession]);

	const runCleanup = () => {
		if (!cleanupTarget) return;
		const project = cleanupTarget;
		cleanup.mutate(project.id, {
			onSuccess: (result) => {
				setCleanupTarget(null);
				const freed = (result?.reclaimed ?? []).reduce((total, item) => total + item.bytes, 0);
				showGlobalToast(
					t("overview.cleanupDone"),
					freed > 0 ? t("overview.cleanupFreed", { size: formatBytes(freed), project: project.name }) : t("overview.cleanupNothing", { project: project.name }),
				);
			},
		});
	};

	// One kill endpoint call per target through the shared terminate mutation —
	// optimistic drop, restorable archive, and the rollback-on-error semantics
	// every other surface uses. The dialog stays open with the error when any
	// leg fails; the successful legs keep their optimistic rows.
	const terminate = useTerminateSession();
	const runTerminate = async () => {
		const targets = [...terminateTargets];
		try {
			for (const target of targets) await terminate.mutateAsync(target);
		} catch {
			return;
		}
		setSelectedIds(new Set());
		setTerminateTargets([]);
		showGlobalToast(t("overview.terminateDone", { count: targets.length }));
	};

	const openSession = (session: WorkspaceSession) => {
		void navigate(sessionNavigateTarget(session.workspaceId, session.id));
	};

	// The PR card lives in the session inspector's summary view: navigate to the
	// session with that view forced open, the same ui-store state a manual
	// inspector toggle writes.
	const openPrCard = (session: WorkspaceSession) => {
		const ui = useUiStore.getState();
		ui.setInspectorView(session.id, "summary");
		ui.setInspectorOpen(session.id, true);
		void navigate(sessionNavigateTarget(session.workspaceId, session.id));
	};

	const filterSelect = (value: string, onChange: (next: string) => void, label: string, items: { value: string; label: string }[]) => (
		<Select value={value} onValueChange={onChange}>
			<SelectTrigger className="h-8 w-36 text-xs" aria-label={label}>
				<SelectValue />
			</SelectTrigger>
			<SelectContent>
				{items.map((item) => (
					<SelectItem key={item.value} value={item.value} className="text-xs">
						{item.label}
					</SelectItem>
				))}
			</SelectContent>
		</Select>
	);

	const stageLabel = (column: KanbanColumn) => getKanbanColumnView(column, translator(t)).label;

	const terminateBlockedCount = terminateTargets.filter((session) => {
		const state = sessionLifecycleState(session);
		return state === "blocked" || state === "waiting_input";
	}).length;
	const terminateSingle = terminateTargets.length === 1;

	const showHosts = !workspacesQuery.isError && !workspacesQuery.isLoading && workspacesQuery.data?.length === 0;
	return (
		<div className="flex min-h-0 flex-1 flex-col bg-background">
			{/* The screen's one scroll container, on the sidebar's own list pattern.
				The v2 rework (#330/#332) mounted a Radix ScrollArea without its
				Scrollbar part, which leaves the viewport overflow-y: hidden — the
				screen rendered fully but nothing could scroll (issue #347). The
				filter titlebar and each project band header stick inside it; the
				resource strip is an ordinary scrolling row. */}
			<main className="scrollbar-none min-h-0 flex-1 overflow-x-hidden overflow-y-auto overscroll-contain">
				{(!showHosts || showPageTitle) && <header className="overview-sticky-titlebar workspace-topbar-container center-panel-titlebar sticky top-0 z-20 flex h-toolbar items-center justify-between gap-3 border-b border-border-strong bg-background pr-2">
					<h1 className={showPageTitle ? "text-base font-semibold" : "sr-only"}>{t("overview.title")}</h1>
					{!showHosts && <div className="flex shrink-0 items-center gap-2">
						{selectedSessions.length > 0 && (
							<div className="flex items-center gap-1" data-testid="overview-bulk-bar">
								<span className="text-xs text-muted-foreground">{t("overview.selectedCount", { count: selectedSessions.length })}</span>
								<Button
									variant="ghost"
									size="sm"
									className="h-7 px-2 text-xs text-error hover:bg-error/10 hover:text-error"
									onClick={() => setTerminateTargets(selectedSessions)}
								>
									{t("overview.terminate")}
								</Button>
								<Button
									variant="ghost"
									size="sm"
									className="size-7 p-0 text-muted-foreground"
									aria-label={t("overview.clearSelection")}
									title={t("overview.clearSelection")}
									onClick={() => setSelectedIds(new Set())}
								>
									<X className="size-3.5" aria-hidden="true" />
								</Button>
							</div>
						)}
						<Checkbox
							checked={allSelected ? true : someSelected ? "indeterminate" : false}
							onCheckedChange={toggleSelectAll}
							aria-label={t("overview.selectAll")}
							className="ml-1"
						/>
						<Button
							variant="ghost"
							size="sm"
							className="h-7 px-2 text-xs"
							aria-pressed={showArchived}
							onClick={() => setShowArchived((current) => !current)}
						>
							{showArchived ? t("overview.hideArchived") : t("overview.showArchived")}
						</Button>
						{hiddenArchivedCount > 0 && (
							<span
								data-testid="overview-archived-count"
								className="shrink-0 font-mono text-xs tabular-nums text-muted-foreground"
								title={t("overview.archivedCount", { count: hiddenArchivedCount })}
							>
								{t("overview.archivedCount", { count: hiddenArchivedCount })}
							</span>
						)}
						<Button
							variant="ghost"
							size="sm"
							className="h-7 px-2 text-xs"
							aria-pressed={runningOnly}
							onClick={() => setRunningOnly((current) => !current)}
						>
							{t("overview.filterRunning")}
						</Button>
						{filterSelect(projectFilter, setProjectFilter, t("overview.filterProject"), [
							{ value: "all", label: t("overview.filterAll") },
							...workspaces.map((project) => ({ value: project.id, label: project.name })),
						])}
						{filterSelect(statusFilter, (next) => setStatusFilter(next as StatusFilter), t("overview.columnStatus"), [
							{ value: "all", label: t("overview.filterAll") },
							{ value: "running", label: t("overview.filterWorking") },
							{ value: "waiting", label: t("overview.waiting") },
							{ value: "unknown", label: t("activity.unknown") },
							...Object.entries(waitLabels).map(([value, key]) => ({ value, label: t(key) })),
							{ value: "idle", label: t("overview.filterIdle") },
							{ value: "blocked", label: t("overview.filterBlocked") },
							{ value: "exited", label: t("overview.filterExited") },
						])}
						{filterSelect(stageFilter, (next) => setStageFilter(next as KanbanColumn | "all"), t("overview.columnStage"), [
							{ value: "all", label: t("overview.filterAll") },
							...STAGE_FILTERS.map((column) => ({ value: column, label: stageLabel(column) })),
						])}
					</div>}
				</header>}
				{showHosts && <OverviewHosts inventory={inventoryQuery.isError ? null : inventoryQuery.data} />}
				<StandaloneReviews />
				{!showHosts && <OverviewResources />}
				{!showHosts && !workspacesQuery.isLoading && !workspacesQuery.isError && (
					<div data-testid="overview-worker-counts" className="flex flex-wrap gap-x-4 px-4 pt-2 text-xs tabular-nums text-muted-foreground">
						<span data-testid="overview-running-count">{t("overview.runningCount", { count: counts.running })}</span>
						<span>{t("overview.waiting")} ({counts.waiting})</span>
						{(Object.keys(waitLabels) as Array<keyof typeof waitLabels>).map((reason) => (
							<span key={reason}>{t(waitLabels[reason])} ({counts[reason]})</span>
						))}
						<span>{t("overview.filterIdle")} ({counts.idle})</span>
						<span>{t("activity.unknown")} ({counts.unknown})</span>
						<span>{t("overview.filterExited")} ({counts.exited})</span>
					</div>
				)}
				<div className="px-4 py-3">
					{workspacesQuery.isError ? (
						<p role="alert" className="p-4 text-sm text-error">{t("shell.couldNotLoadProjects")}</p>
					) : workspacesQuery.isLoading ? (
						<div className="flex flex-col gap-2 p-4">
							<Skeleton className="h-8 w-1/3" />
							<Skeleton className="h-9 w-full" />
							<Skeleton className="h-9 w-full" />
							<Skeleton className="h-9 w-2/3" />
						</div>
					) : workspaces.length === 0 ? null : (
						<div>
							{orphanTrees.length > 0 && (
								<div className="mb-2">
									<OverviewOrphans trees={orphanTrees} onKilled={refreshInventory} />
								</div>
							)}
							{groups.map(({ project, sessions, bytes, reclaimable, undelivered, dirtyWorktrees }) => (
								<ProjectGroup
									key={project.id}
									bytes={bytes}
									cleanupBusy={cleanup.isPending}
									collapsed={collapsedProjects.has(project.id)}
									onToggleCollapsed={() => toggleCollapsed(project.id)}
									onOpenOrchestrator={openSession}
									project={project}
									reclaimable={reclaimable}
									sessions={sessions}
									undelivered={undelivered}
									dirtyWorktrees={dirtyWorktrees}
									worktreesBySession={worktreesBySession}
									onCleanup={() => setCleanupTarget(project)}
									onOpenPrCard={openPrCard}
									onOpenSession={openSession}
									onSelect={toggleSelect}
									selectedIds={selectedIds}
									stuckBySession={stuckBySession}
									onTerminate={(session) => setTerminateTargets([session])}
								/>
							))}
						</div>
					)}
				</div>
			</main>
			<ConfirmDialog
				open={cleanupTarget !== null}
				destructive
				busy={cleanup.isPending}
				title={t("overview.cleanupTitle", { project: cleanupTarget?.name ?? "" })}
				description={t("overview.cleanupDescription", { count: cleanupTargetStats.count, size: formatBytes(cleanupTargetStats.size) })}
				confirmLabel={t("overview.cleanupConfirm")}
				error={cleanup.isError ? apiErrorMessage(cleanup.error) : null}
				onConfirm={runCleanup}
				onOpenChange={(open) => {
					if (!open) setCleanupTarget(null);
				}}
			/>
			<ConfirmDialog
				open={terminateTargets.length > 0}
				destructive
				busy={terminate.isPending}
				title={
					terminateSingle
						? t("overview.terminateOneTitle", { title: terminateTargets[0]?.title ?? "" })
						: t("overview.terminateManyTitle", { count: terminateTargets.length })
				}
				description={
					terminateSingle
						? t("overview.terminateOneDescription", {
								title: terminateTargets[0]?.title ?? "",
								project: terminateTargets[0]?.workspaceName ?? "",
							})
						: t("overview.terminateManyDescription")
				}
				confirmLabel={t("overview.terminate")}
				confirmAriaLabel={t("overview.terminateAria", { count: terminateTargets.length })}
				error={terminate.isError && !terminate.isPending ? apiErrorMessage(terminate.error) : null}
				onConfirm={() => void runTerminate()}
				onOpenChange={(open) => {
					if (!open) setTerminateTargets([]);
				}}
			>
				{terminateBlockedCount > 0 && (
					<p className="text-xs leading-5 text-warning">
						{terminateBlockedCount === 1
							? t("overview.terminateBlockedWarning")
							: t("overview.terminateBlockedWarningMany", { count: terminateBlockedCount })}
					</p>
				)}
				{!terminateSingle && (
					<ul className="mt-1 max-h-40 space-y-0.5 overflow-y-auto text-xs text-muted-foreground">
						{terminateTargets.map((session) => (
							<li key={session.id} className="truncate">
								{t("overview.terminateListRow", { title: session.title, project: session.workspaceName })}
								{(sessionLifecycleState(session) === "blocked" || sessionLifecycleState(session) === "waiting_input") && (
									<span className="text-warning"> · {t("overview.terminateWaitingLabel")}</span>
								)}
							</li>
						))}
					</ul>
				)}
			</ConfirmDialog>
		</div>
	);

	function refreshInventory() {
		void inventoryQuery.refetch();
	}

	function toggleCollapsed(projectId: string) {
		setCollapsedProjects((current) => {
			const next = new Set(current);
			if (next.has(projectId)) next.delete(projectId);
			else next.add(projectId);
			return next;
		});
	}
}

// One project band: a sidebar project row (folder disclosure, orchestrator
// status dot, name, per-project counters, cleanup action) with its sessions
// as nested sidebar-style rows.
function ProjectGroup({
	project,
	sessions,
	bytes,
	reclaimable,
	undelivered,
	dirtyWorktrees,
	collapsed,
	onToggleCollapsed,
	onOpenOrchestrator,
	cleanupBusy,
	worktreesBySession,
	selectedIds,
	stuckBySession,
	onCleanup,
	onOpenSession,
	onOpenPrCard,
	onSelect,
	onTerminate,
}: {
	project: WorkspaceSummary;
	sessions: WorkspaceSession[];
	bytes: number;
	reclaimable: number;
	undelivered: number;
	dirtyWorktrees: number;
	collapsed: boolean;
	onToggleCollapsed: () => void;
	onOpenOrchestrator: (session: WorkspaceSession) => void;
	cleanupBusy: boolean;
	worktreesBySession: Map<string, WorktreeUsage>;
	selectedIds: ReadonlySet<string>;
	stuckBySession: Map<string, number>;
	onCleanup: () => void;
	onOpenSession: (session: WorkspaceSession) => void;
	onOpenPrCard: (session: WorkspaceSession) => void;
	onSelect: (id: string) => void;
	onTerminate: (session: WorkspaceSession) => void;
}) {
	const { t } = useTranslation();
	const navigate = useNavigate();
	const orchestrator = sessions.find((session) => session.kind === "orchestrator");
	const orchestratorDot = orchestrator ? getOrchestratorStatusDotView(orchestrator) : undefined;
	return (
		<section data-project-id={project.id} className="mb-1">
			<div
				className={cn(
					// Sticks under the filter titlebar while its band scrolls (issue
					// #347). On translucent windows styles.css swaps this pill to a
					// solid fill so the rows sliding underneath stay covered.
					"group/nav-row sticky top-toolbar z-10 flex h-8 w-full items-center gap-2 rounded-lg bg-surface px-2.5 text-sm font-medium",
				)}
				data-project-row=""
			>
				<NavRowHighlight />
				<button
					type="button"
					tabIndex={-1}
					aria-label={t("overview.toggleProject", { name: project.name })}
					aria-expanded={!collapsed}
					className="relative z-[1] -ml-1 grid size-6 shrink-0 place-items-center rounded-md text-passive hover:text-foreground focus-visible:text-foreground"
					onClick={onToggleCollapsed}
				>
					<ChevronRight aria-hidden="true" className={cn("size-icon-md transition-transform", !collapsed && "rotate-90")} />
				</button>
				<span aria-hidden="true" className="relative z-[1] inline-flex size-icon-md shrink-0 items-center justify-center text-muted-foreground">
					{collapsed ? <Folder strokeWidth={1.75} /> : <FolderOpen strokeWidth={1.75} />}
				</span>
				{orchestratorDot && (
					<span
						aria-hidden="true"
						className={cn("relative z-[1] size-2 shrink-0 rounded-full", orchestratorDot.className, orchestratorDot.breathe && "animate-status-pulse")}
						title={orchestratorDot.title}
					/>
				)}
				<button
					type="button"
					className="relative z-[1] min-w-0 flex-1 truncate text-left hover:text-foreground focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
					onClick={() => void navigate(projectNavigateTarget(project.id))}
					data-project-name=""
				>
					{project.name}
				</button>
				{project.kind !== "cloud" && <ReportHistory project={project} />}
				{undelivered > 0 && (
					<BadgeCount count={undelivered} label={t("overview.undeliveredCount", { count: undelivered })} />
				)}
				{dirtyWorktrees > 0 && (
					<BadgeCount
						count={dirtyWorktrees}
						label={t("overview.dirtyCount", { count: dirtyWorktrees })}
						icon={<TriangleAlert aria-hidden="true" className="size-2.5" />}
					/>
				)}
				{bytes > 0 && (
					<span className="relative z-[1] shrink-0 font-mono text-xs tabular-nums text-muted-foreground">
						{formatBytes(bytes)}
						{reclaimable > 0 ? ` · ${t("overview.reclaimable", { count: reclaimable })}` : ""}
					</span>
				)}
				<Button
					variant="ghost"
					size="sm"
					className="relative z-[1] h-7 shrink-0 gap-1 px-2 text-xs"
					disabled={reclaimable === 0 || cleanupBusy}
					title={reclaimable === 0 ? t("overview.nothingToClean") : undefined}
					onClick={onCleanup}
				>
					<Trash2 className="size-3.5" aria-hidden="true" />
					{t("overview.cleanup")}
				</Button>
				{orchestrator && (
					<span className="relative z-[1] ml-1 flex shrink-0 items-center">
						<button
							type="button"
							aria-label={t("overview.openOrchestrator", { name: project.name })}
							title={t("overview.openOrchestrator", { name: project.name })}
							className={ROW_ACTION_BUTTON_CLASS}
							onClick={() => onOpenOrchestrator(orchestrator)}
						>
							<OrchestratorIcon aria-hidden="true" />
						</button>
					</span>
				)}
			</div>
			{!collapsed && (
				<div className="pl-0.5">
					{sessions.length === 0 ? (
						<div className="flex h-8 w-full items-center rounded-lg px-2.5 pl-7 text-xs text-muted-foreground">
							{t("overview.projectEmpty")}
						</div>
					) : (
						sessions.map((session) => (
							<SessionRow
								key={session.id}
								session={session}
								selected={selectedIds.has(session.id)}
								undelivered={stuckBySession.get(session.id) ?? 0}
								worktree={worktreesBySession.get(session.id)}
								onOpen={onOpenSession}
								onOpenPrCard={onOpenPrCard}
								onSelect={onSelect}
								onTerminate={onTerminate}
							/>
						))
					)}
				</div>
			)}
		</section>
	);
}

// One session as a sidebar-style row: checkbox, status dot, title, then the
// PR icon, worker activity, worktree size, last touch and row actions.
function SessionRow({
	session,
	selected,
	undelivered,
	worktree,
	onOpen,
	onOpenPrCard,
	onSelect,
	onTerminate,
}: {
	session: WorkspaceSession;
	selected: boolean;
	undelivered: number;
	worktree: WorktreeUsage | undefined;
	onOpen: (session: WorkspaceSession) => void;
	onOpenPrCard: (session: WorkspaceSession) => void;
	onSelect: (id: string) => void;
	onTerminate: (session: WorkspaceSession) => void;
}) {
	const { t } = useTranslation();
	const navigate = useNavigate();
	const state = overviewState(session);
	const dot = getSessionStatusDotView(session);
	const running = state === "running";
	const label = state === "failed" ? getSessionStatusView("unknown_error", t).label
		: state === "unknown" ? t("activity.unknown")
		: state === "running" ? t("overview.working")
		: state === "provisioning" ? t("overview.stageSpawning")
		: state === "test" ? t(session.qaWait ? "overview.waitTest" : "overview.waitCI")
		: state === "gate" || state === "quota" ? t(waitLabels[state])
		: sessionLifecycleStateView(state, (key) => t(key as MessageKey)).label;
	const gate = state !== "exited" && state !== "unknown" && session.stackMergeGateUrl
		? session.prs.find((item) => item.url === session.stackMergeGateUrl && item.state === "open")
		: undefined;
	const qa = state === "test" ? session.qaWait : undefined;
	const ci = session.activity?.state === "idle" && (state === "test" || state === "idle" || state === "gate") ? session.watchedCI : undefined;
	const ciLabel = ci?.state === "pending" ? t("overview.waitCI")
		: ci?.state === "passing" ? `CI · ${t("pr.ci.passing")}`
		: ci?.state === "failing" ? `CI · ${t("pr.ci.failing")}`
		: `CI · ${t("inspector.review.cancelled")}`;
	const ciDetails = ci && [ciLabel, ci.name, session.id, ci.headSha, ci.since].join(" · ");
	const pr = sortedPRs(session)[0];
	// Older daemons only expose the session lane. With multiple PRs
	// it may describe a different link, so omit it in that case.
	const lane = pr?.kanbanColumn ?? (session.prs.length === 1 ? session.kanbanColumn : undefined);
	const stage = pr?.state === "merged" ? t("displayStatus.merged")
		: pr?.state === "closed" ? t("displayStatus.closedWithoutMerge")
		: lane ? getKanbanColumnView(lane, translator(t)).label : undefined;
	const prLabel = pr
		? [`PR #${pr.number}`, stage, overviewMergeGate(session, t)]
			.filter((part, i, parts) => part && parts.indexOf(part) === i).join(" · ")
		: "";
	const lastTouchAt = session.lastInteractionAt ?? session.lastUserMessageAt;
	return (
		<div
			className="group/nav-row relative flex h-8 w-full items-center gap-1.5 rounded-lg py-0 pl-1.5 pr-1 text-sm"
			data-session-row=""
			data-session-id={session.id}
		>
			<NavRowHighlight />
			{!session.isTerminated && (
				<Checkbox
					checked={selected}
					onCheckedChange={() => onSelect(session.id)}
					aria-label={t("overview.selectSession", { title: session.title })}
					className="relative z-[1] mr-0.5 shrink-0"
				/>
			)}
			<span className="relative z-[1] inline-flex shrink-0 items-center justify-center px-1" title={label}>
				{session.kind === "orchestrator" ? (
					// The orchestrator carries its own glyph in the status slot so an
					// orchestrator row never reads as a worker at a glance (issue
					// #342); the working tint keeps the live/quiet difference.
					<OrchestratorIcon
						aria-hidden="true"
						data-session-marker="orchestrator"
						className={cn("size-3.5 shrink-0", running ? "text-status-working" : "text-muted-foreground")}
					/>
				) : running ? (
					// The design system's working spinner is the liveness marker
					// (DESIGN.md status glyph rule 1): a row executing right now is
					// countable by its spinner alone, without reading any chip.
					<Loader2
						aria-hidden="true"
						data-session-marker="running"
						className="size-3.5 shrink-0 animate-spin text-status-working motion-reduce:animate-none"
					/>
				) : (
					<span
						aria-hidden="true"
						className={cn("size-2 rounded-full", dot.className, dot.breathe && "animate-status-pulse")}
						data-session-status={session.status}
						data-session-marker="dot"
					/>
				)}
			</span>
			<button
				type="button"
				className={cn(
					"relative z-[1] h-8 min-w-0 truncate text-left text-sm focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring",
					session.isTerminated ? "text-muted-foreground" : "text-muted-foreground group-hover/nav-row:text-foreground",
				)}
				onClick={() => onOpen(session)}
			>
				<span className="truncate">{session.title}</span>
			</button>
			{pr && (
				<Tooltip>
					<TooltipTrigger asChild>
						<AppLink href={pr.url} aria-label={prLabel} target="_blank" rel="noopener noreferrer" className="relative z-[1] shrink-0 rounded-sm text-muted-foreground hover:text-foreground focus-visible:ring-2 focus-visible:ring-ring">
							<GitPullRequest aria-hidden="true" className="size-3.5" />
						</AppLink>
					</TooltipTrigger>
					<TooltipContent>{prLabel}</TooltipContent>
				</Tooltip>
			)}
			<span className="flex-1" />
			{pr && (pr.state === "open" || pr.state === "draft") && <OverviewReview session={session} />}
			{undelivered > 0 && (
				<span className="relative z-[1] shrink-0">
					<BadgeCount count={undelivered} label={t("overview.undeliveredCount", { count: undelivered })} />
				</span>
			)}
			{gate && (
				<AppLink href={gate.url} target="_blank" rel="noopener noreferrer" className="relative z-[1] shrink-0 text-xs text-muted-foreground hover:underline">
					{t("overview.columnGate")} #{gate.number}
				</AppLink>
			)}
			{ci && (
				<AppLink href={ci.url} title={ciDetails} aria-label={ciDetails} target="_blank" rel="noopener noreferrer" className="relative z-[1] shrink-0 text-xs text-muted-foreground hover:underline">
					{ciLabel} · {formatTimeTerse(ci.since)}
				</AppLink>
			)}
			<span className="relative z-[1] w-44 shrink-0 truncate text-xs text-muted-foreground" title={label}>
				{qa ? (
					<button
						type="button"
						className="max-w-full truncate hover:underline"
						title={`${label} · ${qa.runId} · ${qa.qaSessionId} · ${qa.startedAt}`}
						onClick={() => void navigate(sessionNavigateTarget(session.workspaceId, qa.qaSessionId))}
					>
						{label} #{qa.prNumber} · {formatTimeTerse(qa.startedAt)}
					</button>
				) : ci?.state === "pending" ? ci.name : label}
			</span>
			<span className="relative z-[1] w-16 shrink-0 text-right">
				{worktree ? (
					<span className="font-mono text-xs tabular-nums text-muted-foreground" title={worktree.path}>
						{formatBytes(worktree.bytes)}
					</span>
				) : (
					<span className="text-xs text-passive">—</span>
				)}
			</span>
			<span className="relative z-[1] w-10 shrink-0 text-right font-sans text-micro tabular-nums text-passive">
				{lastTouchAt ? <time dateTime={lastTouchAt} title={t("shell.lastMessageAt", { time: formatTimeCompact(lastTouchAt) })}>{formatTimeTerse(lastTouchAt)}</time> : null}
			</span>
			<span className="relative z-[1] ml-1 flex shrink-0 items-center gap-0.5">
				{pr && (
					<button
						type="button"
						aria-label={t("overview.openPR")}
						title={t("overview.openPR")}
						className={ROW_ACTION_BUTTON_CLASS}
						onClick={() => onOpenPrCard(session)}
					>
						<PanelRightOpen aria-hidden="true" />
					</button>
				)}
				{!session.isTerminated && (
					<button
						type="button"
						aria-label={t("overview.terminateNamed", { title: session.title })}
						title={t("overview.terminate")}
						className={cn(ROW_ACTION_BUTTON_CLASS, "hover:!text-error")}
						onClick={() => onTerminate(session)}
					>
						<Archive aria-hidden="true" />
					</button>
				)}
			</span>
		</div>
	);
}

// A small warning-tone counter chip (project bands and session rows share it).
// The optional icon keeps same-toned chips distinguishable — color never
// carries the meaning alone (DESIGN.md).
function BadgeCount({ count, label, icon }: { count: number; label: string; icon?: ReactNode }) {
	return (
		<Badge variant="warning" className="h-4 shrink-0 gap-0.5 px-1.5 font-mono text-2xs tabular-nums" title={label}>
			{icon}
			{count}
		</Badge>
	);
}
