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
            "closed_unmerged  human_touch  cycle_h_median  linked_rate  closing_rate  "
            "issue_to_merge_h_median\n",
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


def lite_pr(number, body="", issues=(), merged="2026-12-20T10:00:00Z"):
    return {"number": number, "headRefName": f"hive-lite/{number}", "body": body,
            "createdAt": "2026-12-20T01:00:00Z", "mergedAt": merged, "closedAt": merged, "merged": True,
            "additions": 1, "deletions": 0,
            "repository": {"nameWithOwner": "tuna-os/a"}, "commits": {"nodes": []},
            "closingIssuesReferences": {"nodes": [
                {"number": number, "createdAt": at, "repository": {"nameWithOwner": "tuna-os/a"},
                 "timelineItems": {"nodes": []}} for at in issues]}}


class LinkageTests(unittest.TestCase):
    def speed(self, rows, *args):
        output = io.StringIO()
        argv = ["speed.py", "--since", "2026-12-14", "--until", "2026-12-28", *args]
        with (
            patch.object(sys, "argv", argv),
            patch.object(speed, "prs", return_value=rows),
            contextlib.redirect_stdout(output),
        ):
            speed.main()
        return output.getvalue()

    def row(self, rows):
        return json.loads(self.speed(rows, "--json"))["hive-lite"]

    def test_linked_rate_counts_bodies_that_close_or_ref_an_issue(self):
        row = self.row([
            lite_pr(1, "Closes #1", issues=["2026-12-20T00:00:00Z"]),
            lite_pr(2, "Refs #2 (part of it: the issue stays open for the rest)"),
            lite_pr(3, "Fixes: tuna-os/b#7"),
            lite_pr(4, "Resolves https://github.com/tuna-os/a/issues/9"),
            lite_pr(5, "see #5, a prefix #6"),
            lite_pr(6, None),
        ])
        self.assertEqual(row["linked_rate"], 0.667)
        self.assertEqual(row["closing_rate"], 0.167)

    def test_issue_to_merge_is_the_median_hours_from_issue_opened_to_merge(self):
        row = self.row([
            lite_pr(1, issues=["2026-12-20T08:00:00Z"]),
            lite_pr(2, issues=["2026-12-19T10:00:00Z", "2026-12-20T00:00:00Z"]),
            lite_pr(3),
        ])
        self.assertEqual(row["issue_to_merge_h_median"], 10)

    def test_no_merged_prs_have_no_rates(self):
        row = self.row([])
        for key in ("linked_rate", "closing_rate", "issue_to_merge_h_median"):
            self.assertIsNone(row[key], key)

    def test_daily_and_weekly_rows_carry_the_numbers(self):
        rows = [lite_pr(1, "Closes #1", issues=["2026-12-20T00:00:00Z"]),
                lite_pr(2, merged="2026-12-22T10:00:00Z")]
        daily = [line.split() for line in self.speed(rows, "--daily").splitlines()[1:]]
        self.assertEqual([(d[0], d[-3], d[-2], d[-1]) for d in daily],
                         [("2026-12-20", "1.0", "1.0", "10.0"), ("2026-12-22", "0.0", "0.0", "None")])
        weekly = [line.split() for line in self.speed(rows, "--weekly").splitlines()]
        self.assertEqual(weekly[0][0], "week")
        self.assertEqual([(w[0], w[-3], w[-2], w[-1]) for w in weekly[1:]],
                         [("2026-12-14", "1.0", "1.0", "10.0"), ("2026-12-21", "0.0", "0.0", "None")])


def node(number, repo="tuna-os/a", branch="feat", created="2026-12-20T01:00:00Z",
         merged="2026-12-20T10:00:00Z", head_repo=None):
    return {"number": number, "headRefName": branch, "baseRefName": "main",
            "createdAt": created, "mergedAt": merged,
            "repository": {"nameWithOwner": repo},
            "headRepository": {"nameWithOwner": head_repo or repo}}


def run_(run_id, sha, at, event="pull_request", branch="feat", repo="tuna-os/a"):
    return {"id": run_id, "head_sha": sha, "created_at": f"2026-12-20T{at}:00Z",
            "event": event, "head_branch": branch,
            "head_repository": {"full_name": repo}}


def job(minutes, name="test", conclusion="success", runner_id=7, steps=({"number": 1},)):
    return {"name": name, "conclusion": conclusion, "runner_id": runner_id, "steps": list(steps),
            "started_at": "2026-12-20T02:00:00Z",
            "completed_at": f"2026-12-20T02:{minutes:02d}:00Z"}


def diff(*lines):
    return {"files": [{"filename": "x.go", "status": "modified", "sha": "s",
                       "patch": "\n".join(("@@ -1 +1 @@",) + lines)}]}


