#!/usr/bin/env python3
"""Publish an ACR package from a branch push, the way the fleet publisher does.

Called by .github/workflows/publish-from-branch.yml from the repository root.
Translated fleet callers (`acr migrate tessl-plugin --acr-only`) keep their
branch trigger, so this script performs the fleet's auto-bump in one run:
pre-publish gate, version bump, optional CHANGELOG stamp, commit-back, an
immutable tag on that exact commit, then `acr publish`.

Environment: GITHUB_SHA, GITHUB_REF_TYPE, GITHUB_REF_NAME, STAMP_CHANGELOG
("true" or "false") and PRE_PUBLISH_SCRIPT (empty for none). `git` and `acr`
come from PATH; `acr publish` reads GH_TOKEN. Output is one JSON line
{"commit", "tag", "version"} on stdout; diagnostics go to stderr. Every
refusal exits 1 before the first remote write (the branch push).

Stamp logic is ported from jbaruch/coding-policy skills/release/stamp-changelog.py
at 5e7207acfb770758c0a703bd321266de8f226892 (sha256
b98700adad08e5c930ca3bb0de1f337240fc1a846909d80eba473a068e0f5973). The
registry query is replaced by the latest canonical v* tag, which every ACR
release has, and the stamp and bump share one bookkeeping commit.
"""
from __future__ import annotations

import json
import os
import re
import subprocess
import sys
from datetime import datetime, timezone
from pathlib import Path
from typing import Dict, List, Optional, Tuple, cast

MANIFEST = "agent-plugin.yaml"
CHANGELOG = "CHANGELOG.md"
BOT = "github-actions[bot]"
BOT_EMAIL = "github-actions[bot]@users.noreply.github.com"
# Fleet bookkeeping files: the stamp and bump commits touch only these.
BOOKKEEPING = {".tessl-plugin/plugin.json", "tile.json", MANIFEST, CHANGELOG}
_TAG_RE = re.compile(r"^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$")
_MANIFEST_VERSION_RE = re.compile(
    r"^(version:[ \t]*)([\"']?)([0-9]+\.[0-9]+\.[0-9]+)(\2[ \t]*(?:#.*)?)$", re.MULTILINE)
_H2_RE = re.compile(r"^## ")
_ENTRY_RE = re.compile(r"^### ")
_MERGE_RE = re.compile(r"^Merge pull request #(\d+) from \S+$")


class Refusal(Exception):
    """A condition the run cannot prove; nothing remote has changed."""


def git(*args: str, env: Optional[Dict[str, str]] = None) -> str:
    proc = subprocess.run(["git", *args], capture_output=True, text=True, env=env)
    if proc.returncode != 0:
        raise RuntimeError(f"git {' '.join(args)} failed (exit {proc.returncode}): "
                           f"{proc.stderr.strip() or 'no diagnostic'}")
    return proc.stdout


def parse(version: str) -> Tuple[int, int, int]:
    major, minor, patch = (int(part) for part in version.split("."))
    return major, minor, patch


def target_version(manifest: str, tags: List[str]) -> str:
    """Fleet compute_target_version with the latest canonical v* tag as registry."""
    released = [parse(tag[1:]) for tag in tags if _TAG_RE.match(tag)]
    if not released:
        return manifest
    latest = max(released)
    if parse(manifest) > latest:
        return manifest
    return f"{latest[0]}.{latest[1]}.{latest[2] + 1}"


def _first_unheaded(lines: List[str]) -> Optional[int]:
    for i, line in enumerate(lines):
        if _H2_RE.match(line):
            return None
        if _ENTRY_RE.match(line):
            return i
    return None


def stamp_changelog(text: str, version: str, date: str, changes: List[str]) -> Tuple[str, bool]:
    """Ported unchanged: head un-headed `### ` blocks, else list the changes."""
    lines = text.splitlines()
    unheaded = _first_unheaded(lines)
    if unheaded is None and not changes:
        return text, False
    heading = f"## {version} — {date}"
    if unheaded is not None:
        at, block = unheaded, [heading, ""]
    else:
        at = next((i for i, ln in enumerate(lines) if _H2_RE.match(ln)), len(lines))
        block = [heading, ""] + [f"- {change}" for change in changes]
        if at < len(lines):
            block.append("")
        if at > 0 and lines[at - 1].strip():
            block.insert(0, "")
    new_text = "\n".join(lines[:at] + block + lines[at:])
    if text.endswith("\n"):
        new_text += "\n"
    return new_text, True


def merged_changes() -> List[str]:
    """First-parent commits after the newest bookkeeping commit, oldest first."""
    base = None
    for line in git("log", "--first-parent", "--format=%H%x09%an", "HEAD").splitlines():
        sha, _, author = line.partition("\t")
        if author != BOT:
            continue
        out = git("diff-tree", "-z", "--no-commit-id", "--name-only", "-r", "--root", sha)
        paths = {path for path in out.split("\0") if path}
        if paths and paths <= BOOKKEEPING:
            base = sha
            break
    span = [f"{base}..HEAD"] if base else ["-1", "HEAD"]
    changes: List[str] = []
    for record in git("log", "--first-parent", "--reverse", "--format=%s%x00%b%x1e", *span).split("\x1e"):
        record = record.strip("\n")
        if not record:
            continue
        subject, _, body = record.partition("\0")
        merge = _MERGE_RE.match(subject)
        title = next((ln.strip() for ln in body.splitlines() if ln.strip()), "")
        changes.append(f"{title} (#{merge.group(1)})" if merge and title else subject)
    return changes


def dirty() -> List[str]:
    return git("status", "--porcelain=v1", "--untracked-files=all").splitlines()


