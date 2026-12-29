#!/usr/bin/env bash
#
# Read-only preflight shared by Forge and the signed-artifact verifier. An
# intact code seal is not enough: Electron can abort before opening a window
# if a helper was renamed or an ASAR was replaced without updating its header
# integrity metadata. Never launch the bundle to discover those failures.
set -euo pipefail

fail() {
	echo "verify-mac-app-layout: $*" >&2
	exit 1
}

if [[ $# -lt 1 || $# -gt 2 || (${2:-} != "" && ${2:-} != "--qa-preview") ]]; then
	echo "usage: verify-mac-app-layout.sh <path-to-.app> [--qa-preview]" >&2
	exit 2
fi

app="$1"
contents="$app/Contents"
plist="$contents/Info.plist"
archive="$contents/Resources/app.asar"

read_string() {
	plutil -extract "$1" raw -expect string -o - "$2"
}

name="$(read_string CFBundleName "$plist")" || fail "missing CFBundleName in $plist"
[[ -n "$name" && "$name" != */* && "$name" != . && "$name" != .. ]] || fail "invalid CFBundleName"

# A QA package may coexist with a release installation only if its bundle ID
# is distinct and the OS cannot register the real deep-link scheme on discovery.
qa_id="dev.agent-orchestrator.qa-preview"
bundle_id="$(read_string CFBundleIdentifier "$plist" 2>/dev/null || true)"
if [[ ${2:-} == "--qa-preview" || "$bundle_id" == "$qa_id" ]]; then
	[[ "$bundle_id" == "$qa_id" ]] || fail "QA Preview bundle identifier is not isolated"
	types="$(plutil -extract CFBundleURLTypes json -expect array -o - "$plist")" \
		|| fail "QA Preview must explicitly declare an empty CFBundleURLTypes array"
	[[ "$types" == "[]" ]] || fail "QA Preview must not declare URL protocols"
fi

# Electron 44 ships these four helper applications. Use the internal bundle
# name, not the enclosing .app filename or the localized Finder display name.
for suffix in " Helper" " Helper (Renderer)" " Helper (GPU)" " Helper (Plugin)"; do
	helper="$name$suffix"
	helper_contents="$contents/Frameworks/$helper.app/Contents"
	[[ -d "$helper_contents" ]] || fail "missing Electron helper: $helper.app"
	executable="$(read_string CFBundleExecutable "$helper_contents/Info.plist")" \
		|| fail "missing CFBundleExecutable in $helper.app"
	[[ "$executable" == "$helper" ]] || fail "misnamed Electron helper executable: $helper.app"
	binary="$helper_contents/MacOS/$executable"
	[[ -f "$binary" && -x "$binary" ]] || fail "missing or non-executable Electron helper: $binary"
done

# Electron Packager stores SHA256 of the raw ASAR header JSON string (not the
# entire archive). The ASAR format starts with a uint32 pickle (8 bytes)
# giving the header pickle size, followed by the header pickle itself, which
# contains a uint32 payload size, uint32 string length and the JSON bytes.
# Supported macOS architectures are little-endian. Validate all lengths
# before dd reads exactly the string bytes, excluding pickle padding.
key='ElectronAsarIntegrity.Resources/app\.asar'
algorithm="$(read_string "$key.algorithm" "$plist")" || fail "missing ASAR integrity algorithm"
expected="$(read_string "$key.hash" "$plist")" || fail "missing ASAR header integrity hash"
[[ "$algorithm" == SHA256 && "$expected" =~ ^[0-9a-f]{64}$ ]] || fail "invalid ASAR integrity metadata"
[[ -f "$archive" ]] || fail "missing ASAR archive"

fields="$(od -An -tu4 -N16 "$archive")" || fail "cannot read ASAR header"
read -r outer_size header_size payload_size string_size extra <<< "$fields"
for field in "$outer_size" "$header_size" "$payload_size" "$string_size"; do
	[[ "$field" =~ ^[0-9]+$ ]] || fail "truncated ASAR header"
done
bytes="$(stat -f %z "$archive")" || fail "cannot stat ASAR archive"
if [[ -n "$extra" ]] || (( outer_size != 4 || string_size == 0 ||
	header_size != payload_size + 4 || payload_size != (string_size + 7) / 4 * 4 ||
	8 + header_size > bytes )); then
	fail "invalid ASAR header lengths"
fi

digest="$(dd if="$archive" bs=1 skip=16 count="$string_size" 2>/dev/null | shasum -a 256)" \
	|| fail "cannot hash ASAR header"
[[ "${digest%% *}" == "$expected" ]] || fail "ASAR header integrity mismatch"

echo "verify-mac-app-layout: OK ($app)"
