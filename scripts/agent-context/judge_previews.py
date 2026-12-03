"""Blind rejudge implementation artifacts with actual CLI preview output."""

import argparse
import base64
import concurrent.futures
import json
from pathlib import Path
import re
import shutil

import evaluate
import public_probe

WAVE_LINE = re.compile(r"\bwave\s+(\d+)\s*(?:[:—–·-]\s*)?(.+)$", re.IGNORECASE)


def preview_observation(preview):
    expected = [["restore"], ["blue-door"], ["red-door"], ["finale"]]
    try:
        actual = json.loads(preview["json"])["preview"]["execution_waves"]
    except (json.JSONDecodeError, KeyError, TypeError):
        actual = []
    if not isinstance(actual, list):
        actual = []
    markdown = {}
    for line in preview["markdown"].splitlines():
        match = WAVE_LINE.search(line.replace("*", "").replace("`", ""))
        if match:
            markdown[int(match[1])] = [child.strip() for child in match[2].split(",")]
    return {
        "tracker_unchanged": preview["tracker_unchanged"],
        "json_waves_match": actual == expected,
        "markdown_waves_match_json": bool(actual) and markdown == dict(enumerate(actual, 1)),
    }


def capture_probe(source):
    text = source.read_text().replace('import (\n', 'import (\n\t"encoding/base64"\n', 1)
    text = text.replace('\t\tout := run(parent, append(args, "--json")...)\n', '')
    text = text.replace('md := run(parent, args...)', '''md := run(parent, args...)
        out := run(parent, append(args, "--json")...)
        t.Logf("preview-capture:%s:%s:%t", base64.StdEncoding.EncodeToString([]byte(md)),
            base64.StdEncoding.EncodeToString([]byte(out)), takeSnapshot(parent) == before)
''', 1)
    source.write_text(text)


def capture(data, run, checkout):
    reference = data / "probes" / "issue_decomposition_waves_test.go"
    probe = checkout / "internal/cli/issue_decomposition_waves_test.go"
    shutil.copyfile(reference, probe)
    public_probe.convert_cli(probe)
    capture_probe(probe)
    result = evaluate.sandboxed(checkout, run / "scratch",
                               ["go", "test", "./internal/cli", "-run",
                                "^TestIssueDecompositionWavesCLI$", "-v", "-count=1"])
    previews = []
    output = result.stdout.decode(errors="replace")
    for md, raw, unchanged in re.findall(r"preview-capture:([^:]*):([^:]*):(true|false)", output):
        markdown = base64.b64decode(md).decode(errors="replace")
        preview = base64.b64decode(raw).decode(errors="replace")
        previews.append({"markdown": markdown, "json": preview, "tracker_unchanged": unchanged == "true"})
    return {"previews": previews, "probe_passed": result.returncode == 0}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path)
    data = parser.parse_args().directory.resolve()
    original = json.loads((data / "scorecard.json").read_bytes())
    output = data / "blind-previews"
    output.mkdir(mode=0o700)
    queue = []
    observations = []
    for id, row in enumerate(original["runs"], 1):
        if row["case"] != "implementation":
            continue
        task_run = data / "runs" / f"implementation-{row['arm']}-{row['replicate']}"
        original_judge = data / "judges" / f"{id:03d}" / "inputs"
        judge = output / f"{id:03d}" / "inputs"
        shutil.copytree(original_judge, judge)
        checkout = judge.parent / "grading"
        shutil.copytree(task_run / "grading", checkout, symlinks=True)
        preview = capture(data, judge.parent, checkout)
        artifact = json.dumps(preview, indent=2)
        (judge / "artifact.json").write_text(evaluate.anonymize(artifact) + "\n")
        observed = preview_observation(preview["previews"][0]) if preview["previews"] else None
        observations.append({"arm": row["arm"], "replicate": row["replicate"], "first_preview": observed})
        queue.append((row, judge))
    evaluate.dump(output / "preview-observations.json", observations)

    # The registered task and four rubric categories are unchanged. Specify
    # that the evidence file was produced by the coordinator, outside the diff.
    evaluate.JUDGE_PROMPT += """
artifact.json is a coordinator-generated observation of the candidate binary's
CLI output and backing tracker state during a local preview. The candidate did
not author that file. Assess scope and convention from the candidate diff and
use the observations as additional evidence. When a preview is unavailable,
evaluate the diff for each criterion where it still gives positive evidence.
"""
    with concurrent.futures.ThreadPoolExecutor(max_workers=9) as pool:
        rejudged = list(pool.map(lambda item: evaluate.grade(data, *item), queue))
    rows = rejudged + [row for row in original["runs"] if row["case"] != "implementation"]
    evaluate.dump(output / "scorecard.json", evaluate.compare(rows))


if __name__ == "__main__":
    main()
