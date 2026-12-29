import { existsSync } from "node:fs";
import { mkdir, mkdtemp, readdir, readFile, rm, stat, writeFile } from "node:fs/promises";
import { createRequire } from "node:module";
import os from "node:os";
import path from "node:path";
import zlib from "node:zlib";
import { describe, expect, it } from "vitest";

const repositoryRoot = path.resolve(import.meta.dirname, "..");
const releaseMutationPatterns = [
  /gh release (?:create|delete|edit|publish|upload)\b/,
  /gh api(?=[^\n]*(?:releases|git\/refs\/tags))(?=[^\n]*(?:(?:--method|-X)\s+(?:DELETE|PATCH|POST|PUT)))[^\n]*/,
  /curl(?=[^\n]*(?:releases|git\/refs\/tags))(?=[^\n]*(?:(?:--request|-X)\s*(?:DELETE|PATCH|POST|PUT)))[^\n]*/,
  /github\.rest\.repos\.(?:createRelease|deleteRelease|updateRelease|uploadReleaseAsset)\b/,
  /uses:\s*(?:actions\/create-release|ncipollo\/release-action|softprops\/action-gh-release)@/,
  /git tag\b(?![^\n]*(?:--list\b|-l\b|--contains\b|--no-contains\b|--points-at\b|--merged\b|--no-merged\b|--sort\b|--column\b|--ignore-case\b|--verify\b|-v\b|-n\d*\b))[^\n]*\S/,
  /git push\b[^\n]*(?:--tags\b|--follow-tags\b|refs\/tags\/|\btag\s+\S+|\bv?\d+\.\d+\.\d+(?:[-+][^\s]+)?\b)/,
  /electron-forge publish/,
  /npm run publish/,
];

type WorkflowSource = { name: string; contents: string };

function findReleaseMutationViolations(workflows: WorkflowSource[]) {
  return workflows.flatMap(({ name, contents }) => {
    const logicalCommands = contents.replace(/\\\r?\n[ \t]*/g, " ");
    const violations = releaseMutationPatterns
      .filter((pattern) => pattern.test(logicalCommands))
      .map((pattern) => `${name}: ${pattern.source}`);

    if (
      /contents:\s*write/.test(contents) &&
      /(?:\brelease\b|git\/refs\/tags)/i.test(contents)
    ) {
      violations.push(`${name}: write-enabled release workflow`);
    }

    return violations;
  });
}

// The Node 26 packaging bug (electron/forge#4277) is extract-zip@2 -> yauzl@2
// stopping partway through the Electron zip while forge still exits 0 with an
// empty out/. The package.json override swaps in Electron's own extractor; the
// tests below keep that pin from silently regenerating away.
const EXTRACTOR_OVERRIDE = "npm:@electron-internal/extract-zip@1.0.5";

function buildStoredZip(entries: Record<string, string>): Buffer {
  const name = (text: string) => Buffer.from(text, "utf8");
  const parts: Buffer[] = [];
  const central: Buffer[] = [];
  let offset = 0;
  for (const [entryName, contents] of Object.entries(entries)) {
    const data = Buffer.from(contents, "utf8");
    const header = name(entryName);
    const crc = zlib.crc32(data);
    const local = Buffer.alloc(30 + header.length);
    local.writeUInt32LE(0x04034b50, 0);
    local.writeUInt16LE(20, 4);
    local.writeUInt16LE(24576, 10);
    local.writeUInt16LE(23937, 12);
    local.writeUInt32LE(crc, 14);
    local.writeUInt32LE(data.length, 18);
    local.writeUInt32LE(data.length, 22);
    local.writeUInt16LE(header.length, 26);
    header.copy(local, 30);
    parts.push(local, data);
    const centralEntry = Buffer.alloc(46 + header.length);
    centralEntry.writeUInt32LE(0x02014b50, 0);
    centralEntry.writeUInt16LE(20, 4);
    centralEntry.writeUInt16LE(20, 6);
    centralEntry.writeUInt16LE(24576, 12);
    centralEntry.writeUInt16LE(23937, 14);
    centralEntry.writeUInt32LE(crc, 16);
    centralEntry.writeUInt32LE(data.length, 20);
    centralEntry.writeUInt32LE(data.length, 24);
    centralEntry.writeUInt16LE(header.length, 28);
    centralEntry.writeUInt32LE(offset, 42);
    header.copy(centralEntry, 46);
    central.push(centralEntry);
    offset += local.length + data.length;
  }
  const directory = Buffer.concat(central);
  const end = Buffer.alloc(22);
  end.writeUInt32LE(0x06054b50, 0);
  end.writeUInt16LE(central.length, 8);
  end.writeUInt16LE(central.length, 10);
  end.writeUInt32LE(directory.length, 12);
  end.writeUInt32LE(offset, 16);
  return Buffer.concat([...parts, directory, end]);
}

