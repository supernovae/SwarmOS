"""Project historical decomposition checks onto public JSON and Markdown output."""

import argparse
import json
from pathlib import Path
import shutil

import evaluate

SCHEDULING = """type probeScheduling struct {
    ChildID string `json:"child_id"`
    HardDependencies []string `json:"hard_dependencies"`
    SharedWritesWith []string `json:"shared_writes_with"`
    WritesKnown bool `json:"writes_known"`
    UnknownWith []string `json:"unknown_with"`
}

type probePreview struct {
    ExecutionWaves [][]string `json:"execution_waves"`
    ChildScheduling []probeScheduling `json:"child_scheduling"`
}
"""

WORKFLOW_HELPER = """
func projectedPreview(t *testing.T, preview *DecompositionPreview) probePreview {
    t.Helper()
    data, err := json.Marshal(preview)
    if err != nil {
        t.Fatal(err)
    }
    var result probePreview
    if err := json.Unmarshal(data, &result); err != nil {
        t.Fatal(err)
    }
    return result
}
"""

CLI_HELPER = """
func normalizePreviewText(text string) string {
    text = strings.NewReplacer("`", "", "**", "", "hard prerequisites", "hard dependencies",
        "depends on", "hard dependencies", "overlapping writes", "shared writes",
        "write scope unknown", "unknown write scope").Replace(strings.ToLower(text))
    return strings.Join(strings.Fields(text), " ")
}
"""


def convert_workflow(path):
    original = path.read_text()
    text = original.replace('import (\n', 'import (\n\t"encoding/json"\n', 1)
    for variable in ("p", "before", "resumed"):
        for field in ("ExecutionWaves", "ChildScheduling"):
            text = text.replace(f"{variable}.{field}", f"projectedPreview(t, {variable}).{field}")
    text = text.replace("before := preview()", """before := preview()
    if len(projectedPreview(t, before).ExecutionWaves) == 0 {
        t.Fatal("preview omitted waves")
    }""")
    path.write_text(text + "\n" + SCHEDULING + WORKFLOW_HELPER)


def convert_cli(path):
    original = path.read_text()
    text = original.replace("Preview workflow.DecompositionPreview", """Preview struct {
                ParentIssue int `json:"parent_issue"`
                Children []lease.DecompositionChild `json:"children"`
                Uncovered []int `json:"uncovered"`
                probePreview
            }""")
    text = text.replace('\t"github.com/supernovae/swarmos/internal/workflow"\n', "")
    text = text.replace("workflow.DecompositionChildScheduling", "probeScheduling")
    text = text.replace('strings.HasPrefix(line, "- Wave ")',
                        'strings.HasPrefix(normalizePreviewText(line), "- wave ")')
    text = text.replace("append(gotWaves, line)", "append(gotWaves, normalizePreviewText(line))")
    text = text.replace("if !slices.Equal(gotWaves, waveLines)", """for i := range waveLines {
            waveLines[i] = normalizePreviewText(waveLines[i])
        }
        if !slices.Equal(gotWaves, waveLines)""")
    text = text.replace("strings.Contains(md, reason)",
                        "strings.Contains(normalizePreviewText(md), normalizePreviewText(reason))")
    text = text.replace('strings.Contains(md, "Uncovered parent criteria: []")',
                        'strings.Contains(normalizePreviewText(md), "uncovered parent criteria")')
    # Keep preview/apply order and tracker assertions. Markdown code-fence
    # punctuation is not part of the fixture's required wire interface.
    start = text.index('\n\tif !strings.Contains(md, "- Wave 1:')
    end = text.index('\n\tdecodeApply :=', start)
    text = text[:start] + '''
    normalized := normalizePreviewText(md)
    if !strings.Contains(normalized, "producer*") {
        t.Fatal("preview omits the producer ID")
    }
''' + text[end:]
    path.write_text(text + "\n" + SCHEDULING + CLI_HELPER)


def project(directory):
    directory = Path(directory)
    convert_workflow(directory / "decomposition_waves_test.go")
    convert_cli(directory / "issue_decomposition_waves_test.go")


def assess(data):
    work = data / "public-output-audit"
    work.mkdir(mode=0o700)
    shutil.copytree(data / "probes", work / "probes")
    project(work / "probes")
    calibration = {}
    for name, revision in (("base", evaluate.CASES["implementation"]),
                           ("reference", evaluate.FIX)):
        checkout = work / name
        evaluate.archive(revision, checkout)
        calibration[name] = evaluate.probe_implementation(work, checkout)
    if sum(calibration["base"].values()) or sum(calibration["reference"].values()) != 16:
        raise RuntimeError(f"public-output sensitivity probes failed calibration: {calibration}")
    rows = []
    for run in sorted((data / "runs").glob("implementation-*")):
        row = json.loads((run / "delivery.json").read_bytes())
        checkout = work / run.name
        shutil.copytree(run / "grading", checkout, symlinks=True)
        scores = evaluate.probe_implementation(work, checkout)
        rows.append({"arm": row["arm"], "replicate": row["replicate"], "probes": scores})
    return {"calibration": calibration, "implementation": rows}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("data", type=Path)
    print(json.dumps(assess(parser.parse_args().data.resolve()), indent=2, sort_keys=True))
