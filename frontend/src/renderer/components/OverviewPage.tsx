import { useMemo, useState, type ReactNode } from "react";
import { useNavigate } from "@tanstack/react-router";
import { useTranslation } from "react-i18next";
import {
	Archive, ChevronRight, CircleCheck, CircleHelp, CircleX, Clock3, Eye, Folder, FolderOpen,
	GitMerge, GitPullRequest, GitPullRequestClosed, GitPullRequestDraft, Loader2,
	MessageCircleQuestion, PencilLine, ShieldQuestion, Trash2, TriangleAlert, X,
} from "lucide-react";
import { getKanbanColumnView, sessionLifecycleState, sessionLifecycleStateView } from "@aoagents/product-ui";
import { ConfirmDialog } from "./ConfirmDialog";
import { OverviewOrphans, OverviewResources } from "./OverviewResources";
import { OrchestratorIcon } from "./icons";
import { NavRowHighlight } from "./NavRowHighlight";
import { ProductExternalLink } from "./ProductExternalLink";
import { Badge } from "./ui/badge";
import { Button } from "./ui/button";
import { Checkbox } from "./ui/checkbox";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "./ui/select";
import { Skeleton } from "./ui/skeleton";
import { Tooltip, TooltipContent, TooltipTrigger } from "./ui/tooltip";
import type { SessionPRSummary } from "../hooks/useSessionScmSummary";
import { useTerminateSession } from "../hooks/useTerminateSession";
import { useCleanupWorktrees, useWorktreesQuery, type WorktreeUsage } from "../hooks/useWorktrees";
import { useStuckDeliveriesBySession } from "../hooks/useStuckDeliveries";
import { useProcessInventoryQuery } from "../hooks/useProcessInventoryQuery";
import { useWorkspaceQuery } from "../hooks/useWorkspaceQuery";
import type { KanbanColumn, WorkspaceSession, WorkspaceSummary } from "../types/workspace";
import { apiErrorMessage } from "../lib/api-client";
import { formatBytes } from "../lib/format-bytes";
import { formatTimeCompact, formatTimeTerse } from "../lib/format-time";
import { projectNavigateTarget, sessionNavigateTarget } from "../lib/navigate-to-session";
import { prCanMerge, sessionPRDisplaySummaries } from "../lib/pr-display";
import { getOrchestratorStatusDotView } from "../lib/session-presentation";
import { hidesShellTopbar } from "../lib/platform";
import { useUiStore } from "../stores/ui-store";
import type { MessageKey } from "../i18n";
import { cn } from "../lib/utils";

const WORKER_FILTERS = [
	["working", "overview.filterWorking"],
	["blocked", "overview.filterBlocked"],
	["idle", "overview.filterIdle"],
	["unknown", "activity.unknown"],
	["exited", "overview.filterExited"],
] as const;

type WorkerFilter = (typeof WORKER_FILTERS)[number][0];
type StatusFilter = "all" | WorkerFilter;

// One column of the issue's lifecycle: what the daemon's kanbanColumn already
// answers. Spawning is the pre-worktree provisioning slice of "building".
const STAGE_FILTERS: KanbanColumn[] = ["building", "validating", "needs_review", "ready", "archive"];

// Row chrome mirrors the left Projects panel (issue #330): the same 32px rows
// and hover-reveal action buttons. A copy of the sidebar's action-button class
// so the overview carries the identical visual language without importing the
// sidebar's module graph.
const ROW_ACTION_BUTTON_CLASS =
	"sidebar-icon-action grid size-6 shrink-0 place-items-center rounded-md !bg-transparent text-passive hover:!bg-interactive-hover focus:!bg-transparent focus-visible:!bg-interactive-hover active:!bg-interactive-hover data-[state=open]:!bg-interactive-hover hover:text-foreground focus-visible:text-foreground disabled:pointer-events-none disabled:opacity-50 data-[state=open]:text-foreground [&_svg]:size-icon-md";

// Keep explicit lifecycle facts, but don't present an unreliable activity
// signal as evidence that the worker is idle or executing a live turn.
function overviewLifecycle(session: WorkspaceSession): ReturnType<typeof sessionLifecycleState> | "unknown" {
	const state = sessionLifecycleState(session);
	if (state === "waiting_input" && session.activity?.state === "blocked") return "blocked";
	if (state !== "running" && state !== "idle") return state;
	const activity = session.activity;
	if (
		(session.statusReadiness !== undefined && session.statusReadiness !== "ready") ||
		session.status === "no_signal" ||
		!activity ||
		activity.state === "unknown" ||
		(activity.state === "active" && activity.turnStalled)
	) return "unknown";
	return state;
}

