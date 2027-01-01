"""Offline Scoop contract for #786. Never download, install or execute a bundle."""

import hashlib
import io
import json
import unittest
import zipfile

ASSET = "ao-host-windows-x64.zip"
VERSION = "0.0.0-fixture"
DAEMON = "resources/daemon/ao.exe"
NODE = "resources/acp-runtime/node/node.exe"
ADAPTER = "resources/acp-runtime/node_modules/@agentclientprotocol/claude-agent-acp/dist/index.js"
REQUIRED = (DAEMON, NODE, ADAPTER)
HOLD = "throw 'HOLD: fixture only. Windows x64 release verification required.'"

# Keep the quoted invocation and argument forwarding from #771's install.ps1.
# Scoop owns the version directory and shim. Never write the existing ao.cmd.
LAUNCHER = [
    "@echo off",
    "setlocal DisableDelayedExpansion",
    "if not defined USERPROFILE exit /b 1",
    r'set "AO_DATA_DIR=%USERPROFILE%\.ao\superao"',
    r'set "AO_RUN_FILE=%AO_DATA_DIR%\running.json"',
    'set "AO_PORT=3002"',
    r'"%~dp0resources\daemon\ao.exe" %*',
    "exit /b %errorlevel%",
]


def fixture_zip(entries=REQUIRED):
    buffer = io.BytesIO()
    with zipfile.ZipFile(buffer, "w") as archive:
        for path in entries:
            archive.writestr(zipfile.ZipInfo(path), b"synthetic " + path.encode())
    return buffer.getvalue()


def fixture_manifest(bundle, expected_sha256):
    if hashlib.sha256(bundle).hexdigest() != expected_sha256:
        raise ValueError("SHA-256 mismatch")
    with zipfile.ZipFile(io.BytesIO(bundle)) as archive:
        files = {}
        for entry in archive.infolist():
            path = entry.filename.replace("\\", "/").lower()
            parts = path.split("/")
            if "tmux" in parts or parts[-1] in {"tmux.exe", "wsl.exe"}:
                raise ValueError("unexpected tmux or WSL dependency")
            if path in files:
                raise ValueError(f"duplicate Windows path: {path}")
            files[path] = entry.file_size
        for path in REQUIRED:
            if not files.get(path):
                raise ValueError(f"missing or empty {path}")

    # This is deliberately unreachable. No real release input or output mode.
    return {
        "version": VERSION,
        "description": "Headless Windows CLI (offline fixture only)",
        "homepage": "https://github.com/axisrow/agent-orchestrator",
        "license": "Apache-2.0",
        "architecture": {
            "64bit": {
                "url": f"https://fixture.invalid/{VERSION}/{ASSET}",
                "hash": expected_sha256,
                "pre_install": [
                    HOLD,
                    "$launcher = Join-Path $dir 'superao.cmd'",
                    "if (Test-Path -LiteralPath $launcher) { throw 'Launcher already exists' }",
                    "@(",
                    *["    '" + line.replace("'", "''") + "'" for line in LAUNCHER],
                    ") | Set-Content -LiteralPath $launcher -Encoding Ascii",
                ],
                "bin": "superao.cmd",
            }
        },
    }


class ScoopFixtureTest(unittest.TestCase):
    def test_superao_manifest(self):
        bundle = fixture_zip()
        digest = hashlib.sha256(bundle).hexdigest()
        manifest = json.loads(json.dumps(fixture_manifest(bundle, digest)))
        self.assertEqual(set(manifest), {"version", "description", "homepage", "license", "architecture"})
        self.assertEqual(set(manifest["architecture"]), {"64bit"})
        target = manifest["architecture"]["64bit"]
        self.assertEqual(set(target), {"url", "hash", "bin", "pre_install"})
        self.assertEqual(target["url"], f"https://fixture.invalid/{manifest['version']}/ao-host-windows-x64.zip")
        self.assertEqual(target["hash"], digest)
        self.assertEqual(target["bin"], "superao.cmd")
        script = target["pre_install"]
        self.assertTrue(script[0].startswith("throw 'HOLD:"))
        self.assertIn("Test-Path -LiteralPath $launcher", script[2])
        launcher = "\n".join(script)
        self.assertIn("setlocal DisableDelayedExpansion", launcher)
        self.assertIn(r'AO_DATA_DIR=%USERPROFILE%\.ao\superao"', launcher)
        self.assertIn(r'AO_RUN_FILE=%AO_DATA_DIR%\running.json"', launcher)
        self.assertIn('AO_PORT=3002"', launcher)
        self.assertIn(r'"%~dp0resources\daemon\ao.exe" %*', launcher)
        self.assertIn("exit /b %errorlevel%", launcher)

    def test_tampering_fails_before_zip_parsing(self):
        digest = hashlib.sha256(fixture_zip()).hexdigest()
        with self.assertRaisesRegex(ValueError, "SHA-256 mismatch"):
            fixture_manifest(b"corrupt", digest)

    def test_reject_incomplete_or_wrong_platform(self):
        for missing in REQUIRED:
            with self.subTest(missing=missing):
                bundle = fixture_zip(path for path in REQUIRED if path != missing)
                with self.assertRaisesRegex(ValueError, "missing or empty"):
                    fixture_manifest(bundle, hashlib.sha256(bundle).hexdigest())
        bundle = fixture_zip((*REQUIRED, DAEMON.upper()))
        with self.assertRaisesRegex(ValueError, "duplicate Windows path"):
            fixture_manifest(bundle, hashlib.sha256(bundle).hexdigest())
        for extra in ("resources/tmux/bin/tmux", "resources/WSL.exe"):
            with self.subTest(extra=extra):
                bundle = fixture_zip((*REQUIRED, extra))
                with self.assertRaisesRegex(ValueError, "unexpected"):
                    fixture_manifest(bundle, hashlib.sha256(bundle).hexdigest())


if __name__ == "__main__":
    unittest.main()