class CITests(unittest.TestCase):
    def speed_ci(self, nodes, branch_runs=(), queue_runs=(), jobs=None, rest=None, args=("--json",)):
        jobs, rest, calls = jobs or {}, rest or {}, []

        def gh(cmd, **_kwargs):
            calls.append(cmd)
            if cmd[2] == "graphql":
                body = {"data": {"search": {
                    "issueCount": len(nodes), "nodes": nodes,
                    "pageInfo": {"hasNextPage": False, "endCursor": None}}}}
            else:
                path = cmd[-1]
                if "/jobs?" in path:
                    body = [{"jobs": jobs.get(int(path.split("/runs/")[1].split("/")[0]), [])}]
                elif "actions/runs?" in path:
                    if "event=merge_group" in path:
                        found = list(queue_runs)
                    else:
                        branch = path.split("branch=")[1].split("&")[0]
                        found = [r for r in branch_runs if r["head_branch"] == branch]
                    body = [{"total_count": len(found), "workflow_runs": found}]
                elif path in rest:
                    body = rest[path]
                else:
                    return speed.subprocess.CompletedProcess(cmd, 1, "", "gh: Not Found (HTTP 404)")
            return speed.subprocess.CompletedProcess(cmd, 0, json.dumps(body), "")

        output = io.StringIO()
        argv = ["speed.py", "--ci", "--since", "2026-12-20", "--until", "2026-12-22", *args]
        with (
            patch.object(sys, "argv", argv),
            patch.object(speed.subprocess, "run", side_effect=gh),
            contextlib.redirect_stdout(output),
        ):
            speed.main()
        self.calls = calls
        return output.getvalue()

    def row(self, *args, **kwargs):
        return json.loads(self.speed_ci(*args, **kwargs))["repositories"]["tuna-os/a"]

    def test_multi_head_pr_counts_heads_and_job_minutes(self):
        row = self.row(
            [node(1)],
            branch_runs=[
                run_(10, "h1", "02:00"), run_(11, "h1", "02:00"), run_(12, "h2", "03:00"),
                run_(13, "old", "00:00"),  # before the PR: an earlier use of the branch
                run_(14, "fork", "03:00", repo="someone/a"),
                run_(15, "h2", "04:00", event="issue_comment"),
            ],
            jobs={10: [job(10), job(30, "lint", "skipped")], 11: [job(4)],
                  # a re-run of failed jobs repeats the jobs it did not run again
                  12: [job(6), job(6)], 13: [job(50)], 14: [job(50)], 15: [job(50)]},
        )
        self.assertEqual(row["merged"], 1)
        self.assertEqual(row["merged_per_day"], 0.5)
        self.assertEqual(row["heads_per_pr"], 2)
        self.assertEqual(row["runner_min_per_pr"], 20)
        self.assertEqual(row["queue_min_per_pr"], 0)
        self.assertEqual(row["stale_base_reruns"], 0)

    def base_merge(self, after, on_base="behind"):
        return self.row(
            [node(1)],
            branch_runs=[run_(10, "h1", "02:00"), run_(11, "m", "03:00")],
            jobs={10: [job(10)], 11: [job(7)]},
            rest={
                "repos/tuna-os/a/commits/m": {"parents": [{"sha": "h1"}, {"sha": "b"}]},
                "repos/tuna-os/a/compare/main...b": {"status": on_base},
                "repos/tuna-os/a/compare/b...h1": diff("-a", "+b"),
                "repos/tuna-os/a/compare/b...m": after,
            },
        )

    def test_base_merge_only_head_is_a_stale_base_rerun(self):
        row = self.base_merge(diff("-a", "+b"))
        self.assertEqual(row["heads_per_pr"], 2)
        self.assertEqual(row["stale_base_reruns"], 1)
        self.assertEqual(row["stale_base_min"], 7)

    def test_merge_that_changes_the_diff_is_not_a_stale_base_rerun(self):
        self.assertEqual(self.base_merge(diff("-a", "+resolved"))["stale_base_reruns"], 0)

    def test_merge_of_another_branch_is_not_a_stale_base_rerun(self):
        self.assertEqual(self.base_merge(diff("-a", "+b"), on_base="diverged")["stale_base_reruns"], 0)

    def test_merge_queue_runs_are_counted_apart(self):
        queue = "gh-readonly-queue/main/pr-1-0a1b"
        row = self.row(
            [node(1)],
            branch_runs=[run_(10, "h1", "02:00")],
            queue_runs=[run_(20, "q", "09:00", "merge_group", queue),
                        run_(21, "q2", "09:00", "merge_group", "gh-readonly-queue/main/pr-12-0a1b")],
            jobs={10: [job(10)], 20: [job(8)], 21: [job(50)]},
        )
        self.assertEqual(row["heads_per_pr"], 1)
        self.assertEqual(row["runner_min_per_pr"], 10)
        self.assertEqual(row["queue_min_per_pr"], 8)

    def test_pr_without_ci_is_counted(self):
        row = self.row([node(1), node(2, branch="docs")], branch_runs=[run_(10, "h1", "02:00")],
                       jobs={10: [job(10)]})
        self.assertEqual((row["merged"], row["sampled"], row["no_ci"]), (2, 2, 1))
        self.assertEqual(row["heads_per_pr"], 0.5)
        self.assertEqual(row["runner_min_per_pr"], 5)

    def test_sample_limits_the_prs_measured_but_not_the_merge_count(self):
        row = self.row([node(1), node(2, branch="docs")], args=("--json", "--sample", "1"))
        self.assertEqual((row["merged"], row["sampled"]), (2, 1))
        self.assertEqual(sum("branch=" in c[-1] for c in self.calls), 1)

    def test_jobs_that_never_got_a_runner_are_not_runner_time(self):
        def never_ran(name, conclusion="cancelled", runner_id=0):
            return job(30, name, conclusion, runner_id=runner_id, steps=())

        queue = "gh-readonly-queue/main/pr-1-0a1b"
        row = self.row(
            [node(1)],
            branch_runs=[run_(10, "h1", "02:00"), run_(11, "m", "03:00")],
            queue_runs=[run_(20, "q", "09:00", "merge_group", queue)],
            jobs={10: [job(10), never_ran("e2e")],
                  11: [never_ran("test"), never_ran("lint", runner_id=None),
                       never_ran("e2e", "failure"),  # timed out in the queue
                       job(3, "build", "cancelled"),  # ran, then superseded
                       job(2, "docs", "cancelled", steps=())],  # had a runner
                  20: [never_ran("test")]},
            rest={
                "repos/tuna-os/a/commits/m": {"parents": [{"sha": "h1"}, {"sha": "b"}]},
                "repos/tuna-os/a/compare/main...b": {"status": "behind"},
                "repos/tuna-os/a/compare/b...h1": diff("+b"),
                "repos/tuna-os/a/compare/b...m": diff("+b"),
            },
        )
        self.assertEqual(row["heads_per_pr"], 2)
        self.assertEqual(row["runner_min_per_pr"], 15)
        self.assertEqual(row["queue_min_per_pr"], 0)
        self.assertEqual(row["stale_base_min"], 5)

    def test_pr_whose_head_repository_is_gone_is_not_measured(self):
        gone = {**node(2, branch="main"), "headRepository": None}
        runs = [run_(10, "h1", "02:00"),
                run_(11, "base1", "03:00", "push", "main"),
                run_(12, "base2", "04:00", "push", "main")]
        row = self.row([node(1), gone], branch_runs=runs,
                       jobs={10: [job(10)], 11: [job(50)], 12: [job(50)]})
        self.assertEqual((row["merged"], row["sampled"], row["no_ci"]), (2, 1, 0))
        self.assertEqual(row["heads_per_pr"], 1)
        self.assertEqual(row["runner_min_per_pr"], 10)
        self.assertFalse([c for c in self.calls if "branch=main" in c[-1]])

    def test_repository_with_no_measurable_pr_has_no_means(self):
        gone = {**node(1), "headRepository": None}
        row = self.row([gone], args=("--json", "--sample", "5"))
        self.assertEqual((row["merged"], row["sampled"], row["no_ci"]), (1, 0, 0))
        for key in ("heads_per_pr", "runner_min_per_pr", "queue_min_per_pr",
                    "stale_base_reruns", "stale_base_min"):
            self.assertIsNone(row[key], key)
        self.assertIn("tuna-os/a", self.speed_ci([gone], args=()))

    def test_table_has_one_row_per_repository_and_reads_only(self):
        out = self.speed_ci([node(1), node(2, repo="tuna-os/b")], args=()).splitlines()
        self.assertEqual([line.split()[0] for line in out[1:]], ["repository", "tuna-os/a", "tuna-os/b"])
        for cmd in self.calls:
            if cmd[2] != "graphql":
                self.assertFalse({"-f", "-F", "-X", "--method"} & set(cmd))

    def test_help_defines_the_numbers(self):
        output = io.StringIO()
        with patch.object(sys, "argv", ["speed.py", "--help"]), contextlib.redirect_stdout(output):
            with self.assertRaises(SystemExit):
                speed.main()
        for word in ("heads_per_pr", "runner_min_per_pr", "queue_min_per_pr",
                     "stale_base_reruns", "Tekton", "--sample"):
            self.assertIn(word, output.getvalue())


if __name__ == "__main__":
    unittest.main()
