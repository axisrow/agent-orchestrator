#!/bin/bash
# Keep the entire fixture process tree offline, including Git subprocesses.
set -euo pipefail
export PATH=/usr/bin:/bin
cd "$(dirname "$0")/../.."
home=$(mktemp -d /tmp/ao-benchmark.XXXXXXXX)
trap 'rm -rf -- "$home"' EXIT
env -i PATH="$PATH" HOME="$home" LC_ALL=C GIT_CONFIG_NOSYSTEM=1 GIT_ALLOW_PROTOCOL=file \
  GIT_AUTHOR_NAME=Fixture GIT_AUTHOR_EMAIL=fixture@example.invalid \
  GIT_COMMITTER_NAME=Fixture GIT_COMMITTER_EMAIL=fixture@example.invalid \
  strace -f -qq -e trace=socket -e inject=socket:error=EPERM -o "$home/sockets" \
  timeout 30s python3 -I test/headless/fixture.py > "$home/result"
# libc may probe local name-service sockets. They too must have been denied.
awk '/socket\(/ && !/socket\(AF_UNIX,.*EPERM.*INJECTED/ {
  print "Unexpected socket attempt: " $0 > "/dev/stderr"; exit 1
}' "$home/sockets"
cat "$home/result"
