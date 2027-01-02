// Adapted from OrchestratorInc/agent-orchestrator #10712, Apache-2.0 (see LICENSE)
// 5044cd68bf7f5890ac5ba0224766acff257b93f0. Modified for fork-only shadow reports.
import { execFileSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, posix } from 'node:path';

export const GO_MODULE = 'github.com/aoagents/agent-orchestrator/backend';
const sha = /^[a-f0-9]{40}$/;
const local = path => path === GO_MODULE || path.startsWith(GO_MODULE + '/');
const packageOf = path => posix.dirname(path).replace(/^backend/, GO_MODULE);
const assert = condition => { if (!condition) throw new Error('incomplete evidence'); };

// Parse only the package/import header. Reject unsupported forms instead of
// guessing where the next import begins. Include files for all build tags.
export function extractModuleImports(src) {
  const imports = new Set();
  let i = 0;
  function take(pattern) {
    pattern.lastIndex = i;
    const token = pattern.exec(src);
    if (token) i = pattern.lastIndex;
    return token?.[0];
  }
  function skip() {
    while (take(/\s+|\/\/[^\n]*|\/\*[\s\S]*?\*\//y)) { /* trivia */ }
    assert(!src.startsWith('/*', i));
  }
  function separator() {
    const start = i;
    skip();
    assert(take(/;/y) || src.slice(start, i).includes('\n') || i === src.length);
    skip();
  }
  function spec() {
    take(/[a-zA-Z_]\w*|\./y);
    skip();
    const literal = take(/"[^"\\\s]+"|\x60[^\x60\\\s]+\x60/y);
    assert(literal);
    const path = literal.slice(1, -1);
    if (local(path)) imports.add(path);
  }
  skip();
  assert(take(/package\b/y));
  skip();
  assert(take(/[a-zA-Z_]\w*/y));
  separator();
  while (take(/import\b/y)) {
    skip();
    if (take(/\(/y)) {
      skip();
      while (!take(/\)/y)) {
        spec();
        const end = i;
        skip();
        if (take(/\)/y)) break;
        i = end;
        separator();
      }
    } else spec();
    separator();
  }
  assert(i === src.length || take(/(?:func|var|type|const)\b/y));
  return imports;
}

export function buildGoGraph(files) {
  const packages = new Set();
  const revProd = new Map();
  const revTest = new Map();
  const addRev = (map, dep, importer) => {
    let set = map.get(dep);
    if (!set) {
      set = new Set();
      map.set(dep, set);
    }
    set.add(importer);
  };
  for (const [path, src] of files) {
    const pkg = packageOf(path);
    packages.add(pkg);
    const rev = path.endsWith('_test.go') ? revTest : revProd;
    for (const imp of extractModuleImports(src)) {
      if (imp !== pkg) addRev(rev, imp, pkg);
    }
  }
  assert(packages.size);
  for (const dep of [...revProd.keys(), ...revTest.keys()]) assert(packages.has(dep));

  // Subprocess builds bypass the import graph.
  for (const consumer of ['e2e', 'internal/cli']) {
    const pkg = GO_MODULE + '/' + consumer;
    if (packages.has(pkg) && packages.has(GO_MODULE + '/cmd/ao')) addRev(revTest, GO_MODULE + '/cmd/ao', pkg);
  }
  return { packages, revProd, revTest };
}

export function parseDiff(raw) {
  const fields = raw.split('\0');
  assert(fields.pop() === '' && fields.length);
  const changes = [];
  for (let i = 0; i < fields.length;) {
    const status = fields[i++];
    assert(/^(?:[AMD]|R(?:0\d\d|100))$/.test(status));
    const paths = status.startsWith('R') ? [fields[i++], fields[i++]] : [fields[i++]];
    for (const path of paths) assert(path && !path.split('/').some(p => ['', '.', '..'].includes(p)));
    changes.push({ status, paths });
  }
  return changes;
}

export function predict(graph, changes, context) {
  const full = reason => ({ reason, prediction: [...graph.packages].sort() });
  if (context !== 'pr') return full('full-request');
  if (!changes.length || changes.length > 100) return full('diff-size');
  if (changes.some(c => c.status !== 'A' && c.status !== 'M')) return full('rename-or-delete');

  const prodSeeds = new Set();
  const testOnlySeeds = new Set();
  for (const { paths: [path] } of changes) {
    if (!/^backend\/.+\.go$/.test(path) || /\/(?:[._]|testdata\/|vendor\/)/.test(path)) {
      return full('shared-or-unknown-path');
    }
    const pkg = packageOf(path);
    if (!graph.packages.has(pkg)) return full('unknown-package');
    if (path.endsWith('_test.go')) testOnlySeeds.add(pkg);
    else prodSeeds.add(pkg);
  }

  // Transitive closure only follows non-test imports; _test.go files cannot be imported by other packages.
  const prodAffected = new Set(prodSeeds);
  const queue = [...prodSeeds];
  while (queue.length > 0) {
    const cur = queue.pop();
    for (const importer of graph.revProd.get(cur) || []) {
      if (!prodAffected.has(importer)) {
        prodAffected.add(importer);
        queue.push(importer);
      }
    }
  }

  const affected = new Set([...prodAffected, ...testOnlySeeds]);
  for (const pkg of prodAffected) {
    for (const importer of graph.revTest.get(pkg) || []) {
      affected.add(importer);
    }
  }
  // Preserve native shell fixtures even without an import path from the change.
  for (const name of ['adapters/runtime/tmux', 'service/shellterm', 'agentlaunch', 'cli']) {
    const pkg = GO_MODULE + '/internal/' + name;
    if (graph.packages.has(pkg)) affected.add(pkg);
  }
  if (affected.size > 100) return full('broad');
  return { prediction: [...affected].sort(), reason: 'dependencies' };
}

// Static edges may include other platforms. Every active local edge must
// nevertheless exist in the correct reverse map, including external tests.
export function compareList(graph, output) {
  const seen = new Set();
  const missing = [];
  const missingPackages = [];
  const active = { Imports: 0, TestImports: 0, XTestImports: 0 };
  const localEdges = [];
  for (const record of output.trim().split(/\n(?=\{)/)) {
    const pkg = JSON.parse(record);
    const name = pkg.ImportPath;
    assert(typeof name === 'string' && local(name) && !seen.has(name) && !pkg.Error && !pkg.Incomplete && !pkg.DepsErrors?.length);
    seen.add(name);
    if (!graph.packages.has(name)) missingPackages.push(name);
    for (const field of ['Imports', 'TestImports', 'XTestImports']) {
      const reverse = field === 'Imports' ? graph.revProd : graph.revTest;
      assert(pkg[field] === undefined || Array.isArray(pkg[field]));
      for (const dep of pkg[field] ?? []) {
        if (!local(dep) || dep === name) continue;
        active[field]++;
        localEdges.push([name, field, dep]);
        if (!reverse.get(dep)?.has(name)) {
          missing.push([name, field, dep].join(' '));
        }
      }
    }
  }
  assert(seen.size);
  return { count: seen.size, active, missing: missing.sort(), missingPackages: missingPackages.sort(),
    staticOnly: [...graph.packages].filter(name => !seen.has(name)).sort(),
    packages: [...seen].sort(), localEdges: localEdges.sort((a, b) => {
      for (let i = 0; i < a.length; i++) {
        if (a[i] < b[i]) return -1;
        if (a[i] > b[i]) return 1;
      }
      return 0;
    }) };
}

const options = { env: { ...process.env, GIT_NO_LAZY_FETCH: '1' }, maxBuffer: 128 * 1024 * 1024, stdio: ['pipe', 'pipe', 'pipe'] };
const decode = buffer => new TextDecoder('utf-8', { fatal: true }).decode(buffer);
function git(...args) {
  return decode(execFileSync('git', ['--no-replace-objects', ...args], options));
}

// Read immutable blobs, never checkout a PR or execute its filters.
function snapshot(head) {
  const entries = git('ls-tree', '-rz', '--full-tree', head, '--',
    'backend/', 'go.work', 'go.work.sum', 'cloud/go.mod', 'cloud/go.sum').split('\0');
  assert(entries.pop() === '' && entries.length);
  const blobs = entries.map(entry => {
    const [, id, path] = /^100(?:644|755) blob ([a-f0-9]{40})\t(backend\/.+|go\.work(?:\.sum)?|cloud\/go\.(?:mod|sum))$/u.exec(entry);
    assert(!path.includes('\\') && !path.split('/').includes('..'));
    assert(!/\/(?:vendor\/|go\.work$)/.test(path) && (!path.endsWith('/go.mod') || ['backend/go.mod', 'cloud/go.mod'].includes(path)));
    return { id, path };
  });
  const input = blobs.map(b => b.id + '\n').join('');
  const data = execFileSync('git', ['--no-replace-objects', 'cat-file', '--batch'], { ...options, input });
  const files = new Map();
  let offset = 0;
  for (const { id, path } of blobs) {
    const end = data.indexOf(10, offset);
    const [oid, type, size] = data.toString('ascii', offset, end).split(' ');
    assert(oid === id && type === 'blob');
    offset = end + 1 + Number(size);
    assert(data[offset++] === 10);
    files.set(path, data.subarray(end + 1, offset - 1));
  }
  return files;
}

function offlineList(files) {
  const env = { ...process.env, GOTOOLCHAIN: 'local', GOPROXY: 'off', GOSUMDB: 'off',
    GOWORK: 'off', GOENV: 'off', GOFLAGS: '', GOVCS: '*:off', GOPRIVATE: '', GONOPROXY: 'none' };
  const version = execFileSync('go', ['version'], { ...options, env, encoding: 'utf8', timeout: 10_000 }).trim();
  assert(/^go version go[\d.]+(?:[\w.-]*)? [\w]+\/[\w]+$/.test(version));
  const root = mkdtempSync(join(tmpdir(), 'ao-go-shadow-'));
  try {
    for (const [path, content] of files) {
      const file = join(root, path);
      mkdirSync(dirname(file), { recursive: true });
      writeFileSync(file, content);
    }
    if (files.has('go.work')) env.GOWORK = join(root, 'go.work');
    const output = execFileSync('go', ['list', '-mod=readonly', '-buildvcs=false', '-json', './...'],
      { ...options, env, cwd: join(root, 'backend'), encoding: 'utf8', timeout: 90_000 });
    return { output, version };
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
}

export function diagnose(base, head, context) {
  const report = { mode: 'SHADOW', base, head, context, all: null, allCount: null, parity: null };
  function full(reason) {
    return { ...report, full: true, reason, affected: report.all, affectedCount: report.allCount };
  }
  let failure = 'inventory-unavailable';
  try {
    assert(sha.test(head) && git('rev-parse', '--verify', head + '^{commit}').trim() === head);
    const files = snapshot(head);
    const sources = [...files.keys()].filter(p => p.endsWith('.go') && !/\/(?:[._]|testdata\/)/.test(p));
    assert(sources.length);
    report.all = [...new Set(sources.map(packageOf))].sort();
    report.allCount = report.all.length;

    failure = 'graph-unknown';
    const mod = decode(files.get('backend/go.mod'));
    assert(mod.split('\n')[0].trim() === 'module ' + GO_MODULE && !/^\s*replace\b/m.test(mod));
    if (files.has('go.work')) {
      assert(/^go [\d.]+\s+use\s*\(\s*\.\/backend\s+\.\/cloud\s*\)\s*$/.test(decode(files.get('go.work'))));
      assert(files.has('cloud/go.mod'));
      for (const line of decode(files.get('cloud/go.mod')).split('\n')) {
        if (line.includes('=>')) assert(/=> github\.com\/[\w./-]+ v[\w.-]+$/.test(line));
      }
    }
    const graph = buildGoGraph(sources.map(path => [path, decode(files.get(path))]));

    const edgeCount = map => [...map.values()].reduce((sum, set) => sum + set.size, 0);
    report.edges = { production: edgeCount(graph.revProd), testIncludingSynthetic: edgeCount(graph.revTest) };

    failure = 'diff-unknown';
    assert(sha.test(base) && git('rev-parse', '--verify', base + '^{commit}').trim() === base);
    const changes = parseDiff(git('diff', '--no-relative', '--no-ext-diff', '--no-textconv', '--ignore-submodules=none',
      '--name-status', '-z', '-M', base, head, '--'));
    const { prediction, reason } = predict(graph, changes, context);
    Object.assign(report, { prediction, predictionCount: prediction.length, predictionReason: reason });

    failure = 'go-list-unavailable';
    const { output, version } = offlineList(files);
    report.parity = compareList(graph, output);
    report.goVersion = version;
    const { missing, missingPackages, staticOnly } = report.parity;
    if (missing.length || missingPackages.length || staticOnly.length) {
      // A package missed by the static inventory must also appear in the full fallback.
      report.all = [...new Set([...report.all, ...missingPackages])].sort();
      report.allCount = report.all.length;
      return full('graph-mismatch');
    }
    if (reason !== 'dependencies') return full(reason);
    return { ...report, full: prediction.length === report.allCount, reason,
      affected: prediction, affectedCount: prediction.length };
  } catch {
    return full(failure);
  }
}

if (import.meta.main) {
  const [base = null, head = null, context = null, ...extra] = process.argv.slice(2);
  console.log(JSON.stringify(diagnose(base, head, extra.length ? null : context)));
}
