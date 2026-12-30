#!/usr/bin/env node
// Full backend gate: go test ./... then golangci-lint v2 over the whole module.
// AO_GOLANGCI_CONCURRENCY=<n> (integer 1-64) caps golangci-lint parallelism
// (--concurrency) on CPU- or memory-constrained hosts. Unset or empty keeps
// the exact previous behavior. Any explicit invalid value fails the gate
// before any command starts, never as an unbounded run.
import { spawnSync } from 'node:child_process';
import { realpathSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

export const GOLANGCI_LINT_MODULE = 'github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.13.2';

export const MIN_CONCURRENCY = 1;
export const MAX_CONCURRENCY = 64;

export function resolveConcurrency(env = process.env) {
  const raw = env.AO_GOLANGCI_CONCURRENCY;
  if (raw === undefined || raw === '') return { ok: true, args: [] };
  const invalid = reason => ({ ok: false, message: `AO_GOLANGCI_CONCURRENCY=${raw} ${reason}: expected an integer from ${MIN_CONCURRENCY} to ${MAX_CONCURRENCY}; refusing to start the lint gate as an unbounded run.` });
  if (!/^\d+$/.test(raw)) return invalid('is not a valid integer');
  const value = Number(raw);
  if (value < MIN_CONCURRENCY || value > MAX_CONCURRENCY) return invalid('is out of range');
  return { ok: true, args: ['--concurrency', String(value)] };
}

function main() {
  const concurrency = resolveConcurrency();
  if (!concurrency.ok) {
    console.error(concurrency.message);
    return 1;
  }
  const backend = join(dirname(fileURLToPath(import.meta.url)), '..', 'backend');
  const run = args => {
    const result = spawnSync('go', args, { cwd: backend, stdio: 'inherit' });
    if (result.error) console.error(result.error.message);
    return result.status === 0;
  };
  if (!run(['test', './...'])) return 1;
  if (!run(['run', GOLANGCI_LINT_MODULE, 'run', '--path-mode=abs', ...concurrency.args])) return 1;
  return 0;
}

if (process.argv[1] && realpathSync(process.argv[1]) === fileURLToPath(import.meta.url)) process.exitCode = main();
