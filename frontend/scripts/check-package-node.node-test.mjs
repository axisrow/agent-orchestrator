import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import path from "node:path";
import { test } from "node:test";
import { promisify } from "node:util";
import { checkPackageNode } from "./check-package-node.mjs";

test("keeps the proven majors allowlisted on every platform", () => {
	for (const version of ["20.19.4", "22.24.0", "24.22.2"]) {
		assert.equal(checkPackageNode(version, "darwin", "arm64"), null);
		assert.equal(checkPackageNode(version, "linux", "x64"), null);
		assert.equal(checkPackageNode(version), null);
	}
});

test("accepts only the exact prospective tuple", () => {
	assert.equal(checkPackageNode("26.15.0", "darwin", "arm64"), null);
});

test("rejects other versions, platforms and architectures", () => {
	for (const [version, platform, arch] of [
		["26.16.0", "darwin", "arm64"],
		["27.3.1", "darwin", "arm64"],
		["25.9.0", "darwin", "arm64"],
		["26.15.0", "linux", "arm64"],
		["26.15.0", "linux", "x64"],
		["26.15.0", "darwin", "x64"],
		["26.15.0", "win32", "x64"],
	]) {
		const message = checkPackageNode(version, platform, arch);
		assert.match(message ?? "", new RegExp(`${version} on ${platform}/${arch}`));
	}
});

test("rejects invalid and unset versions", () => {
	assert.match(checkPackageNode("abc", "darwin", "arm64") ?? "", /not supported/);
	assert.match(checkPackageNode(undefined, "darwin", "arm64") ?? "", /not supported/);
	assert.match(checkPackageNode("", "darwin", "arm64") ?? "", /not supported/);
});

test("the CLI reflects the guard for this machine's runtime", async () => {
	const result = await promisify(execFile)(process.execPath, [
		path.join(import.meta.dirname, "check-package-node.mjs"),
	]);
	assert.equal(result.stdout, "");
	assert.equal(
		checkPackageNode(process.versions.node, process.platform, process.arch),
		null,
	);
});
