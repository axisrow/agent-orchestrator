import { realpathSync, statSync } from "node:fs";
import path from "node:path";

// Defined by vite.main.config from the same build-only switch as Forge.
// Ordinary/dev builds and unit tests without the define remain non-preview.
declare const __AO_QA_PREVIEW__: boolean;
export function isQaPreviewBuild(): boolean {
	return typeof __AO_QA_PREVIEW__ !== "undefined" && __AO_QA_PREVIEW__ === true;
}

export const QA_PREVIEW_PORT = 17947;
export const QA_PREVIEW_PROFILE = "superao-qa-preview";
export const QA_PREVIEW_CLOUD_DISABLED = "AO Cloud authentication is disabled in this local QA Preview.";

// A Preview launch is deliberately not a normal Finder launch. The account's
// real HOME is not isolated by naming an AO_DATA_DIR: some Electron/native
// resources and logs still resolve through HOME. Require the caller to supply
// an existing isolated HOME outside the account's normal home directory.
export function qaPreviewHomeIsolated(
	effectiveHome: string,
	accountHome: string,
	explicitHome: string | undefined,
): boolean {
	if (!explicitHome || !path.isAbsolute(explicitHome)) return false;
	try {
		const isolated = realpathSync(explicitHome);
		const actual = realpathSync(accountHome);
		const outside = (relative: string) => relative === ".." || relative.startsWith(`..${path.sep}`) || path.isAbsolute(relative);
		return statSync(isolated).isDirectory()
			&& realpathSync(effectiveHome) === isolated
			&& outside(path.relative(actual, isolated))
			&& outside(path.relative(isolated, actual));
	} catch {
		return false;
	}
}
