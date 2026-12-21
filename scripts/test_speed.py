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


if __name__ == "__main__":
    unittest.main()
