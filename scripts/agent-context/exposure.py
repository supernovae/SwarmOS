"""Summarize attributable Markdown reads from the private filesystem trace."""

import argparse
from collections import Counter
import json
from pathlib import Path
import re

# Git status, editors writing files, the Go build, and Codex initialization
# can open Markdown without returning its text in a tool response.
READERS = {"awk", "bat", "cat", "cut", "grep", "head", "less", "more", "nl",
           "rg", "sed", "tail"}
EXEC = re.compile(r'^execve\("([^"]+)".* = 0$', re.MULTILINE)
OPEN = re.compile(r"\b(?:open|openat|openat2)\(.*\bO_RDONLY\b.* = \d+<([^>]+)>$",
                  re.MULTILINE)


def observed(run):
    work = str(run / "checkout") + "/"
    direct, other = set(), set()
    for trace in (run / "evidence").glob("access.*"):
        lines = trace.read_text(errors="replace")
        names = {Path(path).name for path in EXEC.findall(lines)}
        destinations = direct if names & READERS else other
        for name in OPEN.findall(lines):
            if name.startswith(work) and name.endswith((".md", ".mdc")):
                destinations.add(name.removeprefix(work))
    return direct, other - direct


def summarize(data):
    manifest = json.loads((data / "registration.json").read_bytes())
    runs = []
    for path in sorted((data / "runs").iterdir()):
        saved = json.loads((path / "delivery.json").read_bytes())
        direct, other = observed(path)
        label = f"{saved['case']}/{saved['arm']}"
        runs.append({
            "task": saved["case"], "arm": saved["arm"], "replicate": saved["replicate"],
            "loadable_instruction_bytes": sum(manifest["fixtures"][label]["text"].values()),
            "root_bytes": manifest["fixtures"][label]["text"]["AGENTS.md"],
            "root_autoloaded": bool(saved["delivery"]["auto_loaded"]),
            "direct_markdown_reads": sorted(direct),
            "other_markdown_opens": sorted(other),
            "usage": saved["usage"],
        })
    available = set(manifest["fixtures"]["implementation/A"]["text"])
    full = [row for row in runs if row["arm"] == "A"]
    reads = Counter(file for row in full for file in row["direct_markdown_reads"])
    return {"trials": runs, "full_agent_file_reads": dict(sorted(reads.items())),
            "full_instruction_paths_not_directly_read": sorted(available - set(reads))}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("data", type=Path)
    args = parser.parse_args()
    print(json.dumps(summarize(args.data.resolve()), indent=2, sort_keys=True))


if __name__ == "__main__":
    main()
