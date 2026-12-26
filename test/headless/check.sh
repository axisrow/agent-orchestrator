#!/bin/bash
# Exercise the same entry point with disposable, deliberately broken fixtures.
set -euo pipefail
cd "$(dirname "$0")/../.."
scratch=$(mktemp -d /tmp/ao-check.XXXXXXXX)
trap 'rm -rf -- "$scratch"' EXIT
cp --parents test/headless/{benchmark.sh,fixture.py} test/onboarding/create-fixtures.sh \
  cloud/test/fake-claude.sh "$scratch"
cd "$scratch"
export HOME="$scratch" GIT_CONFIG_NOSYSTEM=1
git init -q -b main
git -c user.name=Fixture -c user.email=fixture@example.invalid commit --allow-empty -qm fixture

reject() {
  if bash test/headless/benchmark.sh >result 2>error || [[ -s result ]]; then
    echo "Expected failure with no sample" >&2
    exit 1
  fi
  grep -F "$1" error
}

agent=cloud/test/fake-claude.sh
# No connection or destination. Even a handled socket error must invalidate the run.
cat >> "$agent" <<'PROBE'
python3 -I -c 'import socket
try:
    socket.socket()
except PermissionError:
    pass'
PROBE
reject 'Unexpected socket attempt:'
echo 'echo "received: fixture-584"' >> "$agent"
reject 'Missing or duplicate smoke agent receipt'