// Each worker belongs to exactly one bucket. The row retains the more
// specific input, decision and spawning labels.
function activityBucket(session: WorkspaceSession): WorkerFilter {
	const state = overviewLifecycle(session);
	if (state === "running") return "working";
	if (state === "waiting_input") return "blocked";
	if (state === "provisioning") return "unknown";
	return state;
}

const REVIEW_ICONS = {
	approved: { Icon: CircleCheck, label: "pr.review.approved", color: "text-emerald-700 dark:text-emerald-300" },
	changes_requested: { Icon: PencilLine, label: "overview.gateChanges", color: "text-orange-700 dark:text-orange-300" },
	review_required: { Icon: Clock3, label: "overview.gateReview", color: "text-amber-700 dark:text-amber-300" },
	reviewing: { Icon: Eye, label: "displayStatus.reviewing", color: "text-status-working" },
	none: undefined,
} as const;

function overviewMergeGate(
	pr: SessionPRSummary,
	ready: boolean,
	t: (key: MessageKey) => string,
): string | undefined {
	if (pr.state === "merged") return t("displayStatus.merged");
	if (pr.state === "closed") return t("displayStatus.closedWithoutMerge");
	if (pr.state === "draft") return t("overview.gateDraft");
	if (prCanMerge(pr)) return ready ? t("overview.gateOpen") : undefined;
	if (pr.review.hasUnresolvedHumanComments) return t("overview.gateComments");
	if (pr.mergeability.state === "conflicting") return t("overview.gateConflicts");
	if (pr.ci.state === "pending") return t("overview.gateChecks");
	if (pr.ci.state === "unknown" || pr.ci.state === "failing" || pr.review.decision === "changes_requested" || pr.review.decision === "review_required") return undefined;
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
	const [workerFilter, setWorkerFilter] = useState<WorkerFilter | null>(null);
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

	// Showing archives is an explicit choice: the toggle, an Archive stage
	// filter, or an Exited status filter (issue #333). Otherwise the
	// visibility rule below keeps archived rows off the default view.
	const archivesVisible = showArchived || statusFilter === "exited" || stageFilter === "archive";

	const { groups, workerCounts } = useMemo(() => {
		const workerCounts: Record<WorkerFilter, number> = { working: 0, blocked: 0, idle: 0, unknown: 0, exited: 0 };
		const visible = workspaces.filter((project) => projectFilter === "all" || project.id === projectFilter);
		const groups = visible.map((project) => {
			let hiddenArchived = 0;
			const matches = project.sessions.filter((session) => {
				if (stageFilter !== "all" && (session.kanbanColumn ?? "building") !== stageFilter) return false;
				const bucket = activityBucket(session);
				const worker = session.kind !== "orchestrator" && !isArchivedRow(session);
				// Count before narrowing the list so switching filters keeps the same scope.
				if (worker) workerCounts[bucket] += 1;
				if (workerFilter !== null && (!worker || bucket !== workerFilter)) return false;
				if (statusFilter !== "all" && bucket !== statusFilter) return false;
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
		return {
			groups: workerFilter === null ? groups : groups.filter((group) => group.sessions.length > 0),
			workerCounts,
		};
	}, [workspaces, projectFilter, statusFilter, stageFilter, workerFilter, archivesVisible, stuckBySession, worktreesBySession]);
	const hiddenArchivedCount = groups.reduce((total, group) => total + group.hiddenArchived, 0);

	// Only rows the screen currently shows may join a batch: the selection is
	// intersected with the visible (filtered, non-terminated) session ids, so a
	// filter change or a termination silently drops the row instead of letting
	// Terminate reach a session the user can no longer see.
	const selectableIds = useMemo(
		() => groups.flatMap((group) => collapsedProjects.has(group.project.id)
			? []
			: group.sessions.filter((session) => !session.isTerminated).map((session) => session.id)),
		[groups, collapsedProjects],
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

	const filterSelect = (value: string, onChange: (next: string) => void, label: string, items: { value: string; label: string }[]) => (
		<Select value={value} onValueChange={onChange}>
			<SelectTrigger className="h-7 w-28 min-w-0 shrink gap-1 px-2 text-xs [&>span]:truncate" aria-label={label}>
				<SelectValue>{value === "all" ? label : items.find((item) => item.value === value)?.label}</SelectValue>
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
		const state = overviewLifecycle(session);
		return state === "blocked" || state === "waiting_input";
	}).length;
	const terminateSingle = terminateTargets.length === 1;

	return (
		<div className="flex min-h-0 flex-1 flex-col bg-background">
			{/* The screen's one scroll container, on the sidebar's own list pattern.
				The v2 rework (#330/#332) mounted a Radix ScrollArea without its
				Scrollbar part, which leaves the viewport overflow-y: hidden — the
				screen rendered fully but nothing could scroll (issue #347). The
				filter titlebar and each project band header stick inside it; the
				resource strip is an ordinary scrolling row. */}
			<main className="scrollbar-none min-h-0 flex-1 overflow-x-hidden overflow-y-auto overscroll-contain">
				<header className="overview-sticky-titlebar workspace-topbar-container center-panel-titlebar sticky top-0 z-20 flex h-toolbar items-center justify-between gap-3 border-b border-border-strong bg-background pr-2">
					<h1 className={showPageTitle ? "text-base font-semibold" : "sr-only"}>{t("overview.title")}</h1>
					<div className="flex min-w-0 flex-1 items-center justify-end gap-1">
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
							onClick={() => {
								setWorkerFilter(null);
								setShowArchived((current) => !current);
							}}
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
						{filterSelect(projectFilter, setProjectFilter, t("overview.filterProject"), [
							{ value: "all", label: t("overview.filterAll") },
							...workspaces.map((project) => ({ value: project.id, label: project.name })),
						])}
						{filterSelect(statusFilter, (next) => {
							setWorkerFilter(null);
							setStatusFilter(next as StatusFilter);
						}, t("overview.columnStatus"), [
							{ value: "all", label: t("overview.filterAll") },
							...WORKER_FILTERS.map(([value, key]) => ({ value, label: t(key) })),
						])}
						{filterSelect(stageFilter, (next) => setStageFilter(next as KanbanColumn | "all"), t("overview.columnStage"), [
							{ value: "all", label: t("overview.filterAll") },
							...STAGE_FILTERS.map((column) => ({ value: column, label: stageLabel(column) })),
						])}
					</div>
				</header>
				<OverviewResources />
				{!workspacesQuery.isLoading && !workspacesQuery.isError && workspaces.length > 0 && (
					<div role="group" aria-label={t("inspector.workers")} className="flex flex-wrap items-center gap-1 border-b border-border-strong px-4 py-1.5">
						<span className="mr-1 text-xs font-medium text-muted-foreground">{t("inspector.workers")}</span>
						{WORKER_FILTERS.map(([filter, key]) => (
							<Button
								key={filter}
								variant="ghost"
								size="sm"
								className={cn(
									"h-7 gap-1.5 px-2 text-xs text-muted-foreground aria-pressed:bg-interactive-hover aria-pressed:ring-1 aria-pressed:ring-border-strong",
									filter === "working" && "text-status-working",
									filter === "blocked" && workerCounts.blocked > 0 && "text-status-needs-you",
								)}
								aria-pressed={workerFilter === filter}
								onClick={() => {
									setStatusFilter("all");
									setWorkerFilter((current) => current === filter ? null : filter);
								}}
							>
								{t(key)}
								<span className="min-w-5 rounded bg-current/10 px-1 text-center font-mono font-semibold tabular-nums">
									{workerCounts[filter]}
								</span>
							</Button>
						))}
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
					) : workspaces.length === 0 ? (
						<p className="p-4 text-heading-sm text-muted-foreground">{t("overview.empty")}</p>
					) : (
						<div>
							{orphanTrees.length > 0 && (
								<div className="mb-2">
									<OverviewOrphans trees={orphanTrees} onKilled={refreshInventory} />
								</div>
							)}
							{groups.length === 0 && <p className="px-2 py-3 text-xs text-muted-foreground">{t("overview.projectEmpty")}</p>}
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
								{(overviewLifecycle(session) === "blocked" || overviewLifecycle(session) === "waiting_input") && (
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

// Keep delivery details on the PR link and worker activity visible in the row.
function SessionRow({
	session,
	selected,
	undelivered,
	worktree,
	onOpen,
	onSelect,
	onTerminate,
}: {
	session: WorkspaceSession;
	selected: boolean;
	undelivered: number;
	worktree: WorktreeUsage | undefined;
	onOpen: (session: WorkspaceSession) => void;
	onSelect: (id: string) => void;
	onTerminate: (session: WorkspaceSession) => void;
}) {
	const { t } = useTranslation();
	const state = overviewLifecycle(session);
	const lifecycle = state === "unknown"
		? { label: t("activity.unknown"), dotClassName: "bg-passive" }
		: sessionLifecycleStateView(state, translator(t));
	const running = state === "running";
	const activityLabel = state === "provisioning" ? t("overview.stageSpawning") : lifecycle.label;
	const prs = sessionPRDisplaySummaries(session);
	const open = prs.filter((pr) => pr.state === "open" || pr.state === "draft");
	const visiblePRs = open.length ? open : prs.slice(0, 1);
	const Marker = state === "unknown" ? CircleHelp
		: state === "blocked" ? ShieldQuestion : state === "waiting_input" ? MessageCircleQuestion : null;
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
			<span className="relative z-[1] inline-flex w-5 shrink-0 items-center justify-center" title={activityLabel}>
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
				) : Marker ? (
					<Marker aria-hidden="true" className={cn("size-4", state === "unknown" ? "text-muted-foreground" : "text-status-needs-you")} />
				) : (
					<span
						aria-hidden="true"
						className={cn("size-2 rounded-full", lifecycle.dotClassName)}
						data-session-status={session.status}
						data-session-marker="dot"
					/>
				)}
			</span>
			<button
				type="button"
				className={cn(
					"relative z-[1] h-8 min-w-0 truncate text-left text-sm focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring",
					running ? "font-medium text-foreground" : "text-muted-foreground group-hover/nav-row:text-foreground",
				)}
				title={session.title}
				onClick={() => onOpen(session)}
			>
				<span className="truncate">{session.title}</span>
			</button>
			{visiblePRs.map((pr) => {
				const Icon = pr.state === "merged" ? GitMerge : pr.state === "closed" ? GitPullRequestClosed
					: pr.state === "draft" ? GitPullRequestDraft : GitPullRequest;
				// Reviewing is a session fact. Never apply it to unrelated PRs in a stack.
				const reviewing = pr.state === "open" && open.length === 1 && session.displayStatus === "Reviewing";
				const review = pr.state === "open" || pr.state === "draft"
					? REVIEW_ICONS[reviewing ? "reviewing" : pr.review.decision] : undefined;
				const label = [
					`#${pr.number}`,
					pr.state === "open" && open.length === 1 && session.kanbanColumn && getKanbanColumnView(session.kanbanColumn, translator(t)).label,
					review && t(review.label),
					overviewMergeGate(pr, !reviewing && open.length === 1 && session.kanbanColumn === "ready", t),
					pr.ci.state === "failing" && t("overview.gateCi"),
				].filter(Boolean).join(" · ");
				return (
					<Tooltip key={pr.url}>
						<TooltipTrigger asChild>
							<span className="relative z-[1] inline-flex shrink-0">
								<ProductExternalLink
									href={pr.url}
									ariaLabel={`${t("overview.openPR")} ${label}`}
									stopPropagation
									className={cn(
										"flex h-6 items-center gap-1 rounded-md border px-1.5 hover:brightness-125 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring",
										pr.state === "open" && "border-emerald-500/30 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300",
										pr.state === "draft" && "border-dashed border-border-strong bg-surface text-muted-foreground",
										pr.state === "merged" && "border-violet-500/30 bg-violet-500/10 text-violet-700 dark:text-violet-300",
										pr.state === "closed" && "border-rose-500/30 bg-rose-500/10 text-rose-700 dark:text-rose-300",
									)}
								>
									<Icon aria-hidden="true" className="size-4" strokeWidth={2.2} />
									{review && <review.Icon aria-hidden="true" className={cn("size-4", review.color)} />}
									{pr.state === "open" && pr.ci.state === "failing" && <CircleX className="size-3.5 text-error" aria-hidden="true" />}
								</ProductExternalLink>
							</span>
						</TooltipTrigger>
						<TooltipContent side="right" sideOffset={6}>{label}</TooltipContent>
					</Tooltip>
				);
			})}
			<span aria-hidden="true" className="flex-1" />
			{undelivered > 0 && (
				<span className="relative z-[1] shrink-0">
					<BadgeCount count={undelivered} label={t("overview.undeliveredCount", { count: undelivered })} />
				</span>
			)}
			<span
				className={cn(
					"relative z-[1] w-36 shrink-0 truncate text-xs text-muted-foreground",
					running && "font-medium text-status-working",
					(state === "waiting_input" || state === "blocked") && "text-status-needs-you",
				)}
				title={activityLabel}
			>
				{activityLabel}
			</span>
			<span className="relative z-[1] w-16 shrink-0 text-right">
				{worktree && (
					<span className="font-mono text-xs tabular-nums text-muted-foreground" title={worktree.path}>
						{formatBytes(worktree.bytes)}
					</span>
				)}
			</span>
			<span className="relative z-[1] w-10 shrink-0 text-right font-sans text-micro tabular-nums text-passive">
				{lastTouchAt ? <time dateTime={lastTouchAt} title={t("shell.lastMessageAt", { time: formatTimeCompact(lastTouchAt) })}>{formatTimeTerse(lastTouchAt)}</time> : null}
			</span>
			<span className="relative z-[1] ml-1 flex w-6 shrink-0 items-center">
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