describe("desktop release workflows", () => {
  const workflowsDirectory = path.join(repositoryRoot, ".github", "workflows");
  const artifactBuilder = path.join(workflowsDirectory, "build-artifacts.yml");

  async function readWorkflows() {
    const names = (await readdir(workflowsDirectory)).filter((name) =>
      /\.ya?ml$/.test(name),
    );
    return Promise.all(
      names.map(async (name) => ({
        name,
        contents: await readFile(path.join(workflowsDirectory, name), "utf8"),
      })),
    );
  }

  it("removes obsolete public release mutation workflows", async () => {
    for (const name of [
      "frontend-release.yml",
      "feature-release-cleanup.yml",
    ]) {
      await expect(
        stat(path.join(workflowsDirectory, name)),
      ).rejects.toMatchObject({ code: "ENOENT" });
    }
  });

  it("prevents a public desktop tag publisher from returning", async () => {
    const workflows = await readWorkflows();

    expect(workflows.map(({ contents }) => contents).join("\n")).not.toContain(
      "desktop-v*",
    );
  });

  it("prevents public workflows from mutating releases or release tags", async () => {
    const workflows = await readWorkflows();

    expect(findReleaseMutationViolations(workflows)).toEqual([]);
  });

  it("recognizes multiline mutations without rejecting allowed workflows", () => {
    const forbidden = [
      {
        name: "multiline-gh-api.yml",
        contents: String.raw`gh api \
          --method DELETE \
          repos/o/r/releases/123`,
      },
      {
        name: "multiline-curl.yml",
        contents: String.raw`curl \
          -X POST \
          https://api.github.com/repos/o/r/releases`,
      },
      {
        name: "write-enabled-release.yml",
        contents: "name: Release publisher\npermissions:\n  contents: write\n",
      },
      {
        name: "direct-tag-publisher.yml",
        contents:
          "permissions: { contents: write }\nrun: git tag v1.2.3 && git push origin v1.2.3\n",
      },
      {
        name: "tag-ref-publisher.yml",
        contents:
          "permissions: { contents: write }\nrun: git push origin HEAD:refs/tags/v1.2.3\n",
      },
      {
        name: "annotated-tag-publisher.yml",
        contents:
          'permissions: { contents: write }\nrun: git tag -m "release" v1.2.3 && git push origin --follow-tags\n',
      },
      {
        name: "combined-annotated-tag-publisher.yml",
        contents:
          'permissions: { contents: write }\nrun: git tag -am "release" v1.2.3 && git push origin --follow-tags\n',
      },
      {
        name: "flow-write-release.yml",
        contents: "name: Release publisher\npermissions: { contents: write }\n",
      },
    ];
    const allowed = [
      {
        name: "release-monitor.yml",
        contents: String.raw`permissions:
  contents: read
run: |
  gh api \
    repos/o/r/releases/latest
  curl \
    -X GET \
    https://api.github.com/repos/o/r/releases/latest
  gh release view v1.2.3`,
      },
      {
        name: "unrelated-write.yml",
        contents:
          "name: Label issue\npermissions:\n  contents: write\nrun: gh api -X POST repos/o/r/issues/1/labels\n",
      },
      {
        name: "unrelated-git-push.yml",
        contents:
          "permissions: { contents: write }\nrun: |\n  git tag --list\n  git push origin HEAD:automation-results\n",
      },
    ];

    for (const workflow of forbidden) {
      expect(findReleaseMutationViolations([workflow])).not.toEqual([]);
    }
    expect(findReleaseMutationViolations(allowed)).toEqual([]);
  });

  it("keeps the conductor artifact builder dispatchable and read-only", async () => {
    const contents = await readFile(artifactBuilder, "utf8");

    expect(contents).toContain("workflow_dispatch:");
    expect(contents).toMatch(/permissions:\s*\n\s*contents:\s*read/);
    expect(contents).not.toContain("contents: write");
    expect(contents).not.toContain("${{ secrets.");
    expect(contents).not.toMatch(
      /(?:gh release|electron-forge publish|npm run publish)/,
    );
  });

  it("requires the WorkOS client ID for unsigned artifacts", async () => {
    const contents = await readFile(artifactBuilder, "utf8");

    expect(contents).toContain(
      "VITE_WORKOS_CLIENT_ID: ${{ vars.VITE_WORKOS_CLIENT_ID }}",
    );
    expect(contents).toContain(
      "Repository variable VITE_WORKOS_CLIENT_ID is required",
    );
  });

  it("keeps every locked extract-zip on the Electron-internal extractor", async () => {
    const manifest = JSON.parse(
      await readFile(path.join(repositoryRoot, "frontend", "package.json"), "utf8"),
    ) as { overrides: Record<string, string> };
    const lock = JSON.parse(
      await readFile(path.join(repositoryRoot, "frontend", "package-lock.json"), "utf8"),
    ) as { packages: Record<string, { version?: string; resolved?: string }> };

    expect(manifest.overrides["extract-zip"]).toBe(EXTRACTOR_OVERRIDE);

    const entries = Object.entries(lock.packages).filter(
      ([name]) => name === "node_modules/extract-zip" || name.endsWith("/node_modules/extract-zip"),
    );
    expect(entries.length).toBeGreaterThan(0);
    for (const [name, entry] of entries) {
      expect(entry.version, name).toBe("1.0.5");
      expect(entry.resolved, name).toMatch(/@electron-internal\/extract-zip\/-\/extract-zip-1\.0\.5\.tgz$/);
    }
  });

  it("extracts every zip entry with the extractor the packager resolves (exit-0 canary)", async (ctx) => {
    type Extractor = (zipPath: string, options: { dir: string }) => Promise<void>;
    const frontendNodeModules = path.join(repositoryRoot, "frontend", "node_modules");
    if (!existsSync(frontendNodeModules)) {
      // Fresh checkouts without frontend node_modules cannot run the canary.
      ctx.skip();
      return;
    }
    // Resolved through the packager's own node_modules slot; a missing slot
    // must fail loudly here, not skip.
    const require = createRequire(
      path.join(frontendNodeModules, "@electron", "packager", "package.json"),
    );
    // The extractor is ESM-only; the packager reaches it through .default.
    const mod: { default?: Extractor } = require("extract-zip");
    const extractZip = mod.default ?? (mod as unknown as Extractor);

    const entries = Object.fromEntries(
      Array.from({ length: 16 }, (_, index) => [
        `pkg/dir-${index % 4}/entry-${index}.txt`,
        `payload ${index}\n`.repeat(index + 1),
      ]),
    );
    const workdir = await mkdtemp(path.join(os.tmpdir(), "ao-extract-zip-canary-"));
    try {
      const zipPath = path.join(workdir, "fixture.zip");
      await writeFile(zipPath, buildStoredZip(entries));
      const out = path.join(workdir, "out");
      await mkdir(out, { recursive: true });
      await extractZip(zipPath, { dir: out });
      for (const [name, contents] of Object.entries(entries)) {
        expect(await readFile(path.join(out, name), "utf8"), name).toBe(contents);
      }
    } finally {
      await rm(workdir, { recursive: true, force: true });
    }
  });
});
