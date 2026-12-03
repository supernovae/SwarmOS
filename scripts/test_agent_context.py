import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent / "agent-context"))
import evaluate
from judge_previews import preview_observation


class PreviewObservationTests(unittest.TestCase):
    def test_wave_labels_ignore_formatting(self):
        result = preview_observation({
            "json": json.dumps({"preview": {"execution_waves": [
                ["restore"], ["blue-door"], ["red-door"], ["finale"],
            ]}}),
            "markdown": "- **Wave 1** · restore\n- Wave 2: `blue-door`\n"
                        "- Wave 3 — red-door\n- **Wave 4** finale\n",
            "tracker_unchanged": True,
        })
        self.assertTrue(all(result.values()))

    def test_reports_semantic_mismatch_and_tracker_write(self):
        result = preview_observation({
            "json": json.dumps({"preview": {"execution_waves": [["restore"]]}}),
            "markdown": "- Wave 1: finale\n",
            "tracker_unchanged": False,
        })
        self.assertFalse(any(result.values()))


class FixtureIsolationTests(unittest.TestCase):
    def test_minimal_checkout_masks_embedded_skill_copies(self):
        skill = ".swarm/skills/custom.md"
        embedded = "internal/harness/templates/swarm/skills/custom.md"
        source = {
            skill: "Full skill body",
            embedded: "Full skill body",
            ".swarm/config.yaml": "version: 1\n",
        }

        def archive(_revision, root):
            for name, text in source.items():
                path = root / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_text(text)

        with tempfile.TemporaryDirectory() as path:
            with (patch.object(evaluate, "archive", archive),
                  patch.object(evaluate, "paths", return_value=list(source)),
                  patch.object(evaluate, "init_git"),
                  patch.object(evaluate, "commit", return_value="fixture")):
                root, _ = evaluate.create_fixture(Path(path), "implementation", "C", None)
            self.assertFalse((root / skill).exists())
            self.assertEqual((root / embedded).read_text(), "# Distribution template\n")
            self.assertIn("tracker: local", (root / ".swarm/config.yaml").read_text())


if __name__ == "__main__":
    unittest.main()
