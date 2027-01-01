// Inert entry-point tests: every macOS/packaging/process command is a local stub.
// Real filesystem operations exercise the same staged replacement and rollback
// paths, with no installed applications, daemon, provider, or signing keys.
import assert from "node:assert/strict";
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, readlinkSync, readdirSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { spawnSync } from "node:child_process";
import { test } from "node:test";

const rebuildSource = fileURLToPath(new URL("./rebuild-ao.sh", import.meta.url));
const daemonSource = fileURLToPath(new URL("./daemon-build.sh", import.meta.url));
const renameSource = fileURLToPath(new URL("./rebuild-rename-darwin.go", import.meta.url));
const old = "#!/bin/sh\nprintf '%s\\n' 'old-revision'\n";
const candidate = "#!/bin/sh\nprintf '%s\\n' '0.13.0 commit 0123456789ab built 2027-01-01T00:00:00Z'\n";

function write(path, content, mode = 0o600) {
	mkdirSync(dirname(path), { recursive: true });
	writeFileSync(path, content, { mode });
}

function fixture(t, phase = "") {
	const root = mkdtempSync(join(tmpdir(), "ao-rebuild-fixture-"));
	t.after(() => rmSync(root, { recursive: true, force: true }));
	const repo = join(root, "repo");
	const scripts = join(repo, "scripts");
	const home = join(root, "home");
	const cache = join(home, ".cache", "aoagents", "agent-orchestrator");
	const cli = join(cache, "bin", "ao");
	const apps = join(root, "Applications");
	const app = join(apps, "Agent Orchestrator.app");
	const daemon = join(app, "Contents", "Resources", "daemon", "ao");
	const pin = join(home, ".nvm", "versions", "node", "v20.0.0", "bin");
	const bin = join(root, "bin");
	const link = join(bin, "ao");
	const state = join(root, "state");
	mkdirSync(scripts, { recursive: true });
	mkdirSync(pin, { recursive: true });
	mkdirSync(bin, { recursive: true });
	mkdirSync(state, { recursive: true });
	mkdirSync(join(repo, "backend"));
	copyFileSync(rebuildSource, join(scripts, "rebuild-ao.sh"));
	copyFileSync(daemonSource, join(scripts, "daemon-build.sh"));
	copyFileSync(renameSource, join(scripts, "rebuild-rename-darwin.go"));
	write(cli, old, 0o700);
	write(daemon, old, 0o700);
	write(join(app, "Contents", "Info.plist"), "old-plist");
	write(join(state, "old"), old);
	write(join(state, "candidate"), candidate, 0o700);
	write(join(state, "processes"), "");
	write(join(state, "moves"), "0\n");
	write(join(state, "polls"), "0\n");
	symlinkSync(cli, link);
	const sh = (name, body, directory = bin) => write(join(directory, name), "#!/bin/bash\nset -eu\n" + body + "\n", 0o700);
	const common = String.raw`
assert_old() {
	cmp -s "$CLI" "$STATE/old"
	cmp -s "$DAEMON" "$STATE/old"
}
`;
	sh("node", "printf '%s\\n' 0.13.0", pin);
	sh("git", String.raw`
case "$3" in
	rev-parse)
		if [[ "$PHASE" == changed && -f "$STATE/packaged" ]]; then printf '%s\n' 111111111111; else printf '%s\n' 0123456789ab; fi ;;
	status) if [[ "$PHASE" == dirty ]]; then printf '%s\n' ' M source'; fi ;;
	*) exit 95 ;;
esac
`);
	sh("npm", common + String.raw`
assert_old
[[ "$1" == run && "$2" == package ]]
[[ "$AO_LOCAL_REBUILD_OUT_DIR" == "$APPS"/.ao-rebuild.*/out ]]
if [[ "$PHASE" == cli-build ]]; then exit 31; fi
bundle="$AO_LOCAL_REBUILD_OUT_DIR/Agent Orchestrator-darwin-arm64/Agent Orchestrator.app"
res="$bundle/Contents/Resources"
mkdir -p "$res/daemon" "$res/tmux/bin" "$res/wake-helper" "$res/acp-runtime/node/bin" \
	"$res/acp-runtime/node_modules/@agentclientprotocol/claude-agent-acp/dist"
cp "$STATE/candidate" "$res/daemon/ao"
chmod +x "$res/daemon/ao"
printf '%s\n' new-plist > "$bundle/Contents/Info.plist"
for f in tmux/bin/tmux wake-helper/ao-wake acp-runtime/node/bin/node; do
	printf '#!/bin/sh\nexit 0\n' > "$res/$f"
	chmod +x "$res/$f"
done
touch "$res/acp-runtime/node_modules/@agentclientprotocol/claude-agent-acp/dist/index.js"
if [[ "$PHASE" == missing-resource ]]; then rm "$res/wake-helper/ao-wake"; fi
if [[ "$PHASE" == bad-cli-version ]]; then printf '#!/bin/sh\nprintf "wrong-version\\n"\n' > "$res/daemon/ao"; fi
touch "$STATE/packaged"
if [[ "$PHASE" == package ]]; then exit 32; fi
`);
	sh("plutil", String.raw`
[[ -f "$6" ]]
case "$2" in
	CFBundleIdentifier) printf '%s\n' dev.agent-orchestrator.desktop ;;
	CFBundleShortVersionString)
		if [[ "$PHASE" == bad-plist-version ]]; then printf '%s\n' 0.12.0; else printf '%s\n' 0.13.0; fi ;;
	*) exit 96 ;;
esac
`);
	write(join(repo, "frontend", "scripts", "verify-mac-app-layout.sh"), "#!/bin/bash\nset -eu\n[[ -f \"$1/Contents/Info.plist\" ]]\n[[ \"$PHASE\" != layout ]]\n", 0o700);
	sh("codesign", common + String.raw`
case "$*" in *".ao-rebuild."*) assert_old ;; esac
if [[ "$1" == --force && "$PHASE" == sign ]]; then exit 33; fi
if [[ "$1" == --verify && "$PHASE" == verify-signature ]]; then exit 34; fi
`);
	sh("cp", String.raw`
if [[ "$PHASE" == copy && "$*" == *"/new-ao"* ]]; then exit 35; fi
exec /bin/cp "$@"
`);
	sh("mv", common + String.raw`
n="$(cat "$STATE/moves")"
n=$((n + 1))
printf '%s\n' "$n" > "$STATE/moves"
if [[ "$n" == 1 ]]; then assert_old; fi
if [[ "$PHASE" == "move$n" || ( "$PHASE" == reopen-verified && "$n" == 2 ) || ( "$PHASE" == rollback-fail && ( "$n" == 4 || "$n" == 6 ) ) ||
	( "$PHASE" == race-rollback && "$n" == 4 ) ]]; then exit 36; fi
# Emulate kernel no-clobber after an external writer races the shell precheck.
if [[ ( "$PHASE" == race-cli && "$n" == 2 ) || ( "$PHASE" == race-rollback && "$n" == 6 ) ]]; then
	printf '%s\n' foreign > "$2"
fi
if [[ "$PHASE" == race-app && "$n" == 4 ]]; then
	mkdir "$2"
	printf '%s\n' foreign > "$2/foreign"
fi
if [[ "$AO_FIXTURE_EXCLUSIVE" == 1 ]]; then
	[[ ! -e "$2" && ! -L "$2" ]] || exit 75
fi
/bin/mv "$@"
if [[ "$PHASE" == occupied && "$n" == 3 ]]; then
	mkdir "$APP"
	printf '%s\n' unrelated > "$APP/foreign"
fi
if [[ "$PHASE" == interrupt2 && "$n" == 2 ]]; then
	# Signal only our direct synthetic rebuild subprocess, never a daemon.
	kill -TERM "$PPID"
fi
`);
	sh("stat", `exec /usr/bin/stat ${process.platform === "darwin" ? "-f" : "-c"} '%d:%i' "$3"`);
	sh("lsof", String.raw`
if [[ "$PHASE" == lsof-live || ( "$PHASE" == dev-module && "$*" == *"node_modules/better-sqlite3"* ) ]]; then printf '%s\n' 99999; exit 0; fi
if [[ "$PHASE" == lsof-error ]]; then printf 'permission denied\n' >&2; exit 1; fi
exit 1
`);
	sh("ps", String.raw`
[[ "$PHASE" != inspect && ! -f "$STATE/inspection-failed" ]] || exit 2
cat "$STATE/processes"
`);
	sh("osascript", String.raw`
printf '%s\n' quit >> "$STATE/events"
if [[ "$PHASE" == keep-helper ]]; then
	printf '%s\n' "$APP/Contents/Resources/daemon/ao ptyhost" > "$STATE/processes"
elif [[ "$PHASE" == delayed-daemon || "$PHASE" == timeout-daemon ]]; then
	printf '%s\n' "$APP/Contents/Resources/daemon/ao serve" > "$STATE/processes"
elif [[ "$PHASE" == inspection-after-quit ]]; then
	touch "$STATE/inspection-failed"
elif [[ "$PHASE" == foreign-app-after-quit || "$PHASE" == missing-app-after-quit ]]; then
	/bin/mv "$APP" "$STATE/original-app"
	if [[ "$PHASE" == foreign-app-after-quit ]]; then
		mkdir -p "$(dirname "$DAEMON")"
		printf 'foreign-app-daemon\n' > "$DAEMON"
		chmod +x "$DAEMON"
		printf 'foreign-plist\n' > "$APP/Contents/Info.plist"
	fi
	: > "$STATE/processes"
elif [[ "$PHASE" == foreign-cli-after-quit ]]; then
	/bin/mv "$CLI" "$STATE/original-cli"
	printf 'foreign-cli\n' > "$CLI"
	chmod +x "$CLI"
	: > "$STATE/processes"
else
	: > "$STATE/processes"
fi
`);
	sh("sleep", String.raw`
n="$(cat "$STATE/polls")"
n=$((n+1))
printf '%s\n' "$n" > "$STATE/polls"
if [[ "$PHASE" == delayed-daemon && "$n" == 6 ]]; then : > "$STATE/processes"; fi
`);
	sh("open", String.raw`
printf '%s\n' open >> "$STATE/events"
if cmp -s "$DAEMON" "$STATE/candidate"; then
	[[ "$PHASE" != open-fail ]] || exit 37
	if [[ "$PHASE" == open-partial ]]; then
		printf '%s\n' "$APP/Contents/MacOS/ao" > "$STATE/processes"
		exit 38
	fi
fi
`);
	sh("go", String.raw`
case "$*" in
	"env GOEXE") printf '\n' ;;
	"env GOPATH") printf '%s\n' "$HOME/go" ;;
	"env GOHOSTOS") printf '%s\n' darwin ;;
	"env GOHOSTARCH") printf '%s\n' arm64 ;;
	build*)
		if [[ "$3" == */rename-excl ]]; then
			[[ "$4" == */rebuild-rename-darwin.go ]]
			[[ "$PHASE" != go-helper-fail ]] || exit 78
			cat > "$3" <<'RENAME'
#!/bin/bash
set -eu
if [[ "$PHASE" == rename-unsupported ]]; then exit 79; fi
if [[ "$PHASE" == rename-false-success ]]; then exit 0; fi
case "$(basename "$1")" in
	probe-*)
		[[ ! -e "$2" && ! -L "$2" ]] || exit 75
		exec /bin/mv "$1" "$2" ;;
esac
export AO_FIXTURE_EXCLUSIVE=1
exec mv "$@"
RENAME
			chmod +x "$3"
			exit 0
		fi
		printf '%s\n' build >> "$STATE/events"
		if [[ "$PHASE" == daemon-interrupt ]]; then kill -TERM "$PPID"; exit 39; fi
		if [[ "$PHASE" == cli-build ]]; then exit 39; fi
		[[ "$2" == -o && "$3" == "$CLI" ]]
		/bin/cp -p "$STATE/candidate" "$3" ;;
	*) exit 97 ;;
esac
`);
	if (["keep-helper", "quit-success", "delayed-daemon", "timeout-daemon", "inspection-after-quit", "foreign-app-after-quit", "missing-app-after-quit", "foreign-cli-after-quit", "reopen-verified"].includes(phase)) write(join(state, "processes"), app + "/Contents/MacOS/ao\n");
	if (phase === "live-cli") write(join(state, "processes"), cli + " ptyhost\n");
	if (phase === "dev-live") write(join(state, "processes"), repo + "/frontend/daemon/ao serve\n");
	if (phase === "dev-module") write(join(repo, "frontend", "node_modules", "better-sqlite3", "build", "Release", "better_sqlite3.node"), "fake-native-module");
	if (phase === "dev-electron") write(join(state, "processes"), repo + "/frontend/node_modules/electron/dist/Electron.app/Contents/MacOS/Electron\n");
	const env = {
		HOME: home, NVM_DIR: join(home, ".nvm"), PATH: bin + ":/usr/bin:/bin",
		AO_LOCAL_REBUILD_APP_PARENT: apps, PHASE: phase,
		STATE: state, CLI: cli, DAEMON: daemon, APP: app, APPS: apps, AO_FIXTURE_EXCLUSIVE: "0",
	};
	const lock = join(cache, "rebuild-install.lock");
	const run = (script = "rebuild-ao.sh") => spawnSync("/bin/bash", [join(scripts, script)], { env, encoding: "utf8", timeout: 15_000 });
	const read = (file) => readFileSync(file, "utf8");
	const assertOld = () => {
		assert.equal(read(cli), old);
		assert.equal(read(daemon), old);
		assert.equal(read(join(app, "Contents", "Info.plist")), "old-plist");
		assert.equal(readlinkSync(link), cli);
	};
	return { root, repo, cli, app, daemon, apps, state, lock, run, read, assertOld, link };
}

