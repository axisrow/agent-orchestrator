import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import test from 'node:test';

import { GOLANGCI_LINT_MODULE, golangciConcurrencyArgs } from './go-lint.mjs';

test('no concurrency args when AO_GOLANGCI_CONCURRENCY is unset or empty', () => {
  assert.deepEqual(golangciConcurrencyArgs({}), []);
  assert.deepEqual(golangciConcurrencyArgs({ AO_GOLANGCI_CONCURRENCY: '' }), []);
});

test('positive integers become a --concurrency flag pair', () => {
  assert.deepEqual(golangciConcurrencyArgs({ AO_GOLANGCI_CONCURRENCY: '1' }), ['--concurrency', '1']);
  assert.deepEqual(golangciConcurrencyArgs({ AO_GOLANGCI_CONCURRENCY: '4' }), ['--concurrency', '4']);
});

test('invalid values are ignored so the gate keeps golangci-lint defaults', () => {
  for (const value of ['0', '-2', '2.5', 'abc', ' 4']) {
    assert.deepEqual(golangciConcurrencyArgs({ AO_GOLANGCI_CONCURRENCY: value }), []);
  }
});

test('root lint gate delegates to the script and pins the CI golangci-lint version', () => {
  const root = '..';
  assert.equal(JSON.parse(readFileSync(new URL(`${root}/package.json`, import.meta.url), 'utf8')).scripts.lint, 'node scripts/go-lint.mjs');
  assert.match(GOLANGCI_LINT_MODULE, /golangci-lint@v2\.13\.2$/);
  const goWorkflow = readFileSync(new URL(`${root}/.github/workflows/go.yml`, import.meta.url), 'utf8');
  assert.match(goWorkflow, /version: v2\.13\.2/);
});
