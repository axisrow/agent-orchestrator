import test from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdtempSync, mkdirSync, rmSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { tmpdir } from 'node:os';
import { GO_MODULE, buildGoGraph, compareList, extractModuleImports, parseDiff, predict } from './ci-go-affected.mjs';

const pkg = name => GO_MODULE + '/' + name;
const source = name => 'package fixture\n' + (name ? 'import "' + pkg(name) + '"\n' : '');
const files = [
  ['backend/a/a.go', source()],
  ['backend/b/b.go', source('a')],
  ['backend/c/c.go', source('b')],
  ['backend/d/d_test.go', source('c')],
  ['backend/e/e_test.go', source('d')],
  ['backend/f/f.go', source('d')],
];
const graph = buildGoGraph(files);
const select = (raw, context = 'pr') => predict(graph, parseDiff(raw), context);
const all = [...graph.packages].sort();

test('production closure and one-hop test importers, deterministic across input order', () => {
  const raw = 'A\0backend/a/new.go\0';
  const expected = { prediction: ['a','b','c','d'].map(pkg), reason: 'dependencies' };
  assert.deepEqual(select(raw), expected);
  assert.deepEqual(predict(buildGoGraph([...files].reverse()), parseDiff(raw), 'pr'), expected);
  assert.deepEqual(select('M\0backend/b/b_test.go\0').prediction, [pkg('b')]);
});

test('native shell consumers and CLI subprocess tests survive narrowing', () => {
  const extras = ['internal/adapters/runtime/tmux', 'internal/service/shellterm', 'cmd/ao', 'e2e', 'internal/cli'];
  const g = buildGoGraph([...files, ...extras.map(name => ['backend/' + name + '/file.go', source()])]);
  assert.deepEqual(predict(g, parseDiff('M\0backend/cmd/ao/main.go\0'), 'pr').prediction, extras.map(pkg).sort());
});

test('both rename endpoints, deletion, cross-boundary and shared changes select all', () => {
  const paths = ['backend/a/old.go', 'backend/b/new.go'];
  const rename = 'R100\0' + paths.join('\0') + '\0';
  assert.deepEqual(parseDiff(rename), [{ status: 'R100', paths }]);
  for (const raw of [rename, 'D\0backend/a/a.go\0', 'R075\0outside\0backend/a/a.go\0',
    'R099\0backend/a/a.go\0outside\0']) assert.deepEqual(select(raw).prediction, all);
  for (const path of ['backend/unknown/x.go', 'backend/go.mod', 'backend/go.sum', 'go.work',
    'go.work.sum', '.github/workflows/go.yml', 'scripts/x', 'contracts/session-start-interface.json',
    'frontend/src/api/schema.ts', 'package.json', 'frontend/scripts/build-tmux.mjs',
    'backend/a/testdata/x.go', 'backend/a/sql.sql']) {
    assert.deepEqual(select('M\0backend/a/a.go\0M\0' + path + '\0').prediction, all, path);
  }
  for (const context of ['main','stable','full','unknown']) {
    assert.deepEqual(select('M\0backend/a/a.go\0', context).prediction, all);
  }
  assert.equal(select('M\0backend/a/a.go\0'.repeat(101)).reason, 'diff-size');
});

test('malformed or incomplete evidence is rejected', () => {
  for (const raw of ['', 'T\0x\0', 'M\0x', 'D\0\0', 'R100\0old\0', 'R101\0a\0b\0', 'A\0../x\0']) {
    assert.throws(() => parseDiff(raw));
  }
  for (const bad of ['', 'package', 'package x\nimport (', 'package x\nimport "oops',
    'package x\n/*', 'package x\nimport "a\\x22"', 'package x\nimport alias']) {
    assert.throws(() => extractModuleImports(bad));
  }
  assert.throws(() => buildGoGraph([]));
  assert.throws(() => buildGoGraph([['backend/x/x.go', source('missing')]]));
});

