#!/usr/bin/env python3
"""Wrap an existing, native build:host artifact with provenance and license.
Never builds, deploys or publishes. Never extracts untrusted paths to disk.
"""
import argparse
import gzip
import hashlib
import io
import json
import posixpath
import re
import tarfile
from pathlib import Path

PLATFORMS = {"darwin-arm64", "linux-x64"}
REQUIRED = {
    "resources/daemon/ao": True,
    "resources/acp-runtime/node/bin/node": True,
    "resources/acp-runtime/node/LICENSE": False,
    "resources/acp-runtime/node_modules/@agentclientprotocol/claude-agent-acp/dist/index.js": False,
    "resources/tmux/bin/tmux": True,
    **{f"resources/tmux/licenses/{n}.txt": False for n in ("tmux", "libevent", "ncurses", "utf8proc")},
}

def valid_member(member):
    name = member.name.rstrip("/")
    if name != "resources" and not name.startswith("resources/"):
        raise ValueError(f"outside resources: {name}")
    if posixpath.normpath(name) != name or ".." in name.split("/"):
        raise ValueError(f"unsafe archive path: {name}")
    if member.issym():
        target = posixpath.normpath(posixpath.join(posixpath.dirname(name), member.linkname))
        if posixpath.isabs(member.linkname) or not target.startswith("resources/"):
            raise ValueError(f"unsafe symlink: {name}")
    elif not (member.isfile() or member.isdir()):
        raise ValueError(f"unsupported archive member: {name}")
    return name

def added_file(out, name, data, mode=0o644):
    info = tarfile.TarInfo(name)
    info.size = len(data)
    info.mode = mode
    out.addfile(info, io.BytesIO(data))

def pack(source, destination, manifest, license_text, wrapper):
    if not re.fullmatch(r"[a-f0-9]{40}", manifest["source_sha"]) or not re.fullmatch(r"[a-f0-9]{40}", manifest["packaging_sha"]):
        raise ValueError("full source and packaging SHAs required")
    if not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", manifest["version"]) or manifest["platform"] not in PLATFORMS:
        raise ValueError("unsupported version or platform")
    if b"Apache License" not in license_text or b"Version 2.0" not in license_text:
        raise ValueError("missing repository Apache-2.0 license")
    if wrapper.count(b"@SUPERAO_RESOURCES@") != 1:
        raise ValueError("launcher template must have exactly one resource placeholder")
    with tarfile.open(fileobj=source, mode="r:gz") as src:
        members = src.getmembers()
        by_name = {}
        for member in members:
            name = valid_member(member)
            if name in by_name:
                raise ValueError(f"duplicate archive path: {name}")
            by_name[name] = member
        if "resources" not in by_name or not by_name["resources"].isdir():
            raise ValueError("resources must be a directory")
        # No writes to files nested behind a symlink.
        for name in by_name:
            parent = posixpath.dirname(name)
            while parent and parent != "resources":
                if parent in by_name and by_name[parent].issym():
                    raise ValueError(f"archive member under symlink: {name}")
                parent = posixpath.dirname(parent)
        for name, executable in REQUIRED.items():
            member = by_name.get(name)
            if member is None or not member.isfile() or member.size == 0 or (executable and not member.mode & 0o111):
                raise ValueError(f"required package content missing/invalid: {name}")
        with gzip.GzipFile(fileobj=destination, mode="wb", mtime=0) as compressed:
            with tarfile.open(fileobj=compressed, mode="w", format=tarfile.PAX_FORMAT) as out:
                for member in members:
                    # Do not preserve local build-machine ownership.
                    member.uid = member.gid = member.mtime = 0
                    member.uname = member.gname = ""
                    member.pax_headers = {}
                    member.mode &= 0o777
                    out.addfile(member, src.extractfile(member) if member.isfile() else None)
                added_file(out, "LICENSE", license_text)
                added_file(out, "superao-wrapper.sh.in", wrapper)
                added_file(out, "release-manifest.json", (json.dumps(manifest, sort_keys=True, indent=2) + "\n").encode())

def main():
    p = argparse.ArgumentParser()
    p.add_argument("--input", type=Path, required=True)
    p.add_argument("--output", type=Path, required=True)
    p.add_argument("--license", type=Path, required=True)
    p.add_argument("--wrapper", type=Path, required=True)
    p.add_argument("--source-sha", required=True)
    p.add_argument("--packaging-sha", required=True)
    p.add_argument("--version", required=True)
    p.add_argument("--platform", choices=sorted(PLATFORMS), required=True)
    args = p.parse_args()
    manifest = {"source_repository": "axisrow/agent-orchestrator", "source_sha": args.source_sha, "packaging_sha": args.packaging_sha, "version": args.version, "platform": args.platform, "license": "Apache-2.0"}
    # Path name is version-independent because the enclosing future GitHub Release tag is immutable.
    if args.output.name != f"superao-host-{args.platform}.tar.gz":
        p.error("unexpected output name")
    if args.input.resolve() == args.output.resolve():
        p.error("input and output must differ")
    with args.input.open("rb") as src, args.output.open("xb") as dst:
        pack(src, dst, manifest, args.license.read_bytes(), args.wrapper.read_bytes())
    digest = hashlib.sha256()
    with args.output.open("rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            digest.update(chunk)
    sidecar = args.output.with_name(args.output.name + ".sha256")
    with sidecar.open("x", encoding="ascii") as f:
        f.write(f"{digest.hexdigest()}  {args.output.name}\n")
    print(sidecar.read_text(), end="")

if __name__ == "__main__":
    main()