function output(run) { return run.stdout + run.stderr; }

for (const phase of ["cli-build", "package", "missing-resource", "bad-plist-version", "layout", "sign", "verify-signature", "copy", "bad-cli-version", "dirty", "changed", "inspect", "dev-live", "live-cli", "keep-helper", "lsof-live", "lsof-error", "dev-module", "dev-electron", "go-helper-fail", "rename-unsupported", "rename-false-success", "inspection-after-quit"]) {
	test("old CLI and app survive " + phase, (t) => {
		const f = fixture(t, phase);
		const r = f.run();
		assert.notEqual(r.status, 0, output(r));
		f.assertOld();
		assert.equal(f.read(join(f.state, "moves")), "0\n", output(r));
		assert.equal(existsSync(f.lock), false, output(r));
	});
}

for (const phase of ["move1", "move2", "move3", "move4", "interrupt2", "open-fail"]) {
	test("rollback restores both old binaries after " + phase, (t) => {
		const f = fixture(t, phase);
		const r = f.run();
		assert.notEqual(r.status, 0, output(r));
		f.assertOld();
		assert.equal(existsSync(f.lock), false, output(r));
	});
}

test("gracefully quitting app allows a delayed daemon to finish naturally", t => {
	const f = fixture(t, "delayed-daemon");
	const r = f.run();
	assert.equal(r.status, 0, output(r));
	assert.equal(f.read(f.cli), candidate);
	assert.equal(f.read(f.daemon), candidate);
	assert.equal(f.read(join(f.state, "polls")), "6\n");
	assert.equal(f.read(join(f.state, "events")), "quit\nopen\n");
	assert.equal(existsSync(f.lock), false);
});