test('import comments, raw strings, aliases, and local edge parity by kind', () => {
  const header = '// comment\npackage x; import ( . /*alias*/ "' + pkg('a') + '"; _ `' + pkg('b') + '` )';
  assert.deepEqual([...extractModuleImports(header)], [pkg('a'),pkg('b')]);
  const records = all.map(ImportPath => ({ ImportPath }));
  records[1].Imports = [pkg('a'), 'os'];
  records[3].XTestImports = [pkg('c'), pkg('d')];
  const compare = () => compareList(graph, records.map(r => JSON.stringify(r, null, 2)).join('\n'));
  assert.deepEqual(compare(), { count: 6, missing: [], missingPackages: [], staticOnly: [],
    active: { Imports: 1, TestImports: 0, XTestImports: 1 }, packages: all,
    localEdges: [[pkg('b'), 'Imports', pkg('a')], [pkg('d'), 'XTestImports', pkg('c')]] });
  assert.deepEqual(compareList(graph, [...records].reverse().map(r => JSON.stringify(r)).join('\n')), compare());
  records[1].TestImports = [pkg('a')];
  records[2].Imports = [pkg('d')];
  assert.equal(compare().missing.length, 2);
  records[0].Incomplete = true;
  assert.throws(compare);
  assert.throws(() => compareList(graph, ''));
});

test('entry point uses exact committed blobs, reports full when Go or evidence unavailable', t => {
  const cwd = mkdtempSync(join(tmpdir(), 'shadow-test-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  const bin = join(cwd, 'bin');
  mkdirSync(bin);
  const git = (...args) => execFileSync('git', args, { cwd, encoding: 'utf8' }).trim();
  git('init', '-q');
  const save = () => {
    git('add', 'backend');
    git('-c', 'user.name=Fixture', '-c', 'user.email=test@example.invalid', 'commit', '-qm', 'fixture');
    return git('rev-parse', 'HEAD');
  };
  mkdirSync(join(cwd, 'backend'));
  writeFileSync(join(cwd, 'backend/go.mod'), 'module ' + GO_MODULE + '\n');
  for (const [path, content] of files) {
    mkdirSync(join(cwd, path, '..'), { recursive: true });
    writeFileSync(join(cwd, path), content);
  }
  const base = save();
  const file = join(cwd, 'backend/a/a.go');
  writeFileSync(file, source() + '// edit\n');
  const head = save();
  writeFileSync(file, 'invalid');
  const broken = save();
  const stub = body => writeFileSync(join(bin, 'go'), '#!/bin/sh\n' + body, { mode: 0o755 });
  stub('exit 1');
  const run = (b, h) => JSON.parse(execFileSync(process.execPath,
    [join(import.meta.dirname, 'ci-go-affected.mjs'), b, h, 'pr'],
    { cwd, env: { ...process.env, PATH: bin + ':' + process.env.PATH } }));
  const report = run(base, head);
  assert.deepEqual(report, run(base, head));
  assert.equal(report.mode, 'SHADOW');
  assert.equal(report.base, base);
  assert.equal(report.head, head);
  assert.equal(report.reason, 'go-list-unavailable');
  assert.equal(report.predictionCount, 4);
  assert.deepEqual(report.affected, all);
  assert.equal(run(base, broken).reason, 'graph-unknown');
  assert.equal(run('HEAD', head).reason, 'diff-unknown');
  assert.equal(run(base, 'HEAD').all, null);
  const list = all.map(ImportPath => JSON.stringify({ ImportPath })).join('\n');
  stub('if [ "$1" = version ]; then echo "go version go1.27.1 linux/amd64"; else cat <<EOF_LIST\n' + list + '\nEOF_LIST\nfi');
  const verified = run(base, head);
  assert.equal(verified.affectedCount, 4);
  assert.equal(verified.goVersion, 'go version go1.27.1 linux/amd64');
  assert.deepEqual(verified.parity.packages, all);
  assert.deepEqual(verified.parity.localEdges, []);
  const mismatch = JSON.stringify({ ImportPath: pkg('extra'), Imports: [pkg('a')] });
  stub('if [ "$1" = version ]; then echo "go version go1.27.1 linux/amd64"; else cat <<EOF_LIST\n' + list + '\n' + mismatch + '\nEOF_LIST\nfi');
  const fallback = run(base, head);
  assert.equal(fallback.reason, 'graph-mismatch');
  assert.equal(fallback.affectedCount, 7);
  assert.deepEqual(fallback.parity.missing, [pkg('extra') + ' Imports ' + pkg('a')]);
});
