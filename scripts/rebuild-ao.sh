#!/usr/bin/env bash
# Stage a local macOS self-build, then replace the existing coherent CLI/app
# pair. Old binaries are retained for rollback; no worker/helper is killed.
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo_root="$(cd "${script_dir}/.." && pwd)"
app_name="Agent Orchestrator.app"
app_parent="${AO_LOCAL_REBUILD_APP_PARENT:-/Applications}"
installed_app="${app_parent}/${app_name}"
codesign_identity="AO-Local-CodeSign"
cache_root="${XDG_CACHE_HOME:-${HOME}/.cache}/aoagents/agent-orchestrator"
cache_bin="${cache_root}/bin/ao"
lock="${cache_root}/rebuild-install.lock"

fail() {
	printf 'rebuild-ao: %s\n' "$*" >&2
	exit 1
}

# Pin node to an nvm-managed LTS before anything invokes npm or forge: brew
# node 26 silently truncates `electron-forge package` (exit 0, empty out/, the
# breakage only surfaces later at ditto). A rewrite of this script dropped the
# pin once (2026-10-25) and the build "succeeded" with no app bundle —
# frontend/src/main/rebuild-script-pin.test.ts guards this block textually;
# keep selector and test in sync.
nvm_dir="${NVM_DIR:-${HOME}/.nvm}"
node_dir=""
for candidate in "${nvm_dir}"/versions/node/v20.* "${nvm_dir}"/versions/node/v22.*; do
	if [[ -x "${candidate}/bin/node" ]]; then
		node_dir="${candidate}"
		break
	fi
done
if [[ -z "${node_dir}" ]]; then
	printf '!! nvm node v20/v22 not found under %s — brew/system node silently breaks forge package; install an nvm LTS.\n' "${nvm_dir}" >&2
	exit 1
fi
export PATH="${node_dir}/bin:${PATH}"