test("bounded daemon wait preserves old pair and never reopens with live resources", t => {
	const f = fixture(t, "timeout-daemon");
	const r = f.run();
	assert.notEqual(r.status, 0, output(r));
	assert.match(output(r), /bounded graceful wait/);
	f.assertOld();
	assert.equal(f.read(join(f.state, "polls")), "15\n");
	assert.equal(f.read(join(f.state, "moves")), "0\n");
	assert.equal(f.read(join(f.state, "events")), "quit\n");
	assert.equal(existsSync(f.lock), false);
});

for (const phase of ["race-cli", "race-app", "race-rollback"]) {
	test("exclusive rename preserves destination created after shell precheck: " + phase, t => {
		const f = fixture(t, phase);
		const r = f.run();
		assert.notEqual(r.status, 0, output(r));
		assert.match(output(r), /rollback incomplete/);
		assert.equal(existsSync(f.lock), true);
		if (phase === "race-app") {
			assert.equal(f.read(join(f.app, "foreign")), "foreign\n");
			assert.equal(f.read(f.cli), old);
			assert.ok(readdirSync(f.apps).some(name => name.startsWith(".ao-rebuild.") && existsSync(join(f.apps, name, "previous.app"))));
			assert.deepEqual(readdirSync(f.app), ["foreign"]);
		} else {
			assert.equal(f.read(f.cli), "foreign\n");
			assert.equal(f.read(f.daemon), old);
			assert.ok(readdirSync(dirname(f.cli)).some(name => name.startsWith(".ao-rebuild.") && existsSync(join(dirname(f.cli), name, "previous-ao"))));
		}
	});
}

