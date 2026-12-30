import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { chmodSync, existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import test from 'node:test';

import { GOLANGCI_LINT_MODULE, MAX_CONCURRENCY, MIN_CONCURRENCY, resolveConcurrency } from './go-lint.mjs';

const script = fileURLToPath(new URL('./go-lint.mjs', import.meta.url));

test('unset or empty keeps the exact previous behavior with no flag', () => {
  assert.deepEqual(resolveConcurrency({}), { ok: true, args: [] });
  assert.deepEqual(resolveConcurrency({ AO_GOLANGCI_CONCURRENCY: '' }), { ok: true, args: [] });
});

test('integers inside the supported range become a --concurrency flag pair', () => {
  assert.deepEqual(resolveConcurrency({ AO_GOLANGCI_CONCURRENCY: '1' }), { ok: true, args: ['--concurrency', '1'] });
  assert.deepEqual(resolveConcurrency({ AO_GOLANGCI_CONCURRENCY: '2' }), { ok: true, args: ['--concurrency', '2'] });
  assert.deepEqual(resolveConcurrency({ AO_GOLANGCI_CONCURRENCY: String(MAX_CONCURRENCY) }), { ok: true, args: ['--concurrency', String(MAX_CONCURRENCY)] });
});

test('explicit invalid values fail closed', () => {
  for (const value of ['0', '-2', '2.5', 'abc', ' 4', String(MAX_CONCURRENCY + 1), '99999999999999999999']) {
    const resolved = resolveConcurrency({ AO_GOLANGCI_CONCURRENCY: value });
    assert.equal(resolved.ok, false, value);
    assert.match(resolved.message, new RegExp(`AO_GOLANGCI_CONCURRENCY=${value.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}`));
  }
});

test('root lint gate delegates to the script and pins the CI golangci-lint version', () => {
  const root = '..';
  assert.equal(JSON.parse(readFileSync(new URL(`${root}/package.json`, import.meta.url), 'utf8')).scripts.lint, 'node scripts/go-lint.mjs');
  assert.match(GOLANGCI_LINT_MODULE, /golangci-lint@v2\.13\.2$/);
  const goWorkflow = readFileSync(new URL(`${root}/.github/workflows/go.yml`, import.meta.url), 'utf8');
  assert.match(goWorkflow, /version: v2\.13\.2/);
  assert.match(goWorkflow, /node --test scripts\/go-lint\.test\.mjs/);
});

const runGate = (dir, record, value) => spawnSync(process.execPath, [script], {
  env: { ...process.env, PATH: `${dir}:${process.env.PATH}`, RECORD: record, ...(value === undefined ? {} : { AO_GOLANGCI_CONCURRENCY: value }) },
  encoding: 'utf8',
});

const stubGo = dir => {
  const stub = join(dir, 'go');
  writeFileSync(stub, '#!/bin/sh\necho "$*" >> "$RECORD"\n');
  chmodSync(stub, 0o755);
};

test('an explicit invalid value aborts before any go command runs', { skip: process.platform === 'win32' }, () => {
  const dir = mkdtempSync(join(tmpdir(), 'ao-go-lint-test-'));
  try {
    stubGo(dir);
    const record = join(dir, 'invocations.log');
    const result = runGate(dir, record, 'abc');
    assert.equal(result.status, 1);
    assert.match(result.stderr, /AO_GOLANGCI_CONCURRENCY=abc/);
    assert.equal(existsSync(record), false, 'a heavy go command started despite the invalid setting');
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test('a valid setting runs both gate steps with the --concurrency pair', { skip: process.platform === 'win32' }, () => {
  const dir = mkdtempSync(join(tmpdir(), 'ao-go-lint-test-'));
  try {
    stubGo(dir);
    const record = join(dir, 'invocations.log');
    const result = runGate(dir, record, '2');
    assert.equal(result.status, 0);
    assert.deepEqual(readFileSync(record, 'utf8').trim().split('\n'), [
      'test ./...',
      `run ${GOLANGCI_LINT_MODULE} run --path-mode=abs --concurrency 2`,
    ]);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test('an unset setting runs both gate steps without the flag', { skip: process.platform === 'win32' }, () => {
  const dir = mkdtempSync(join(tmpdir(), 'ao-go-lint-test-'));
  try {
    stubGo(dir);
    const record = join(dir, 'invocations.log');
    const result = runGate(dir, record);
    assert.equal(result.status, 0);
    assert.deepEqual(readFileSync(record, 'utf8').trim().split('\n')[1], `run ${GOLANGCI_LINT_MODULE} run --path-mode=abs`);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
