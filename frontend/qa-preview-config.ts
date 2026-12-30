// Build-only switch shared by Forge and Vite. Unlike a runtime environment
// toggle, this changes bundle identity and the compiled main process together.
export const QA_PREVIEW_NAME = "SuperAO QA Preview";
export const QA_PREVIEW_BUNDLE_ID = "dev.agent-orchestrator.qa-preview";

export function qaPreviewRequested(env: Record<string, string | undefined>): boolean {
	return env.AO_QA_PREVIEW === "1";
}