test("verified rollback may safely reopen a normally quit original app", t => {
	const f = fixture(t, "reopen-verified");
	const r = f.run();
	assert.notEqual(r.status, 0, output(r));
	f.assertOld();
	assert.match(output(r), /previous binaries retained\/restored/);
	assert.equal(f.read(join(f.state, "events")), "quit\nopen\n");
	assert.equal(existsSync(f.lock), false);
});

// A concurrent external writer can race even before the first publish
// rename. No backup being present is not evidence that the old pair survived.
for (const phase of ["foreign-app-after-quit", "missing-app-after-quit", "foreign-cli-after-quit"]) {
	test("zero-move precommit external replacement retains recovery lock: " + phase, t => {
		const f = fixture(t, phase);
		const r = f.run();
		assert.notEqual(r.status, 0, output(r));
		assert.match(output(r), /previous pair could not be verified/);
		assert.doesNotMatch(output(r), /previous binaries retained\/restored/);
		assert.equal(f.read(join(f.state, "moves")), "0\n");
		assert.equal(f.read(join(f.state, "events")), "quit\n");
		assert.equal(existsSync(f.lock), true);
		if (phase === "foreign-cli-after-quit") {
			assert.equal(f.read(f.cli), "foreign-cli\n");
			assert.equal(f.read(join(f.state, "original-cli")), old);
			assert.equal(f.read(f.daemon), old);
		} else {
			assert.equal(f.read(f.cli), old);
			assert.equal(f.read(join(f.state, "original-app", "Contents", "Resources", "daemon", "ao")), old);
			if (phase === "foreign-app-after-quit") {
				assert.equal(f.read(f.daemon), "foreign-app-daemon\n");
				assert.equal(f.read(join(f.app, "Contents", "Info.plist")), "foreign-plist\n");
			} else {
				assert.equal(existsSync(f.app), false);
			}
		}
	});
}

