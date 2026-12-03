#!/usr/bin/env python3
"""Emit the tracked documentation and policy inventory at the audit baseline."""
import csv
from pathlib import PurePosixPath
import subprocess
import sys

BASE = "851c5a224a4970f45f0a528b5d634dc2905ae86e"


def surface(name):
    path = PurePosixPath(name)
    if name.startswith("internal/harness/templates/"):
        return "downstream scaffold"
    if name.startswith(".swarm/"):
        return "approved role guidance" if path.suffix == ".md" else "structured policy"
    if name.startswith((".claude/", ".opencode/", ".cursor/", ".agents/", ".codex/")):
        return "interactive harness"
    if name.startswith(".github/"):
        return "structured GitHub policy and intake"
    if path.name in ("AGENTS.md", "CLAUDE.md", "SKILL.md", "GEMINI.md"):
        return "automatically discoverable"
    if "/testdata/" in name:
        return "fixture reference"
    if name.startswith("changes/") or name == "CHANGELOG.md":
        return "release notes"
    return "human reference"


def included(name):
    path = PurePosixPath(name)
    return (
        path.suffix in {".md", ".mdc", ".rst", ".adoc"} or
        path.name in {"LICENSE", ".cursorrules"} or
        name.startswith((".swarm/", ".github/", "internal/harness/templates/")) and
        path.suffix in {".yaml", ".yml", ".json"} or
        "roadmap" in path.name.lower() and path.suffix in {".yaml", ".yml"}
    )


def main():
    data = subprocess.check_output(["git", "ls-tree", "-r", "-l", "-z", BASE]).decode()
    csvout = csv.writer(sys.stdout, delimiter="\t", lineterminator="\n")
    csvout.writerow(("path", "bytes", "mode", "surface"))
    for line in data.rstrip("\0").split("\0"):
        header, name = line.split("\t", 1)
        mode, _, _, size = header.split()
        if included(name):
            csvout.writerow((name, size, mode, surface(name)))


if __name__ == "__main__":
    main()