# Rebuild only an existing, standard daemon-build installation. Replacing an
# unknown PATH wrapper, package-manager binary, or different bundle is unsafe.
[[ "$app_parent" = /* && ! -L "$app_parent" && -d "$app_parent" && -w "$app_parent" ]] ||
	fail "application parent is not a writable, non-symlink absolute directory"
[[ "$cache_root" = /* && -d "$cache_root" && -O "$cache_root" && ! -L "$cache_root" ]] ||
	fail "standard AO cache is missing or not owned by this user"
cli_path="$(command -v ao || true)"
standard_cli_matches() {
	local resolved
	hash -r
	resolved="$(command -v ao || true)"
	[[ "$resolved" == "$cli_path" && "$cli_path" = /* && -L "$cli_path" && -O "$cli_path" &&
		-f "$cache_bin" && -x "$cache_bin" && ! -L "$cache_bin" && -O "$cache_bin" &&
		"$cli_path" -ef "$cache_bin" && "$(readlink "$cli_path")" == "$cache_bin" ]]
}
standard_app_matches() {
	[[ -d "$installed_app" && ! -L "$installed_app" && -O "$installed_app" &&
		"$(plutil -extract CFBundleIdentifier raw -o - "$installed_app/Contents/Info.plist")" == dev.agent-orchestrator.desktop ]]
}
check_install() {
	standard_cli_matches || fail "ao must resolve to the existing standard daemon-build cache link"
	standard_app_matches || fail "existing app is missing or its ownership or bundle identity is unclear"
}
check_install

mkdir "$lock" || fail "another AO install/rebuild is active (or a previous run needs recovery): $lock"
app_stage=""
cli_stage=""
committed=0
was_running=0
quit_requested=0
publish_started=0
old_cli_id=""
old_app_id=""
old_cli_digest=""
old_app_digest=""
new_cli_id=""
new_app_id=""
rename_excl=""

# Check only process command lines. This is intentionally conservative: a
# matching path may belong to a surviving helper/worker, and no broad kill is
# allowed. Failed process inspection is not evidence that a restart is safe.
processes() { ps -ax -o command=; }
has_ref() { [[ "$1" == *"$2"* ]]; }
# lsof -t emits only pids; an empty exit 1 means no matches. Any warning,
# permission problem or missing tool makes the check inconclusive.
no_open_refs() {
	local output rc=0 pid
	output="$(lsof -nP -t "$@" 2>&1)" || rc=$?
	if [[ "$rc" == 1 && -z "$output" ]]; then return 0; fi
	if [[ "$rc" == 0 && -n "$output" ]]; then
		while IFS= read -r pid; do
			[[ "$pid" =~ ^[0-9]+$ ]] || return 2
		done <<< "$output"
		return 1
	fi
	return 2
}
file_id() { stat -f '%d:%i' "$1"; }

# The Darwin helper makes the destination check and same-filesystem rename
# one kernel operation (RENAME_EXCL). BSD mv -n is not sufficient: it can
# precheck then overwrite, or nest a source in an unexpected directory.
# A successful command is not enough; verify the exact moved inode.
move_exclusive() {
	local from="$1" to="$2" identity="$3"
	[[ -n "$identity" && -e "$from" && ! -L "$from" &&
		"$(file_id "$from")" == "$identity" && ! -e "$to" && ! -L "$to" ]] || return 1
	"$rename_excl" "$from" "$to" || return 1
	[[ ! -e "$from" && ! -L "$from" && -e "$to" && ! -L "$to" &&
		"$(file_id "$to")" == "$identity" ]]
}
move_empty() {
	move_exclusive "$1" "$2" "$3" || fail "exclusive rename failed (destination occupied or identity changed): $2"
}
verify_rename_support() {
	local source="$1/probe-source" occupied="$1/probe-existing" target="$1/probe-renamed"
	local source_id occupied_id
	mkdir "$source" "$occupied"
	source_id="$(file_id "$source")"
	occupied_id="$(file_id "$occupied")"
	if "$rename_excl" "$source" "$occupied"; then
		fail "exclusive rename accepted an existing destination"
	fi
	[[ "$(file_id "$source")" == "$source_id" && "$(file_id "$occupied")" == "$occupied_id" ]] ||
		fail "exclusive rename changed the occupied-destination probe"
	move_empty "$source" "$target" "$source_id"
	rmdir "$occupied" "$target"
}

check_old_resources_idle() {
	local running rc
	running="$(processes)" || return 2
	if has_ref "$running" "$installed_app/Contents/" || has_ref "$running" "$cache_bin" || has_ref "$running" "$cli_path"; then
		return 1
	fi
	if [[ -d "$installed_app" ]]; then
		no_open_refs +D "$installed_app" || { rc=$?; return "$rc"; }
	fi
	if [[ -f "$cache_bin" ]]; then
		no_open_refs "$cache_bin" || { rc=$?; return "$rc"; }
	fi
	return 0
}

# Desktop's last detached supervisor client can precede the daemon's own
# graceful ~5s idle shutdown. Wait only after requesting a normal app quit,
# not for unrelated live workers. Never kill a process or extend the budget
# on an inspection error. Each poll must be conclusive before publication.
wait_old_resources_idle() {
	local attempt rc deadline=$((SECONDS + 15))
	for ((attempt=0; attempt<=15; attempt++)); do
		if check_old_resources_idle; then return 0; else rc=$?; fi
		[[ "$rc" == 1 ]] || return 2
		(( attempt < 15 && SECONDS < deadline )) || return 1
		sleep 1
	done
	return 1
}

# Restore only our own original and candidate inodes. An unexpected concurrent
# replacement must stay untouched, even during rollback.
restore_path() {
	local backup="$1" target="$2" failed="$3" old_id="$4" new_id="$5"
	[[ -e "$backup" || -L "$backup" ]] || return 0
	[[ ! -L "$backup" && "$(file_id "$backup")" == "$old_id" ]] || return 1
	if [[ -e "$target" || -L "$target" ]]; then
		[[ ! -L "$target" && "$(file_id "$target")" == "$new_id" &&
			! -e "$failed" && ! -L "$failed" ]] || return 1
		move_exclusive "$target" "$failed" "$new_id" || return 1
	fi
	move_exclusive "$backup" "$target" "$old_id"
}

rollback() {
	local failed=0
	# A failed open can still leave a process alive. Do not move files out
	# from underneath it; retain both old backups for explicit recovery.
	if [[ "$publish_started" == 1 ]] && ! check_old_resources_idle; then
		printf 'rebuild-ao: live resources or failed inspection prevent safe rollback; preserve old backups\n' >&2
		return 1
	fi
	# Inspect filesystem state rather than a flag after rename: this handles
	# a trapped signal between renames and an unexpected external writer.
	if [[ -n "$cli_stage" ]]; then
		restore_path "$cli_stage/previous-ao" "$cache_bin" "$cli_stage/failed-ao" "$old_cli_id" "$new_cli_id" || failed=1
	fi
	if [[ -n "$app_stage" ]]; then
		restore_path "$app_stage/previous.app" "$installed_app" "$app_stage/failed.app" "$old_app_id" "$new_app_id" || failed=1
	fi
	return "$failed"
}

# Even a rollback with no backup moves can be unsafe: an uncooperative
# writer may have changed the old installation while the app was quitting.
# Only the original standard link, identities and recorded contents count
# as verified restoration; mere presence (or no rename attempted) does not.
previous_pair_matches() {
	[[ -n "$old_cli_id" && -n "$old_app_id" && -n "$old_cli_digest" && -n "$old_app_digest" ]] || return 1
	standard_cli_matches && standard_app_matches || return 1
	[[ "$(file_id "$cache_bin")" == "$old_cli_id" && "$(file_id "$installed_app")" == "$old_app_id" &&
		"$(shasum -a 256 "$cache_bin")" == "$old_cli_digest" &&
		"$(shasum -a 256 "$installed_app/Contents/Info.plist" "$installed_app/Contents/Resources/daemon/ao")" == "$old_app_digest" ]]
}
recovery_required() {
	printf 'rebuild-ao: rollback incomplete or previous pair could not be verified; do not delete recovery directories:\n  %s\n  %s\n' "$app_stage" "$cli_stage" >&2
	# Leave the lock in place until the owner reconciles both paths.
	exit 1
}

finish() {
	local status=$?
	trap - EXIT
	trap '' HUP INT TERM
	set +e
	if [[ "$committed" != 1 ]]; then
		[[ "$status" != 0 ]] || status=1
		rollback && previous_pair_matches || recovery_required
		if [[ "$quit_requested" == 1 && "$was_running" == 1 ]]; then
			if check_old_resources_idle; then
				# Process inspection can take time. Recheck the original pair
				# immediately before allowing LaunchServices to open it.
				previous_pair_matches || recovery_required
				open "$installed_app" || printf 'rebuild-ao: previous app restored but reopening it failed\n' >&2
			else
				previous_pair_matches || recovery_required
				printf 'rebuild-ao: previous binaries retained/restored, but live or unverified resources prevent automatically reopening the app\n' >&2
			fi
		fi
		previous_pair_matches || recovery_required
		printf 'rebuild-ao: installation not committed; previous binaries retained/restored\n' >&2
	fi
	rmdir "$lock" || status=1
	# Keep exact old backups and any failed candidate. They are never
	# deleted automatically, including when a process still uses them.
	[[ -z "$app_stage" ]] || printf 'rebuild-ao: app staging/recovery: %s\n' "$app_stage"
	[[ -z "$cli_stage" ]] || printf 'rebuild-ao: CLI staging/recovery: %s\n' "$cli_stage"
	exit "$status"
}
trap finish EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

check_install
# Detect a replacement that ignored the install lock before publishing.
old_cli_id="$(file_id "$cache_bin")"
old_app_id="$(file_id "$installed_app")"
old_cli_digest="$(shasum -a 256 "$cache_bin")"
old_app_digest="$(shasum -a 256 "$installed_app/Contents/Info.plist" "$installed_app/Contents/Resources/daemon/ao")"
previous_pair_matches || fail "could not verify original installation"

# Do not let prepackage overwrite generated resources or rebuild a native
# module used by a development Electron/daemon process.
check_dev_resources_idle() {
	local running resource resource_dir resolved_resource
	running="$(processes)" || fail "could not inspect running processes"
	for resource in daemon tmux wake-helper resources/acp-runtime agent-browser node_modules/better-sqlite3 node_modules/electron .vite; do
		resource_dir="$repo_root/frontend/$resource"
		if has_ref "$running" "$resource_dir/"; then
			fail "a development process is using frontend/$resource; stop it safely before rebuilding"
		fi
		if [[ -d "$resource_dir" ]]; then
			resolved_resource="$(cd "$resource_dir" && pwd -P)" || fail "cannot resolve frontend/$resource"
			if has_ref "$running" "$resolved_resource/" || ! no_open_refs +D "$resolved_resource"; then
				fail "frontend/$resource is active or could not be inspected; stop development safely before rebuilding"
			fi
		fi
	done
}

# A stamped version is meaningful only for a clean, unchanged checkout.
revision="$(git -C "$repo_root" rev-parse --short=12 HEAD)"
[[ "$revision" =~ ^[0-9a-f]{12}$ ]] || fail "could not determine source revision"
source_status="$(git -C "$repo_root" status --porcelain --untracked-files=normal)"
[[ -z "$source_status" ]] ||
	fail "checkout has uncommitted changes; commit or stash before rebuilding"
app_version="$(cd "$repo_root/frontend" && node -p "require('./package.json').version")"
[[ -n "$app_version" ]] || fail "could not determine application version"

app_stage="$(mktemp -d "$app_parent/.ao-rebuild.XXXXXX")"
cli_stage="$(mktemp -d "$(dirname "$cache_bin")/.ao-rebuild.XXXXXX")"
rename_excl="$cli_stage/rename-excl"
[[ "$(go env GOHOSTOS)" == darwin ]] || fail "exclusive rename helper requires macOS"
host_arch="$(go env GOHOSTARCH)"
[[ "$host_arch" == arm64 || "$host_arch" == amd64 ]] || fail "unsupported macOS architecture"
(cd "$repo_root/backend" && GOOS=darwin GOARCH="$host_arch" CGO_ENABLED=0 go build -o "$rename_excl" "$script_dir/rebuild-rename-darwin.go")
verify_rename_support "$app_stage"
verify_rename_support "$cli_stage"
packaged_app="$app_stage/out/Agent Orchestrator-darwin-arm64/$app_name"
packaged_daemon="$packaged_app/Contents/Resources/daemon/ao"

check_dev_resources_idle
printf '==> packaging %s (node: %s)\n' "$app_name" "$node_dir"
(cd "$repo_root/frontend" && AO_LOCAL_REBUILD_OUT_DIR="$app_stage/out" npm run package)
[[ -d "$packaged_app" && ! -L "$packaged_app" && -x "$packaged_daemon" && ! -L "$packaged_daemon" ]] ||
	fail "packaged app or daemon missing at $packaged_app"
[[ "$(plutil -extract CFBundleIdentifier raw -o - "$packaged_app/Contents/Info.plist")" == dev.agent-orchestrator.desktop &&
	"$(plutil -extract CFBundleShortVersionString raw -o - "$packaged_app/Contents/Info.plist")" == "$app_version" ]] ||
	fail "packaged app identity/version mismatch"
bash "$repo_root/frontend/scripts/verify-mac-app-layout.sh" "$packaged_app"
for resource in tmux/bin/tmux wake-helper/ao-wake acp-runtime/node/bin/node; do
	[[ -x "$packaged_app/Contents/Resources/$resource" ]] || fail "missing packaged resource: $resource"
done
[[ -f "$packaged_app/Contents/Resources/acp-runtime/node_modules/@agentclientprotocol/claude-agent-acp/dist/index.js" ]] ||
	fail "missing packaged ACP entrypoint"
printf '==> codesigning with %s\n' "$codesign_identity"
codesign --force --deep --sign "$codesign_identity" "$packaged_app"
codesign --verify --deep --strict "$packaged_app"

# Forge already builds the daemon with the app version and source commit.
# Use the exact signed bytes for the standalone CLI, keeping its existing
# cache path and adjacent resource lookup, rather than a second un-stamped
# daemon-build.sh invocation that would publish to PATH prematurely.
cp -p "$packaged_daemon" "$cli_stage/new-ao"
codesign --verify --strict "$cli_stage/new-ao"
cmp -s "$packaged_daemon" "$cli_stage/new-ao" || fail "staged CLI differs from packaged daemon"
candidate_version="$("$cli_stage/new-ao" version)"
[[ "$candidate_version" == "$app_version commit $revision built "* ]] ||
	fail "staged CLI version does not match packaged source revision"
[[ "$("$packaged_daemon" version)" == "$candidate_version" ]] || fail "CLI and app daemon versions differ"

current_revision="$(git -C "$repo_root" rev-parse --short=12 HEAD)"
source_status="$(git -C "$repo_root" status --porcelain --untracked-files=normal)"
[[ "$current_revision" == "$revision" && -z "$source_status" ]] ||
	fail "checkout changed during packaging"
check_install
previous_pair_matches ||
	fail "installed app or CLI changed during packaging"

running="$(processes)" || fail "could not inspect running processes before replacement"
if has_ref "$running" "$installed_app/Contents/MacOS/"; then
	was_running=1
	quit_requested=1
	printf '==> quitting running app normally\n'
	osascript -e "tell application \"${app_name%.app}\" to quit"
	if wait_old_resources_idle; then :; else
		idle_status=$?
		if [[ "$idle_status" == 1 ]]; then
			fail "app/CLI processes still reference installed files after bounded graceful wait; binaries were not replaced"
		fi
		fail "could not verify graceful shutdown; binaries were not replaced"
	fi
fi
# Do not replace resources if any app child, helper or CLI worker survives.
if ! check_old_resources_idle; then
	fail "app/CLI processes still reference the installed files, or inspection failed; binaries were not replaced"
fi
check_install
previous_pair_matches ||
	fail "installed app or CLI changed before commit"

new_cli_id="$(file_id "$cli_stage/new-ao")"
new_app_id="$(file_id "$packaged_app")"
printf '==> publishing staged CLI and app\n'
publish_started=1
# Each exclusive rename stays on one filesystem; this is recoverable, not a
# cross-path atomic swap. The EXIT trap restores backups on failure/signal.
move_empty "$cache_bin" "$cli_stage/previous-ao" "$old_cli_id"
move_empty "$cli_stage/new-ao" "$cache_bin" "$new_cli_id"
move_empty "$installed_app" "$app_stage/previous.app" "$old_app_id"
move_empty "$packaged_app" "$installed_app" "$new_app_id"
[[ "$(file_id "$cache_bin")" == "$new_cli_id" && "$(file_id "$installed_app")" == "$new_app_id" ]] ||
	fail "published paths do not identify our staged files"
check_install
cmp -s "$cache_bin" "$installed_app/Contents/Resources/daemon/ao" ||
	fail "published CLI and packaged daemon differ"
[[ "$(ao version)" == "$candidate_version" ]] || fail "published PATH CLI does not match candidate"
codesign --verify --deep --strict "$installed_app"

printf '==> launching app\n'
# Apps launched via `open` only see what this script exports: the standard
# proxy variables are the fallback layer of the SCM proxy resolution chain
# ("empty SCM proxy setting → ProxyFromEnvironment" in the daemon). Exactly
# the variables Go honors: HTTP_PROXY/HTTPS_PROXY/NO_PROXY — ALL_PROXY is
# curl semantics and would be dead weight. NO_PROXY must ride along so a
# forwarded HTTPS_PROXY does not also bend intentionally-direct traffic
# (LLM providers) through the proxy.
for proxy_var in HTTPS_PROXY HTTP_PROXY NO_PROXY; do
	if [[ -n "${!proxy_var:-}" ]]; then
		export "${proxy_var}"
	fi
done
open "${installed_app}"
committed=1
printf '==> launch request accepted; old binaries retained for rollback\n'