test("failed rollback retains recovery and lock, restores independent app", t => {
	const f = fixture(t, "rollback-fail");
	const r = f.run();
	assert.notEqual(r.status, 0, output(r));
	assert.match(output(r), /rollback incomplete/);
	assert.equal(existsSync(f.lock), true);
	assert.equal(f.read(f.daemon), old);
	assert.ok(readdirSync(dirname(f.cli)).some(name => name.startsWith(".ao-rebuild.") && existsSync(join(dirname(f.cli), name, "previous-ao"))));
});

test("unknown concurrent app is never moved aside during rollback", t => {
	const f = fixture(t, "occupied");
	const r = f.run();
	assert.notEqual(r.status, 0, output(r));
	assert.match(output(r), /rollback incomplete/);
	assert.equal(existsSync(f.lock), true);
	assert.equal(f.read(f.cli), old);
	assert.equal(f.read(join(f.app, "foreign")), "unrelated\n");
	assert.ok(readdirSync(f.apps).some(name => name.startsWith(".ao-rebuild.") && existsSync(join(f.apps, name, "previous.app", "Contents", "Resources", "daemon", "ao"))));
});

test("partial launch is not killed or blindly rolled back", t => {
	const f = fixture(t, "open-partial");
	const r = f.run();
	assert.notEqual(r.status, 0, output(r));
	assert.match(output(r), /live resources or failed inspection prevent safe rollback/);
	assert.equal(existsSync(f.lock), true);
	assert.equal(f.read(f.cli), candidate);
	assert.equal(f.read(f.daemon), candidate);
	assert.ok(readdirSync(f.apps).some(name => name.startsWith(".ao-rebuild.") && existsSync(join(f.apps, name, "previous.app"))));
	assert.ok(readdirSync(dirname(f.cli)).some(name => name.startsWith(".ao-rebuild.") && existsSync(join(dirname(f.cli), name, "previous-ao"))));
	assert.equal(f.read(join(f.state, "events")), "open\n");
});

