// Refuse to package under node versions that silently break electron-forge:
// brew node 26 exits 0 with an empty out/ (the truncation only surfaces later
// at the ditto step — rebuild 2026-10-25). Wired as the first command of the
// "prepackage" npm script, so every entry path into `npm run package`
// (rebuild-ao.sh, a manual run, anything future) fails loudly here.
// Base allowlist: the majors proven to package (20/22 LTS and 24, CI's
// setup-node). One prospective exact candidate below is source-bound to a
// single node/platform/arch tuple for the #722 QA run; it is NOT proven
// support — the full standard npm package/make on a clean head must pass
// end-to-end before the PR can merge, otherwise this candidate line reverts.
import { pathToFileURL } from "node:url";

const BASE_MAJORS = new Set([20, 22, 24]);

export function checkPackageNode(
	nodeVersion,
	platform = process.platform,
	arch = process.arch,
) {
	const major = Number(String(nodeVersion).split(".")[0]);
	if (BASE_MAJORS.has(major)) return null;
	if (nodeVersion === "26.15.0" && platform === "darwin" && arch === "arm64") {
		return null;
	}
	return (
		`!! node ${nodeVersion} on ${platform}/${arch} is not supported for packaging — ` +
		"this node major silently broke electron-forge package before the " +
		"extract-zip pin (exit 0, empty out/), and only the exact prospective " +
		"candidate node 26.15.0 on darwin/arm64 may attempt the full QA run. " +
		"Package under a proven major via nvm (v20/v22/v24) or rebuild-ao.sh."
	);
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
	const message = checkPackageNode(process.versions.node, process.platform, process.arch);
	if (message) {
		console.error(message);
		process.exit(1);
	}
}
