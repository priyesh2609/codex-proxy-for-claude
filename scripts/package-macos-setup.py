#!/usr/bin/env python3
"""Assemble the reviewed Mac installer without reading credentials or runtime data.

Gateway files come from a local Git commit, never a recursive checkout copy.
Installer files come from the explicit allowlist below; their hashes are recorded.
Packaging is offline and does not build, install, or start anything.
"""
import argparse
import hashlib
import io
import json
import os
from pathlib import Path, PurePosixPath
import stat
import subprocess
import tarfile

NAME = "codex-gateway-mac-setup"
SETUP_FILES = (
    "setup.sh", "lib/install.sh", "lib/setup_helpers.py",
    "RUNBOOK.md", "TEST-RESULTS.md", "payload/routing-policy.md",
    "tests/test_helpers.py", "tests/test_shell.py", "tests/test_install_flow.py",
)
ROUTER_FILES = (
    ".claude-plugin/plugin.json", "hooks/hooks.json", "hooks/register.ts",
    "hooks/policy.ts", "hooks/commands.ts", "types/index.d.ts", "README.md",
    "LICENSE", "test-policy.ts", "policy.test.ts", "routing.test.ts", "commands.test.ts",
)
EXCLUDED_NOTE = "docs/superpowers/reviews/2026-09-18-phase0-prelive-review.md"
FORBIDDEN_NAMES = {"auth.json", "credentials.key", "signature.key", "settings.json", "client-key.txt"}
FORBIDDEN_SUFFIXES = (".db", ".db-wal", ".db-shm", ".sqlite", ".log", ".pyc", ".auth.json")


def digest(data):
    return hashlib.sha256(data).hexdigest()


def checked_path(root, relative):
    """Reject tools -> elsewhere even when tools/macos-setup itself is real."""
    if any(parent.is_symlink() for parent in root.parents):
        raise ValueError("symlink in installer input ancestor: " + relative)
    current = root
    for part in ("", *PurePosixPath(relative).parts):
        if part:
            current = current / part
        if current.is_symlink():
            raise ValueError("symlink in installer input: " + relative)
    if not current.is_file() or current.stat().st_nlink != 1:
        raise ValueError("installer input is not a singly linked regular file: " + relative)
    return current


def git(repo, *args):
    result = subprocess.run(["git", "-C", str(repo), *args], stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if result.returncode:
        raise ValueError("local Git source/ref could not be read")
    return result.stdout


def source_files(repo, ref):
    if not ref or ref.startswith("-"):
        raise ValueError("expected a local commit reference")
    commit = git(repo, "rev-parse", "--verify", "--end-of-options", ref + "^{commit}").decode().strip()
    exported = git(repo, "archive", "--format=tar", commit)
    files, excluded = {}, []
    with tarfile.open(fileobj=io.BytesIO(exported), mode="r:") as archive:
        for member in archive:
            path = PurePosixPath(member.name)
            if path.is_absolute() or ".." in path.parts:
                raise ValueError("unsafe committed path")
            if member.isdir():
                continue
            if not member.isfile():
                raise ValueError("source archive contains a link or special entry: " + member.name)
            data = archive.extractfile(member).read()
            if member.name.startswith("tools/macos-setup/"):
                reason = "installer sources are packaged separately; do not nest a second installer"
            elif member.name == EXCLUDED_NOTE:
                reason = "historical host-auth-path review; not needed by portable installation"
            else:
                reason = None
            if reason:
                excluded.append({"path": member.name, "sha256": digest(data), "reason": reason})
                continue
            if any(part in (".git", "data", "dist", "__pycache__") for part in path.parts) or path.name in FORBIDDEN_NAMES or path.name.endswith(FORBIDDEN_SUFFIXES):
                raise ValueError("runtime-like path in committed source: " + member.name)
            files["payload/gateway/" + member.name] = (data, member.mode & 0o777)
    if "payload/gateway/go.mod" not in files or "payload/gateway/scripts/proxyctl.sh" not in files:
        raise ValueError("selected commit does not contain the gateway installer prerequisites")
    return commit, files, excluded


def build_package(repo, setup, output, ref="HEAD"):
    repo, setup, output = Path(repo), Path(setup), Path(output)
    if not output.is_absolute():
        raise ValueError("output must be an absolute new directory")
    if output.exists() or output.is_symlink():
        raise FileExistsError("output already exists; choose a new directory")
    if any(p.is_symlink() for p in (output.parent, *output.parents)):
        raise ValueError("output parents must not be symlinks")
    commit, files, excluded = source_files(repo, ref)
    setup_hashes = {}
    for name in (*SETUP_FILES, *("payload/agent-model-router/" + name for name in ROUTER_FILES)):
        source = checked_path(setup, name)
        data = source.read_bytes()
        files[name] = (data, stat.S_IMODE(source.stat().st_mode))
        setup_hashes[name] = digest(data)
    provenance = {
        "format": 1,
        "gateway_commit": commit,
        "gateway_source": "local git archive of the resolved commit; no Git history or untracked files",
        "gateway_exclusions": excluded,
        "installer_source": "explicitly allowlisted working-tree files; exact content hashes below",
        "installer_sha256": setup_hashes,
        "security": "No runtime directories or credential files are read. Checksums detect corruption, not replacement of both package and checksum.",
    }
    files["SOURCE-PROVENANCE.json"] = ((json.dumps(provenance, indent=2) + "\n").encode(), 0o644)
    manifest = {"format": 1, "files": {name: digest(data) for name, (data, _) in sorted(files.items())}}
    files["manifest.json"] = ((json.dumps(manifest, indent=2) + "\n").encode(), 0o644)
    # Validate everything before creating output. If output already has one
    # operator file, mkdir refuses rather than replacing that file or its folder.
    output.mkdir(parents=True, exist_ok=False)
    package = output / NAME
    package.mkdir()
    for name, (data, mode) in sorted(files.items()):
        target = package / name
        target.parent.mkdir(parents=True, exist_ok=True)
        with target.open("xb") as handle:
            handle.write(data)
        target.chmod(mode)
    archive = output / (NAME + ".tar.gz")
    def normalize(info):
        info.uid = info.gid = 0
        info.uname = info.gname = ""
        info.pax_headers = {}
        info.mtime = 0
        return info
    with tarfile.open(archive, "x:gz") as tar:
        tar.add(package, arcname=NAME, filter=normalize)
    checksum = digest(archive.read_bytes())
    archive.with_name(archive.name + ".sha256").write_text(checksum + "  " + archive.name + "\n")
    return package


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", required=True, type=Path, help="absolute path to a new output directory")
    parser.add_argument("--ref", default="HEAD", help="local gateway commit reference (default: HEAD)")
    args = parser.parse_args()
    repo = Path(__file__).resolve().parents[1]
    try:
        package = build_package(repo, repo / "tools/macos-setup", args.output, args.ref)
    except (ValueError, OSError, tarfile.TarError) as error:
        parser.exit(1, "Packaging refused: " + str(error) + "\n")
    print("Package: " + str(package))
    print("Archive: " + str(package.parent / (NAME + ".tar.gz")))
    print("No installation or service changes performed.")


if __name__ == "__main__":
    main()