for (const phase of ["", "quit-success"]) {
	test("successful staged rebuild " + phase, t => {
		const f = fixture(t, phase);
		const r = f.run();
		assert.equal(r.status, 0, output(r));
		assert.equal(f.read(f.cli), candidate);
		assert.equal(f.read(f.daemon), candidate);
		assert.equal(readlinkSync(f.link), f.cli);
		assert.equal(existsSync(f.lock), false);
		assert.equal(f.read(join(f.state, "moves")), "4\n");
		assert.equal(f.read(join(f.state, "events")), phase ? "quit\nopen\n" : "open\n");
		assert.ok(readdirSync(f.apps).some(name => name.startsWith(".ao-rebuild.") && existsSync(join(f.apps, name, "previous.app"))));
		assert.ok(readdirSync(dirname(f.cli)).some(name => name.startsWith(".ao-rebuild.") && f.read(join(dirname(f.cli), name, "previous-ao")) === old));
	});
}

test("both installers refuse an existing lock", t => {
	const f = fixture(t);
	mkdirSync(f.lock);
	for (const script of ["rebuild-ao.sh", "daemon-build.sh"]) {
		const r = f.run(script);
		assert.notEqual(r.status, 0, output(r));
		assert.match(output(r), /install\/rebuild is active/i);
		f.assertOld();
		assert.equal(existsSync(f.lock), true);
		assert.equal(existsSync(join(f.state, "events")), false);
	}
});

test("standalone daemon-build releases lock on trapped signal", t => {
	const f = fixture(t, "daemon-interrupt");
	const r = f.run("daemon-build.sh");
	assert.notEqual(r.status, 0, output(r));
	assert.equal(existsSync(f.lock), false);
	f.assertOld();
});

test("nonstandard CLI ownership is refused before package", t => {
	const f = fixture(t);
	rmSync(f.link);
	write(f.link, old, 0o700);
	const r = f.run();
	assert.notEqual(r.status, 0, output(r));
	assert.match(output(r), /standard daemon-build cache link/);
	assert.equal(f.read(f.cli), old);
	assert.equal(f.read(f.daemon), old);
	assert.equal(existsSync(f.lock), false);
	assert.equal(f.read(join(f.state, "moves")), "0\n");
});
