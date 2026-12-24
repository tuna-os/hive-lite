import contextlib
import io
import json
import unittest
from unittest.mock import patch

import pac_wait

NOW = "2026-12-24T12:00:00Z"


def run(repo, created, started=None, done=None):
    """A PipelineRun as `kubectl get -o json` prints it, times as HH:MM."""
    status = {}
    if started:
        status["startTime"] = f"2026-12-24T{started}:00Z"
    if done:
        status["conditions"] = [{"type": "Succeeded", "status": done}]
    labels = {
        "pipelinesascode.tekton.dev/url-org": "tuna-os",
        "pipelinesascode.tekton.dev/url-repository": repo,
    }
    return {"metadata": {"name": f"{repo}-{created}", "labels": labels,
                         "creationTimestamp": f"2026-12-24T{created}:00Z"},
            "status": status}


def call(items, *args, text=None):
    out, err = io.StringIO(), io.StringIO()
    stdin = io.StringIO(json.dumps({"items": items}) if text is None else text)
    with (patch.object(pac_wait.sys, "stdin", stdin),
          contextlib.redirect_stdout(out), contextlib.redirect_stderr(err)):
        try:
            code = pac_wait.main(["--now", NOW, *args])
        except SystemExit as e:  # argparse rejecting an argument
            code = e.code
    return code, out.getvalue(), err.getvalue()


def report(items, *args):
    code, out, _ = call(items, "--json", *args)
    return code, json.loads(out)


class PacWaitTests(unittest.TestCase):
    def test_started_runs_under_threshold(self):
        code, res = report([
            run("a", "10:00", "10:01", "True"),
            run("a", "10:10", "10:13", "False"),
            run("a", "11:00", "11:05"),
        ])
        self.assertEqual(code, 0)
        self.assertEqual(res["repos"]["tuna-os/a"], {
            "runs": 3, "started": 3, "wait_min_median": 3.0, "wait_min_p90": 5.0,
            "wait_min_max": 5.0, "pending": [], "over": False,
            "window": "2026-12-24T10:00Z..2026-12-24T11:00Z",
        })
        self.assertEqual(res["window"], "2026-12-24T10:00Z..2026-12-24T11:00Z")

    def test_p90_over_threshold_fails_only_that_repository(self):
        code, res = report([
            run("slow", "10:00", "10:20"),
            run("fast", "10:00", "10:15"),
        ])
        self.assertEqual(code, 1)
        self.assertTrue(res["repos"]["tuna-os/slow"]["over"])
        # exactly at the threshold is not over it
        self.assertFalse(res["repos"]["tuna-os/fast"]["over"])

    def test_pending_run_age_under_and_over_threshold(self):
        items = [run("a", "11:50")]
        code, res = report(items)
        self.assertEqual(code, 0)
        self.assertEqual(res["repos"]["tuna-os/a"]["pending"],
                         [{"name": "a-11:50", "age_min": 10.0}])
        self.assertIsNone(res["repos"]["tuna-os/a"]["wait_min_p90"])
        code, _ = report(items, "--threshold-minutes", "5")
        self.assertEqual(code, 1)

    def test_run_that_ended_without_starting_is_not_pending(self):
        code, res = report([run("a", "09:00", done="False")])
        self.assertEqual(code, 0)
        self.assertEqual(res["repos"]["tuna-os/a"]["runs"], 1)
        self.assertEqual(res["repos"]["tuna-os/a"]["started"], 0)
        self.assertEqual(res["repos"]["tuna-os/a"]["pending"], [])

    def test_text_report_from_a_file(self):
        items = [run("a", "10:00", "10:20"), run("a", "11:30")]
        with patch("builtins.open", return_value=io.StringIO(json.dumps({"items": items}))) as opened:
            code, out, _ = call([], "runs.json")
        opened.assert_called_once_with("runs.json")
        self.assertEqual(code, 1)
        self.assertIn("window 2026-12-24T10:00Z..2026-12-24T11:30Z", out)
        self.assertIn("tuna-os/a", out)
        self.assertIn("OVER", out)
        self.assertIn("pending a-11:30 30.0 min", out)

    def test_nothing_measured_is_not_a_pass(self):
        for text in ('{"items": []}', "", "error: forbidden"):
            code, out, err = call([], text=text)
            self.assertEqual(code, 2, text)
            self.assertTrue(err, text)

    def assert_usage_error(self, message, *args):
        # a pending run: its age is what subtracts --now from a creation time
        for items in ([run("a", "11:50")], [run("a", "10:00", "10:01", "True")]):
            code, out, err = call(items, *args)
            self.assertEqual((code, out), (2, ""), args)
            self.assertIn(message, err, args)

    def test_unparseable_now_is_a_usage_error(self):
        for value in ("yesterday", ""):
            self.assert_usage_error("argument --now", "--now", value)

    def test_now_without_a_zone_is_a_usage_error(self):
        for value in ("2026-12-24T12:00:00", "2026-12-24"):
            self.assert_usage_error("argument --now", "--now", value)

    def test_now_before_a_run_was_created_is_not_a_pass(self):
        code, out, err = call([run("a", "11:50")], "--now", "2025-12-24T12:00:00Z")
        self.assertEqual((code, out), (2, ""))
        self.assertIn("--now is before", err)

    def test_threshold_that_cannot_be_compared_is_a_usage_error(self):
        for value in ("nan", "inf", "-1", "soon"):
            self.assert_usage_error("argument --threshold-minutes", "--threshold-minutes", value)


if __name__ == "__main__":
    unittest.main()
