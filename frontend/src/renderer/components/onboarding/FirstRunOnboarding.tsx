// Port of Untrivial-ai/agent-orchestrator 01103a6d FirstRunOnboarding.
// Keep page resume, navigation, progress, StepSplit and its action slots.
// The fork owns tool checks and project creation. No cloud or telemetry funnel.
import { ArrowLeft, Monitor } from "lucide-react";
import { createContext, useContext, useEffect, useState, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { useTranslation } from "react-i18next";
import { useSystemRequirementsGate } from "../../hooks/useSystemRequirementsGate";
import { aoBridge } from "../../lib/bridge";
import { cn } from "../../lib/utils";
import { useUiStore } from "../../stores/ui-store";
import { SystemRequirementsChecklist } from "../SystemRequirementsChecklist";
import { Button, type ButtonProps } from "../ui/button";
import { Dialog, DialogContent, DialogTitle } from "../ui/dialog";

const STEPS = ["host", "tools", "project"] as const;
type Step = (typeof STEPS)[number];
const STEP_STORAGE_KEY = "superao.firstRun.page";

function readStoredStep(): Step | "done" | null {
	try {
		const stored = window.localStorage.getItem(STEP_STORAGE_KEY);
		if (stored === "done" || STEPS.includes(stored as Step)) return stored as Step | "done";
	} catch {
		// Resuming is a convenience; the flow still works without storage.
	}
	return null;
}

function storeStep(step: Step | "done") {
	try {
		window.localStorage.setItem(STEP_STORAGE_KEY, step);
	} catch {
		// The desktop launch marker still protects subsequent launches.
	}
}

export function shouldShowOnboarding() {
	if (!aoBridge.launch?.superAO) return false;
	const stored = readStoredStep();
	return stored === null ? Boolean(aoBridge.launch.firstRun) : stored !== "done";
}

export function FirstRunOnboarding({ onFinish, onProject }: {
	onFinish: () => void;
	onProject: () => void;
}) {
	const { t } = useTranslation();
	const [step, setStepState] = useState<Step>(() => {
		const stored = readStoredStep();
		return stored && stored !== "done" ? stored : STEPS[0];
	});
	useEffect(() => storeStep(step), [step]);
	const index = STEPS.indexOf(step);
	const [showRemote, setShowRemote] = useState(false);
	const developerMode = useUiStore((state) => state.developerMode);
	const { query, requirements, ready, blocked, probeFailed } = useSystemRequirementsGate();
	const finish = () => {
		storeStep("done");
		onFinish();
	};
	const onBack = index > 0 ? () => setStepState(STEPS[index - 1]) : undefined;
	const goNext = () => setStepState(STEPS[index + 1]);

	return (
		<BackContext.Provider value={onBack}>
			<Dialog open onOpenChange={(open) => { if (!open) finish(); }}>
				<DialogContent showCloseButton={false} aria-describedby={undefined} className="max-h-[90vh] gap-0 overflow-hidden p-0" data-testid="first-run-onboarding">
					<div className="flex items-center justify-between px-8 pt-6">
						<span className="text-sm font-semibold">SuperAO</span>
						<Progress index={index} />
						<Button variant="ghost" size="sm" onClick={finish}>{t("migration.skip")}</Button>
					</div>
					{step === "host" && (
						<StepSplit title={t("superSetup.host")} body={t("superSetup.localBody")}>
							{showRemote && (
								<p role="status" className="mt-4 text-sm">
									{!developerMode && t("superSetup.remoteHint")} {t("remote.signInDescription")}
								</p>
							)}
							<StepAction>
								{showRemote ? (
									<Button variant="ghost" onClick={() => {
										finish();
										useUiStore.getState().openGlobalSettings(developerMode ? "remoteHosts" : "general");
									}}>{developerMode ? t("settings.remoteHosts") : t("shell.settings")}</Button>
								) : (
									<Button variant="ghost" onClick={() => setShowRemote(true)}>{t("settings.remoteHosts")}</Button>
								)}
								<NextButton onClick={goNext}><Monitor />{t("superSetup.local")}</NextButton>
							</StepAction>
						</StepSplit>
					)}
					{step === "tools" && (
						<StepSplit title={t("superSetup.tools")}>
							{requirements.length > 0
								? <SystemRequirementsChecklist requirements={requirements} ready={ready && requirements.every((item) => item.satisfied)} />
								: <p role="status">{probeFailed || !query.isFetching ? t("superSetup.unavailable") : t("startup.checkingSetup")}</p>}
							<StepAction>
								<Button variant="ghost" disabled={query.isFetching} onClick={() => void query.refetch()}>{t("startup.checkAgain")}</Button>
								<NextButton onClick={goNext}>{t("createProject.cloneContinue")}</NextButton>
							</StepAction>
						</StepSplit>
					)}
					{step === "project" && (
						<StepSplit title={t("superSetup.project")} body={t("superSetup.projectBody")}>
							<StepAction>
								<NextButton onClick={() => {
									finish();
									if (!blocked) onProject();
								}}>{blocked ? t("superSetup.fix") : t("createProject.openLocal")}</NextButton>
							</StepAction>
						</StepSplit>
					)}
				</DialogContent>
			</Dialog>
		</BackContext.Provider>
	);
}

/** Quiet progress: one short segment per page and "Step 2 of 3". */
function Progress({ index }: { index: number }) {
	const { t } = useTranslation();
	return (
		<div className="flex items-center gap-3">
			<div aria-hidden="true" className="flex items-center gap-1">
				{STEPS.map((step, i) => (
					<span
						key={step}
						className={cn(
							"h-1 w-6 rounded-full transition-colors duration-normal",
							i <= index ? "bg-foreground" : "bg-muted",
						)}
					/>
				))}
			</div>
			<span className="sr-only">{t("superSetup.stepOf", { current: index + 1, total: STEPS.length })}</span>
		</div>
	);
}

const ActionSlotContext = createContext<HTMLDivElement | null>(null);
/** Portals the step's own actions into the action row under its copy, so they
 * lead the row wherever they're declared among the step's children. */
function StepAction({ children }: { children: ReactNode }) {
	const slot = useContext(ActionSlotContext);
	if (!slot) return null;
	return createPortal(children, slot);
}

/** Back, owned by the flow but drawn in each step's action row. */
const BackContext = createContext<(() => void) | undefined>(undefined);

/** The step's actions, one row just under its content, in the shared Button
 * sizes: Back at the start, the step's own at the end (a way past the step,
 * then its primary last). On a step taller than the window they stay put
 * below the content, which scrolls and fades out above them (StepSplit). */
function StepActions({ setSlot }: { setSlot: (slot: HTMLDivElement | null) => void }) {
	const { t } = useTranslation();
	const onBack = useContext(BackContext);
	return (
		<div className="flex shrink-0 flex-wrap items-center gap-2 pb-6 pt-5" data-testid="first-run-actions">
			{onBack ? (
				<Button type="button" variant="ghost" className="-ms-2" onClick={onBack}>
					<ArrowLeft aria-hidden="true" />
					{t("createProject.back")}
				</Button>
			) : null}
			<div ref={setSlot} className="ms-auto flex flex-wrap items-center justify-end gap-2" />
		</div>
	);
}

/** A step's primary action: the shared primary Button. While it waits it is
 * only disabled, without a spinner. */
function NextButton({ children, ...props }: Omit<ButtonProps, "variant">) {
	return (
		<Button type="button" variant="primary" data-onboarding-primary="" {...props}>
			{children}
		</Button>
	);
}

/** Keep actions reachable while the checklist scrolls. */
function StepSplit({ title, body, children }: {
	title: string;
	body?: ReactNode;
	children: ReactNode;
}) {
	const [actionSlot, setActionSlot] = useState<HTMLDivElement | null>(null);
	return (
		<div className="flex min-h-0 w-full flex-col overflow-hidden bg-background px-8 pt-8">
			<div className="my-auto flex min-h-0 w-full max-w-md flex-col">
				<div className="-mx-1 flex min-h-0 flex-col overflow-y-auto px-1 pb-3">
					<DialogTitle className="text-balance text-2xl font-semibold leading-tight tracking-tight text-foreground">{title}</DialogTitle>
					{body ? <p className="max-w-sm pt-3 text-pretty text-sm leading-relaxed text-muted-foreground">{body}</p> : null}
					<ActionSlotContext.Provider value={actionSlot}>
						{children}
					</ActionSlotContext.Provider>
				</div>
				<StepActions setSlot={setActionSlot} />
			</div>
		</div>
	);
}
