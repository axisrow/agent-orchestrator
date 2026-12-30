import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import path from "node:path";
import { test } from "node:test";
import { promisify } from "node:util";
import { checkPackageNode } from "./check-package-node.mjs";

test("keeps the proven majors allowlisted without any receipt", () => {
	for (const version of ["20.19.4", "22.24.0", "24.22.2"]) {
		assert.equal(checkPackageNode(version, {}), null);
		assert.equal(checkPackageNode(version, undefined), null);
	}
});

test("mediates a non-allowlisted major only on an exact-version receipt", () => {
	const receipt = {
		versions: { "26.15.0": { head: "a".repeat(40), artifact: "verify-mac-artifact: ok" } },
	};
	assert.equal(checkPackageNode("26.15.0", receipt), null);
	assert.match(checkPackageNode("26.16.0", receipt) ?? "", /mediated/);
	assert.match(checkPackageNode("26.15.0", {}) ?? "", /mediated/);
	assert.match(checkPackageNode("27.3.1", receipt) ?? "", /mediated/);
});

test("rejects malformed receipts instead of trusting them", () => {
	assert.match(
		checkPackageNode("26.15.0", { versions: { "26.15.0": { head: "short", artifact: "x" } } }) ?? "",
		/malformed/,
	);
	assert.match(
		checkPackageNode("26.15.0", { versions: { "26.15.0": { head: "a".repeat(40) } } }) ?? "",
		/malformed/,
	);
});

test("the CLI still fails loudly on this machine's unmediated node", async () => {
	const currentMajor = Number(process.versions.node.split(".")[0]);
	if ([20, 22, 24].includes(currentMajor)) return;
	await assert.rejects(
		promisify(execFile)(process.execPath, [path.join(import.meta.dirname, "check-package-node.mjs")]),
		(error) => error.code === 1 && /mediated/.test(String(error.stderr)),
	);
});
