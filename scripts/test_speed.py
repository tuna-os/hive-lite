import contextlib
import io
import json
import sys
import unittest
from datetime import datetime, timezone
from unittest.mock import patch

import speed


class BacklogTests(unittest.TestCase):
    def test_backlog_counts_open_issues_and_prs_for_both_repositories(self):
        fixed_now = datetime(2026, 12, 21, 17, 20, tzinfo=timezone.utc)

        class FixedDateTime(datetime):
            @classmethod
            def now(cls, tz=None):
                return fixed_now

        responses = {
            "tunaOS": [
                [{"number": 1}, {"number": 3, "pull_request": {}}],
                [{"number": 2}],
            ],
            "tuna-desktop": [[
                {"number": 4},
                {"number": 5, "pull_request": {}},
                {"number": 6, "pull_request": {}},
                {"number": 7, "pull_request": {}},
            ]],
        }

        def gh_response(args, **_kwargs):
            repo = next(key for key in responses if key in args[-1])
            return speed.subprocess.CompletedProcess(
                args, 0, json.dumps(responses[repo]), ""
            )

        output = io.StringIO()
        with (
            patch.object(sys, "argv", ["speed.py", "--backlog"]),
            patch.object(speed, "datetime", FixedDateTime),
            patch.object(speed.subprocess, "run", side_effect=gh_response) as run,
            contextlib.redirect_stdout(output),
        ):
            speed.main()

        self.assertEqual(
            output.getvalue(),
            "UTC date: 2026-12-21\n"
            "repository           open issues  open PRs\n"
            "tuna-os/tunaOS       2            1\n"
            "tuna-os/tuna-desktop 1            3\n",
        )
        self.assertEqual(run.call_count, 2)
        commands = [call.args[0] for call in run.call_args_list]
        self.assertTrue(all(command[1:4] == ["api", "--paginate", "--slurp"]
                            for command in commands))
        self.assertEqual(
            {command[-1] for command in commands},
            {
                "repos/tuna-os/tunaOS/issues?state=open&per_page=100",
                "repos/tuna-os/tuna-desktop/issues?state=open&per_page=100",
            },
        )

    def test_daily_output_is_preserved(self):
        output = io.StringIO()
        with (
            patch.object(sys, "argv", [
                "speed.py", "--daily", "--since", "2026-12-20",
                "--until", "2026-12-21",
            ]),
            patch.object(speed, "prs", return_value=[]),
            contextlib.redirect_stdout(output),
        ):
            speed.main()

        self.assertEqual(
            output.getvalue(),
            "day         system     merged  issues_closed  reopened  reopen_rate  "
            "closed_unmerged  human_touch  cycle_h_median\n",
        )

def merged_pr(number, hours, additions, deletions, head="hive-lite/1"):
    return {
        "number": number, "headRefName": head, "repository": {"nameWithOwner": "tuna-os/x"},
        "createdAt": "2026-12-20T00:00:00Z", "mergedAt": f"2026-12-20T{hours:02d}:00:00Z",
        "closedAt": f"2026-12-20T{hours:02d}:00:00Z", "merged": True,
        "additions": additions, "deletions": deletions,
        "commits": {"nodes": []}, "closingIssuesReferences": {"nodes": []},
    }


class SizeTests(unittest.TestCase):
    def test_json_reports_median_pr_size_and_cycle_by_size_band(self):
        rows = [
            merged_pr(1, 1, 30, 20),    # 50: top of the first band
            merged_pr(2, 3, 51, 0),     # 51
            merged_pr(3, 5, 100, 100),  # 200: still within the split limit
            merged_pr(4, 9, 200, 1),    # 201
        ]
        output = io.StringIO()
        with (
            patch.object(sys, "argv", [
                "speed.py", "--json", "--since", "2026-12-20", "--until", "2026-12-21",
            ]),
            patch.object(speed, "prs", return_value=rows),
            contextlib.redirect_stdout(output),
        ):
            speed.main()

        got = json.loads(output.getvalue())
        self.assertEqual(got["hive-lite"]["pr_size_median"], 125.5)
        self.assertEqual(got["hive-lite"]["by_size"], {
            "0-50": {"merged": 1, "cycle_h_median": 1.0},
            "51-200": {"merged": 2, "cycle_h_median": 4.0},
            "201-500": {"merged": 1, "cycle_h_median": 9.0},
            "501+": {"merged": 0, "cycle_h_median": None},
        })
        self.assertIsNone(got["hive"]["pr_size_median"])

    def test_query_asks_for_pr_size(self):
        self.assertIn(" additions deletions", speed.Q)


if __name__ == "__main__":
    unittest.main()