def acr(*args: str) -> Dict[str, object]:
    proc = subprocess.run(["acr", *args, "--json"], capture_output=True, text=True)
    sys.stderr.write(proc.stderr)
    try:
        envelope: Dict[str, object] = json.loads(proc.stdout)
    except json.JSONDecodeError:
        envelope = {}
    if proc.returncode != 0 or envelope.get("ok") is not True:
        raise RuntimeError(f"acr {' '.join(args)} failed (exit {proc.returncode}): {proc.stdout.strip()}")
    return envelope


def prepare(env: Dict[str, str]) -> Tuple[str, str, str]:
    """Run every check and local write; return (ref, version, name). No remote writes."""
    ref_type, ref, source = env.get("GITHUB_REF_TYPE", ""), env.get("GITHUB_REF_NAME", ""), env.get("GITHUB_SHA", "")
    if ref_type != "branch" or not ref:
        raise Refusal(f"ref type {ref_type!r} is not a branch; ACR publishes only the committed manifest, so run this workflow from a branch push")
    git("fetch", "--quiet", "origin", f"+refs/heads/{ref}:refs/remotes/origin/{ref}", "+refs/tags/*:refs/tags/*")
    head = git("rev-parse", "HEAD").strip()
    tip = git("rev-parse", f"refs/remotes/origin/{ref}").strip()
    if not (head == source == tip):
        raise Refusal(f"checkout {head} is not the run commit {source} at the tip {tip} of {ref}; a newer push supersedes this run")
    manifest = Path(MANIFEST)
    if not manifest.is_file():
        raise Refusal(f"{MANIFEST} is missing at the repository root")
    text = manifest.read_text()
    versions = _MANIFEST_VERSION_RE.findall(text)
    if len(versions) != 1:
        raise Refusal(f"{MANIFEST} must contain exactly one top-level version: X.Y.Z line")
    if dirty():
        raise Refusal("the checkout has uncommitted changes before the pre-publish gate")
    script = env.get("PRE_PUBLISH_SCRIPT", "")
    if script:
        # The fleet gate step received no token; neither does this one.
        gate_env = {key: value for key, value in env.items() if key not in ("GH_TOKEN", "GITHUB_TOKEN")}
        if subprocess.run(["bash", script], env=gate_env).returncode != 0:
            raise Refusal(f"pre-publish script {script} failed")
        changed = dirty()
        if changed:
            raise Refusal("pre-publish script changed tracked or unignored files, which ACR would not publish: " + ", ".join(line[3:] for line in changed))
    version = target_version(versions[0][2], git("tag", "--list", "v*").split())
    manifest.write_text(_MANIFEST_VERSION_RE.sub(lambda m: m[1] + m[2] + version + m[4], text))
    if env.get("STAMP_CHANGELOG") == "true":
        changelog = Path(CHANGELOG)
        if not changelog.is_file():
            raise Refusal(f"stamp-changelog is enabled but {CHANGELOG} is missing")
        if git("rev-parse", "--is-shallow-repository").strip() == "true":
            raise Refusal("the checkout is shallow; check out with fetch-depth: 0")
        old = changelog.read_text()
        changes = [] if _first_unheaded(old.splitlines()) is not None else merged_changes()
        date = datetime.now(timezone.utc).date().isoformat()
        new, changed_log = stamp_changelog(old, version, date, changes)
        if changed_log:
            changelog.write_text(new)
    result = acr("validate", ".").get("result")
    fields: Dict[str, object] = cast(Dict[str, object], result) if isinstance(result, dict) else {}
    if fields.get("version") != version:
        raise Refusal(f"acr validate did not report the computed version {version}: {result!r}")
    return ref, version, str(fields.get("name"))


def publish(env: Dict[str, str]) -> Dict[str, str]:
    source = env.get("GITHUB_SHA", "")
    ref, version, name = prepare(env)
    paths = [path for path in (MANIFEST, CHANGELOG) if git("status", "--porcelain=v1", "--", path).strip()]
    if sorted(line[3:] for line in dirty()) != sorted(paths):
        raise Refusal("bookkeeping changed files other than the manifest and CHANGELOG")
    commit = source
    if paths:
        author = dict(env, GIT_AUTHOR_NAME=BOT, GIT_AUTHOR_EMAIL=BOT_EMAIL, GIT_COMMITTER_NAME=BOT, GIT_COMMITTER_EMAIL=BOT_EMAIL)
        git("commit", "--quiet", "-m", f"Bump {name} to {version}", "--", *paths, env=author)
        commit = git("rev-parse", "HEAD").strip()
        if git("rev-parse", "HEAD^").strip() != source:
            raise RuntimeError(f"bookkeeping commit {commit} does not descend directly from {source}")
        try:
            git("push", "--quiet", "origin", f"HEAD:refs/heads/{ref}")
        except RuntimeError:
            # The server may have accepted the update before the client lost its reply.
            git("fetch", "--quiet", "origin", f"+refs/heads/{ref}:refs/remotes/origin/{ref}")
            if subprocess.run(["git", "merge-base", "--is-ancestor", commit, f"refs/remotes/origin/{ref}"]).returncode != 0:
                raise
    # Never forced: a tag that already exists, locally or remotely, is refused.
    git("tag", f"v{version}", commit)
    git("push", "--quiet", "origin", f"refs/tags/v{version}")
    acr("publish", ".")
    return {"commit": commit, "tag": f"v{version}", "version": version}


def main() -> int:
    try:
        result = publish(dict(os.environ))
    except Refusal as refusal:
        print(f"publish-from-branch: refused: {refusal}", file=sys.stderr)
        return 1
    except RuntimeError as error:
        print(f"publish-from-branch: failed: {error}", file=sys.stderr)
        return 2
    print(json.dumps(result))
    return 0


if __name__ == "__main__":
    sys.exit(main())
