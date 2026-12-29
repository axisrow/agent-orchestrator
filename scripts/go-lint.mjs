#!/usr/bin/env node
// Full backend gate: go test ./... then golangci-lint v2 over the whole module.
// Set AO_GOLANGCI_CONCURRENCY=<n> to cap golangci-lint parallelism (--concurrency)
// on CPU- or memory-constrained hosts; unset keeps golangci-lint's default.
import { spawnSync } from 'node:child_process';
import { realpathSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

export const GOLANGCI_LINT_MODULE = 'github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.13.2';

export function golangciConcurrencyArgs(env = process.env) {
  const raw = env.AO_GOLANGCI_CONCURRENCY;
  if (raw === undefined || raw === '' || !/^\d+$/.test(raw) || Number(raw) < 1) {
    if (raw !== undefined && raw !== '') console.error(`Ignoring AO_GOLANGCI_CONCURRENCY=${raw}: expected a positive integer.`);
    return [];
  }
  return ['--concurrency', raw];
}

function main() {
  const backend = join(dirname(fileURLToPath(import.meta.url)), '..', 'backend');
  const run = args => {
    const result = spawnSync('go', args, { cwd: backend, stdio: 'inherit' });
    if (result.error) console.error(result.error.message);
    return result.status === 0;
  };
  if (!run(['test', './...'])) return 1;
  if (!run(['run', GOLANGCI_LINT_MODULE, 'run', '--path-mode=abs', ...golangciConcurrencyArgs()])) return 1;
  return 0;
}

if (process.argv[1] && realpathSync(process.argv[1]) === fileURLToPath(import.meta.url)) process.exitCode = main();
