// Refuse to package under node versions that silently break electron-forge:
// brew node 26 exits 0 with an empty out/ (the truncation only surfaces later
// at the ditto step — rebuild 2026-10-25). Wired as the first command of the
// "prepackage" npm script, so every entry path into `npm run package`
// (rebuild-ao.sh, a manual run, anything future) fails loudly here.
// Base allowlist: the majors proven to package (20/22 LTS and 24, CI's
// setup-node). A non-allowlisted major is mediated, not open: it may package
// only when scripts/packaged-on-node.json carries a receipt for THIS EXACT
// node build, produced by a full QA package run whose integrity gates passed
// — so unsupported versions keep failing loudly and support never outruns
// evidence. The first such run goes through electron-forge directly (the npm
// hook stays shut until the receipt lands).
import { readFileSync } from "node:fs";
import path from "node:path";
import { pathToFileURL } from "node:url";

const BASE_MAJORS = new Set([20, 22, 24]);
const RECEIPT_FILE = path.join(import.meta.dirname, "packaged-on-node.json");

export function checkPackageNode(nodeVersion, receipt = loadReceipt()) {
	const major = Number(String(nodeVersion).split(".")[0]);
	if (BASE_MAJORS.has(major)) return null;
	const entry = receipt?.versions?.[nodeVersion];
	if (
		entry &&
		/^[0-9a-f]{40}$/.test(String(entry.head)) &&
		typeof entry.artifact === "string" &&
		entry.artifact.length > 0
	) {
		return null;
	}
	return (
		`!! node ${nodeVersion} is not supported for packaging by default — ` +
		"this node major silently broke electron-forge package before the " +
		"extract-zip pin (exit 0, empty out/). " +
		(entry
			? `The receipt for ${nodeVersion} in scripts/packaged-on-node.json is malformed: it needs a 40-hex "head" and a non-empty "artifact".`
			: `Packaging under ${nodeVersion} is mediated: only a full QA package run with green integrity gates may record a receipt for this exact node build in scripts/packaged-on-node.json as versions:{"${nodeVersion}":{head:"<40-hex>",artifact:"<receipt>"}}. Until then, package under a proven major via nvm or rebuild-ao.sh.`)
	);
}

function loadReceipt() {
	try {
		return JSON.parse(readFileSync(RECEIPT_FILE, "utf8"));
	} catch {
		return {};
	}
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
	const message = checkPackageNode(process.versions.node);
	if (message) {
		console.error(message);
		process.exit(1);
	}
}
