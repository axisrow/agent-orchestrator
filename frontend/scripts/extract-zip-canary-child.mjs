import { createHash } from "node:crypto";
import { mkdirSync, readFileSync } from "node:fs";
import { createRequire } from "node:module";
import path from "node:path";

const [zipPath, outDir, manifestPath] = process.argv.slice(2);
const packagerRequire = createRequire(
	path.join(import.meta.dirname, "..", "node_modules", "@electron", "packager", "package.json"),
);
const extractorModule = packagerRequire("extract-zip");
const extractZip = extractorModule.default ?? extractorModule;
const manifest = JSON.parse(readFileSync(manifestPath, "utf8"));
mkdirSync(outDir, { recursive: true });
await extractZip(zipPath, { dir: outDir });
for (const [name, expected] of Object.entries(manifest)) {
	const data = readFileSync(path.join(outDir, name));
	const digest = createHash("sha256").update(data).digest("hex");
	if (data.length !== expected.size || digest !== expected.sha256) {
		console.error(`extract canary: entry ${name} mismatch (${data.length} bytes, sha256 ${digest})`);
		process.exit(1);
	}
}
console.log(`EXTRACT_CANARY_OK ${Object.keys(manifest).length}`);
