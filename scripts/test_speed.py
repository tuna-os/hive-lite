import contextlib
import io
import json
import os
import re
import subprocess
import sys
import tempfile
import textwrap
import unittest
from datetime import datetime, timezone
from pathlib import Path
from unittest.mock import patch

import speed


class JobTimingTests(unittest.TestCase):
    """--jobs: tuna-desktop's check, check-scripts and ci-gate around a split."""

    def run_jobs(self, *argv):
        def job(name, start, end, conclusion="success", steps=()):
            return {"name": name, "conclusion": conclusion, "started_at": start, "completed_at": end,
                    "steps": [{"name": n, "conclusion": "success", "started_at": a, "completed_at": b}
                              for n, a, b in steps]}

        def jobs(day, check_min):
            t = f"2026-12-{day}T10:"
            return [job("check", t + "06:00Z", t + f"{6 + check_min}:00Z",
                        steps=[("Set up job", t + "06:00Z", t + "07:00Z"),
                               ("Test", t + "07:00Z", t + f"{6 + check_min}:00Z")]),
                    job("check-scripts", t + "03:00Z", t + "09:00Z"),
                    job("ci-gate", t + "30:00Z", t + "30:00Z"),
                    job("lint", t + "01:00Z", t + "50:00Z"),
                    # kept from an earlier attempt: its times are not this attempt's
                    job("check", "2026-12-01T00:00:00Z", "2026-12-01T01:00:00Z")]

        runs = {1: ("pull_request", "24", 20), 2: ("merge_group", "24", 18), 3: ("pull_request", "26", 10),
                4: ("merge_group", "26", 8), 5: ("pull_request", "25", 40)}

        def pr(merged):
            return {"number": 1, "createdAt": "2026-12-20T00:00:00Z", "mergedAt": merged,
                    "repository": {"nameWithOwner": "tuna-os/tuna-desktop"}, "reviews": {"nodes": []},
                    "timelineItems": {"pageInfo": {"hasNextPage": False}, "nodes": []},
                    "commits": {"nodes": [{"commit": {"oid": "a", "checkSuites": None}}]}}

        def gh_response(args, **_kwargs):
            path = args[-1]
            if args[2] == "graphql":
                data = {"data": {"search": {"issueCount": 2, "pageInfo": {"hasNextPage": False, "endCursor": None},
                                            "nodes": [pr("2026-12-24T00:00:00Z"), pr("2026-12-26T00:00:00Z")]}}}
            elif "/jobs?" in path:
                _, day, check_min = runs[int(path.split("/runs/")[1].split("/")[0])]
                data = [{"jobs": jobs(day, check_min)}]
            else:
                found = [{"id": i, "run_started_at": f"2026-12-{day}T10:00:00Z"}
                         for i, (event, day, _) in runs.items() if f"event={event}&" in path
                         and path.split("created=")[1][:10] <= f"2026-12-{day}" <= path.split("..")[1][:10]]
                data = [{"total_count": len(found), "workflow_runs": found}]
            return speed.subprocess.CompletedProcess(args, 0, json.dumps(data), "")

        output = io.StringIO()
        with (
            patch.object(sys, "argv", ["speed.py", "--jobs", *argv]),
            patch.object(speed.subprocess, "run", side_effect=gh_response) as run,
            contextlib.redirect_stdout(output),
        ):
            speed.main()
        return output.getvalue(), [" ".join(c.args[0]) for c in run.call_args_list]

    def test_jobs_are_split_by_period_and_event(self):
        output, commands = self.run_jobs("--split", "2026-12-25T00:00Z..2026-12-25T23:00Z", "--json",
                                         "--since", "2026-12-20", "--until", "2026-12-28")
        res = json.loads(output)
        before, after = res["periods"]["before"], res["periods"]["after"]
        self.assertEqual(before["window"], "2026-12-20T00:00Z..2026-12-25T00:00Z")
        self.assertEqual(after["window"], "2026-12-25T23:00Z..2026-12-28T00:00Z")
        # run 5, between the two merges, is in neither period
        check = before["events"]["pull_request"]["jobs"]["check"]
        self.assertEqual(check, {"measured": 1, "duration_min_median": 20, "start_delay_min_median": 6})
        self.assertEqual(after["events"]["merge_group"]["jobs"]["check"]["duration_min_median"], 8)
        self.assertEqual(after["events"]["pull_request"]["jobs"]["ci-gate"]["start_delay_min_median"], 30)
        self.assertEqual(before["events"]["pull_request"]["check_steps"],
                         [{"name": "Test", "measured": 1, "duration_min_median": 19},
                          {"name": "Set up job", "measured": 1, "duration_min_median": 1}])
        self.assertEqual(before["stages"]["merged"], 1)
        self.assertEqual(before["stages"]["cycle_h_median"], 96)
        self.assertEqual(before["stages"]["merge_queue"], {"median_h": 0, "available": 1})
        self.assertEqual(after["stages"]["ci_run"], {"median_h": None, "available": 0})
        self.assertTrue(any("repo:tuna-os/tuna-desktop is:pr" in c for c in commands))
        self.assertTrue(all("workflows/ci.yml/runs?" in c and "status=success" in c
                            for c in commands if "event=" in c))

    def test_jobs_text_shows_w52_and_defaults_the_window_around_the_split(self):
        output, _ = self.run_jobs("--split", "2026-12-25T12:00Z")
        self.assertIn("before 2026-12-18T12:00Z..2026-12-25T12:00Z", output)
        for metric, w52 in (("ci_run", "0.24"), ("merge_queue", "0.27"), ("cycle_h", "1.25")):
            self.assertRegex(output, rf"\n{metric}\s+{w52}\s")
        self.assertRegex(output, r"pull_request\s+check-scripts\s")
        self.assertIn("Test", output)

    def test_jobs_needs_a_split(self):
        with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            self.run_jobs()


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
            patch.object(speed, "add_reopens"),  # the rows carry their events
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


class FetchTests(unittest.TestCase):
    """What a run costs: GITHUB_TOKEN gets 1,000 GraphQL points an hour."""

    def run_main(self, rows, events, *argv):
        queries = []

        def gh(args, **_kwargs):
            query = next(a for a in args if a.startswith("query="))
            queries.append((query, args))
            if "nodes(ids:" in query:
                ids = json.loads(re.search(r"nodes\(ids:(\[.*?\])\)", query)[1])
                data = {"nodes": [{"id": i, "timelineItems": {"nodes": events}} for i in ids]}
            else:
                data = {"search": {"pageInfo": {"hasNextPage": False}, "nodes": rows}}
            return speed.subprocess.CompletedProcess(args, 0, json.dumps({"data": data}), "")

        output = io.StringIO()
        with (
            patch.object(sys, "argv", ["speed.py", "--since", "2026-12-01", "--until", "2026-12-03", *argv]),
            patch.object(speed.subprocess, "run", side_effect=gh),
            contextlib.redirect_stdout(output),
        ):
            speed.main()
        return output.getvalue(), queries

    def pr(self, number, issues, merged=True):
        return {"number": number, "headRefName": "hive-lite/1", "body": "", "createdAt": "2026-12-01T00:00:00Z",
                "mergedAt": "2026-12-01T12:00:00Z" if merged else None, "closedAt": "2026-12-01T12:00:00Z",
                "merged": merged, "additions": 1, "deletions": 0, "repository": {"nameWithOwner": "tuna-os/a"},
                "commits": {"nodes": []},
                "closingIssuesReferences": {"nodes": [
                    {"id": f"I_{i}", "createdAt": "2026-12-01T00:00:00Z"} for i in issues]}}

    def test_reopens_are_looked_up_only_for_issues_merged_prs_closed(self):
        rows = [self.pr(1, range(150)), self.pr(2, [999], merged=False)]
        events = [{"createdAt": "2026-12-02T00:00:00Z"}]
        out, queries = self.run_main(rows, events, "--json")
        self.assertEqual(json.loads(out)["hive-lite"]["reopened"], 150)
        lookups = [q for q, _ in queries if "nodes(ids:" in q]
        self.assertEqual(len(lookups), 2)  # 100 issues a request
        self.assertNotIn("I_999", "".join(lookups))
        searches = [(q, a) for q, a in queries if "nodes(ids:" not in q]
        # Events nested under every searched PR's issues cost 6 points a page.
        self.assertFalse(any("timelineItems" in q for q, _ in searches))
        # A PR counted in the window was closed in it: no search by creation.
        self.assertFalse(any(" created:" in x for _, a in searches for x in a))

    def test_json_out_writes_the_json_of_the_same_fetch(self):
        rows = [self.pr(1, [1])]
        with tempfile.TemporaryDirectory() as d:
            path = Path(d, "speed.json")
            table, queries = self.run_main(rows, [], "--weekly", "--json-out", str(path))
            written = path.read_text()
        alone, once = self.run_main(rows, [], "--json")
        self.assertEqual(written, alone)
        self.assertIn("2026-12-01  hive-lite", table)
        self.assertEqual(len(queries), len(once))

    def test_json_out_does_not_combine_with_other_reports(self):
        for mode in ("--ci", "--backlog"):
            with self.subTest(mode), contextlib.redirect_stderr(io.StringIO()) as err:
                with self.assertRaises(SystemExit):
                    self.run_main([], [], mode, "--json-out", "x")
                self.assertIn("--json-out", err.getvalue())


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

    def update(self, previous, later=(), merges=("m",)):
        """h1 concluded `previous`, then base merges, then the `later` heads."""
        heads = ["h1", *merges, *later]
        runs = [run_(10 + i, sha, f"0{2 + i}:00") for i, sha in enumerate(heads)]
        runs[0]["conclusion"] = previous
        rest = {"repos/tuna-os/a/compare/main...b": {"status": "behind"},
                "repos/tuna-os/a/compare/b...h1": diff("+b")}
        for parent, sha in zip(heads, merges):
            rest[f"repos/tuna-os/a/commits/{sha}"] = {"parents": [{"sha": parent}, {"sha": "b"}]}
            rest[f"repos/tuna-os/a/compare/b...{sha}"] = diff("+b")
        row = self.row([node(1)], branch_runs=runs, rest=rest)
        return row["stale_base_reruns"], row["stale_after_failure"], row["stale_after_failure_then_fix"]

    def test_update_after_a_failure_that_passed_has_no_fix(self):
        self.assertEqual(self.update("failure"), (1, 1, 0))

    def test_update_after_a_failure_followed_by_a_fix(self):
        self.assertEqual(self.update("failure", later=("fix",)), (1, 1, 1))

    def test_update_of_a_head_that_did_not_fail_is_not_counted(self):
        self.assertEqual(self.update("success", later=("fix",)), (1, 0, 0))

    def test_another_base_merge_is_not_a_fix(self):
        self.assertEqual(self.update("failure", merges=("m", "m2")), (2, 1, 0))

    def test_update_counts_are_in_the_table(self):
        header = self.speed_ci([node(1)], args=()).splitlines()[1].split()
        self.assertEqual(header[-2:], ["stale_after_failure", "stale_after_failure_then_fix"])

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

    def test_repo_limits_the_rows_and_the_requests(self):
        nodes = [node(1), node(2, repo="tuna-os/b"), node(3, repo="tuna-os/c")]
        out = self.speed_ci(nodes, args=("--json", "--repo", "tuna-os/a", "--repo", "tuna-os/C"))
        self.assertEqual(list(json.loads(out)["repositories"]), ["tuna-os/a", "tuna-os/c"])
        paths = [c[-1] for c in self.calls if c[2] != "graphql"]
        self.assertTrue(paths)
        self.assertFalse([p for p in paths if p.startswith("repos/tuna-os/b/")])

    def test_repo_needs_ci(self):
        for mode in ((), ("--stages",), ("--backlog",), ("--daily",)):
            err = io.StringIO()
            with patch.object(sys, "argv", ["speed.py", *mode, "--repo", "tuna-os/a"]), \
                    patch.object(speed.subprocess, "run", side_effect=AssertionError("read GitHub")), \
                    contextlib.redirect_stderr(err), self.assertRaises(SystemExit):
                speed.main()
            self.assertIn("--repo", err.getvalue())

    def test_help_defines_the_numbers(self):
        output = io.StringIO()
        with patch.object(sys, "argv", ["speed.py", "--help"]), contextlib.redirect_stdout(output):
            with self.assertRaises(SystemExit):
                speed.main()
        for word in ("--repo", "heads_per_pr", "runner_min_per_pr", "queue_min_per_pr",
                     "stale_base_reruns", "stale_after_failure", "stale_after_failure_then_fix",
                     "conflict round", "Tekton", "--sample"):
            self.assertIn(word, output.getvalue())


def at(hhmm):
    return None if hhmm is None else f"2026-12-20T{hhmm}:00Z"


APPROVAL = "\u2705 **hive-lite review: APPROVE** (reviewer `x`)\n\nok"


def stage_node(number, repo="tuna-os/a", created="01:00", merged="11:00", pushed="03:00",
               checks=(("03:30", "05:00"),), approved="06:00", queued="10:00", review=None,
               more_suites=False, more_runs=False, more_queued=False, later_suites=()):
    def check_runs(checks):
        # A check is (started, completed) or (started, completed, name).
        return [{"name": name[0] if name else f"check{i}", "startedAt": at(a), "completedAt": at(b),
                 "conclusion": "SUCCESS"} for i, (a, b, *name) in enumerate(checks)]

    runs = check_runs(checks)
    suites = [] if pushed is None else [{
        "createdAt": at(pushed), "status": "COMPLETED", "workflowRun": {"id": "w"},
        "checkRuns": {"pageInfo": {"hasNextPage": more_runs}, "nodes": runs}}]
    # A later suite is (created, status, is an Actions workflow, checks).
    suites += [{"createdAt": at(created_at), "status": status, "workflowRun": {"id": "w2"} if actions else None,
                "checkRuns": {"pageInfo": {"hasNextPage": False}, "nodes": check_runs(found)}}
               for created_at, status, actions, found in later_suites]
    reviews = []
    if approved:
        reviews = [{"state": "COMMENTED", "body": APPROVAL, "submittedAt": at(approved),
                    "author": {"__typename": "Bot"}, "commit": {"oid": "head"}, **(review or {})}]
    return {**node(number, repo=repo, created=at(created), merged=at(merged)),
            "reviews": {"nodes": reviews},
            "timelineItems": {"pageInfo": {"hasNextPage": more_queued},
                              "nodes": [{"createdAt": at(queued)}] if queued else []},
            "commits": {"nodes": [{"commit": {"oid": "head", "checkSuites": {
                "pageInfo": {"hasNextPage": more_suites}, "nodes": suites}}}]}}


class StageTests(unittest.TestCase):
    def stages(self, nodes, *args):
        def gh(cmd, **_kwargs):
            body = {"data": {"search": {"issueCount": len(nodes), "nodes": nodes,
                                        "pageInfo": {"hasNextPage": False, "endCursor": None}}}}
            return speed.subprocess.CompletedProcess(cmd, 0, json.dumps(body), "")

        output = io.StringIO()
        argv = ["speed.py", "--stages", "--since", "2026-12-20", "--until", "2026-12-22", *args]
        with (
            patch.object(sys, "argv", argv),
            patch.object(speed.subprocess, "run", side_effect=gh),
            contextlib.redirect_stdout(output),
        ):
            speed.main()
        return output.getvalue()

    def one(self, **kwargs):
        row, = json.loads(self.stages([stage_node(1, **kwargs)], "--json"))["rows"]
        return {name: s["median_h"] for name, s in row["stages"].items()}

    def test_complete_history_is_split_into_stages(self):
        res = json.loads(self.stages([stage_node(1)], "--json"))
        row, = res["rows"]
        self.assertEqual((row["repository"], row["week"], row["merged"], row["cycle_h_median"]),
                         ("tuna-os/a", "2026-W51", 1, 10.0))
        self.assertEqual({k: v["median_h"] for k, v in row["stages"].items()}, {
            "fix_rounds": 2.0, "ci_queue": 0.5, "ci_run": 1.5,
            "review_after_ci": 1.0, "ready_idle": 4.0, "merge_queue": 1.0})
        self.assertEqual(row["largest"], "ready_idle")
        self.assertEqual(res["largest"], "ready_idle")

    def test_incomplete_history_is_flagged_not_invented(self):
        res = json.loads(self.stages([stage_node(1), stage_node(2, approved=None),
                                      stage_node(3, pushed=None)], "--json"))
        stages = res["rows"][0]["stages"]
        self.assertEqual({k: (v["available"], v["unavailable"]) for k, v in stages.items()}, {
            "fix_rounds": (2, 1), "ci_queue": (2, 1), "ci_run": (2, 1),
            "review_after_ci": (1, 2), "ready_idle": (1, 2), "merge_queue": (2, 1)})

    def test_stage_with_no_data_has_no_median(self):
        got = self.one(pushed=None)
        self.assertIsNone(got["fix_rounds"])
        self.assertIsNone(got["ready_idle"])

    def test_truncated_check_lists_are_unavailable(self):
        self.assertIsNone(self.one(more_suites=True)["fix_rounds"])
        got = self.one(more_runs=True)
        self.assertEqual(got["fix_rounds"], 2.0)
        self.assertIsNone(got["ci_queue"])
        self.assertIsNone(got["ci_run"])

    def test_no_merge_queue_means_no_queue_wait(self):
        got = self.one(queued=None)
        self.assertEqual((got["ready_idle"], got["merge_queue"]), (5.0, 0.0))

    def ci(self, **kwargs):
        got = self.one(**kwargs)
        return got["ci_run"], got["review_after_ci"], got["ready_idle"], got["merge_queue"]

    def test_later_events_do_not_run_past_the_queue_or_the_merge(self):
        got = self.ci(checks=(("03:30", "05:00"), ("03:30", "12:00")))
        self.assertEqual(got, (6.5, 0.0, 0.0, 1.0))

    def test_check_run_starting_after_the_merge_means_ci_was_still_going(self):
        # A later `needs:` job or a slow optional check.
        checks = (("03:30", "05:00"), ("11:30", "11:45"))
        self.assertEqual(self.ci(checks=checks), (6.5, 0.0, 0.0, 1.0))
        got = self.one(queued=None, checks=checks)
        self.assertEqual((got["ci_run"], got["ready_idle"]), (7.5, 0.0))

    def test_only_check_runs_after_the_merge_cut_the_ci_queue_there(self):
        got = self.one(queued=None, checks=(("11:30", "11:45"),))
        self.assertEqual((got["ci_queue"], got["ci_run"], got["ready_idle"]), (8.0, 0.0, 0.0))

    def test_check_run_that_has_not_started_leaves_ci_end_unknown(self):
        got = self.one(checks=(("03:30", "05:00"), (None, None)))
        self.assertEqual(got["ci_queue"], 0.5)
        self.assertEqual((got["ci_run"], got["review_after_ci"], got["ready_idle"]), (None, None, None))

    def test_unfinished_check_run_started_after_the_merge_leaves_ci_end_unknown(self):
        self.assertEqual(self.ci(checks=(("03:30", "05:00"), ("11:30", None)))[:3], (None, None, None))

    def test_re_run_after_the_merge_of_a_finished_check_is_ignored(self):
        for again in (("11:30", "11:45", "test"), ("11:30", None, "test")):
            got = self.ci(checks=(("03:30", "05:00", "test"), again))
            self.assertEqual(got, (1.5, 1.0, 4.0, 1.0), again)

    def test_re_run_before_the_merge_counts(self):
        got = self.one(checks=(("03:30", "05:00", "test"), ("07:00", "08:00", "test")))
        self.assertEqual((got["ci_run"], got["ready_idle"]), (4.5, 2.0))

    def test_same_check_name_in_another_workflow_is_not_a_re_run(self):
        later = [("03:00", "COMPLETED", True, (("11:30", "11:45", "test"),))]
        got = self.ci(checks=(("03:30", "05:00", "test"),), later_suites=later)
        self.assertEqual(got, (6.5, 0.0, 0.0, 1.0))

    def test_workflow_triggered_after_the_merge_is_not_the_prs_ci(self):
        # Such as one on `pull_request: closed`.
        for found in ((("11:30", "11:45"),), ((None, None),), ()):
            got = self.ci(later_suites=[("11:01", "QUEUED", True, found)])
            self.assertEqual(got, (1.5, 1.0, 4.0, 1.0), found)

    def test_workflow_without_check_runs_yet_leaves_ci_end_unknown(self):
        got = self.ci(later_suites=[("03:00", "QUEUED", True, ())])
        self.assertEqual(got[:3], (None, None, None))
        # An app that never reports leaves its suite queued for good.
        for status, actions in (("QUEUED", False), ("COMPLETED", True)):
            got = self.ci(later_suites=[("03:00", status, actions, ())])
            self.assertEqual(got, (1.5, 1.0, 4.0, 1.0), (status, actions))

    def test_query_asks_what_tells_check_runs_apart(self):
        for field in ("status workflowRun{id}", "name startedAt completedAt conclusion"):
            self.assertIn(field, speed.STAGES_Q)

    def test_only_an_approval_of_the_final_head_counts(self):
        stale = {"commit": {"oid": "old"}}
        person = {"author": {"__typename": "User"}}
        for review in (stale, person):
            self.assertIsNone(self.one(review=review)["review_after_ci"])
        formal = self.one(review={"state": "APPROVED", "body": "", "author": {"__typename": "User"}})
        self.assertEqual(formal["review_after_ci"], 1.0)

    def test_review_quorum_approval_counts(self):
        body = "\U0001f510 **hive-lite review quorum: APPROVE** \u2014 2 independent reviews approved this head"
        got = self.one(review={"body": body})
        self.assertEqual((got["review_after_ci"], got["ready_idle"]), (1.0, 4.0))
        self.assertIsNone(self.one(review={"body": body, "author": {"__typename": "User"}})["review_after_ci"])

    def test_workflow_security_review_decides_the_verdict(self):
        def body(verdict, icon):
            return f"{APPROVAL}\n\n---\n{icon} **hive-lite workflow security review: {verdict}** (reviewer `y`)"

        got = self.one(review={"body": body("REQUEST_CHANGES", "\U0001f501")})
        self.assertEqual((got["review_after_ci"], got["ready_idle"]), (None, None))
        self.assertEqual(self.one(review={"body": body("APPROVE", "\u2705")})["review_after_ci"], 1.0)

    def test_queue_event_of_an_unknown_head_is_not_measured(self):
        # The event may be from a head before the last push.
        for kwargs in ({"pushed": None}, {"more_suites": True}, {"pushed": "11:30"}):
            self.assertIsNone(self.one(queued="02:00", **kwargs)["merge_queue"], kwargs)
            self.assertEqual(self.one(queued=None, **kwargs)["merge_queue"], 0.0, kwargs)

    def test_truncated_queue_timeline_is_unavailable(self):
        # Where the queue starts also decides where the earlier stages are cut.
        for queued in (None, "10:00"):
            got = self.one(more_queued=True, queued=queued)
            self.assertEqual(got, {"fix_rounds": 2.0, "ci_queue": None, "ci_run": None,
                                   "review_after_ci": None, "ready_idle": None, "merge_queue": None})

    def test_unfinished_check_run_leaves_ci_end_unknown(self):
        got = self.one(checks=(("03:30", "05:00"), ("04:00", None)))
        self.assertEqual(got["ci_queue"], 0.5)
        self.assertEqual((got["ci_run"], got["review_after_ci"], got["ready_idle"]), (None, None, None))

    def test_unreadable_check_runs_are_unavailable(self):
        pr = stage_node(1)
        pr["commits"]["nodes"][0]["commit"]["checkSuites"]["nodes"].append(
            {"createdAt": at("03:00"), "checkRuns": None})
        row, = json.loads(self.stages([pr], "--json"))["rows"]
        got = {name: s["median_h"] for name, s in row["stages"].items()}
        self.assertEqual((got["ci_queue"], got["ci_run"]), (None, None))

    def long_poles(self, *checks, **kwargs):
        nodes = [stage_node(i, checks=c, **kwargs) for i, c in enumerate(checks, 1)]
        res = json.loads(self.stages(nodes, "--json"))
        self.assertEqual(res["rows"][0]["long_poles"], res["long_poles"])  # one group
        return [tuple(p[k] for k in ("name", "last", "late_start_h_median", "duration_h_median",
                                     "after_queue_or_merge")) for p in res["long_poles"]]

    def test_late_starting_long_pole(self):
        got = self.long_poles((("03:30", "04:00", "build"), ("06:00", "06:30", "e2e")))
        self.assertEqual(got, [("e2e", 1, 2.5, 0.5, 0)])

    def test_long_run_is_the_long_pole_and_medians_are_over_its_prs(self):
        got = self.long_poles((("03:30", "04:00", "build"), ("03:30", "09:00", "slow")),
                              (("03:30", "04:00", "build"), ("03:30", "07:00", "slow")))
        self.assertEqual(got, [("slow", 2, 0.0, 4.5, 0)])

    def test_long_pole_the_pr_did_not_wait_for_is_counted(self):
        # Queued at 10:00, merged at 11:00.
        got = self.long_poles((("03:30", "12:00", "optional"),), (("03:30", "10:30", "optional"),),
                              (("03:30", "05:00", "optional"),))
        self.assertEqual(got, [("optional", 3, 0.0, 7.0, 2)])

    def test_pr_with_incomplete_history_has_no_long_pole(self):
        for kwargs in ({"more_runs": True}, {"pushed": None}, {"checks": (("03:30", None),)}):
            res = json.loads(self.stages([stage_node(1, **kwargs)], "--json"))
            self.assertEqual((res["long_poles"], res["rows"][0]["long_poles"]), ([], []), kwargs)

    def test_three_most_frequent_long_poles_are_kept_and_printed(self):
        names = ("a", "b", "b", "c", "c", "d", "d")
        nodes = [stage_node(i, checks=(("03:30", "05:00", n),)) for i, n in enumerate(names, 1)]
        res = json.loads(self.stages(nodes, "--json"))
        self.assertEqual([p["name"] for p in res["long_poles"]], ["b", "c", "d"])
        lines = self.stages(nodes).splitlines()
        self.assertIn("  tuna-os/a 2026-W51: b: last on 2, late start 0.0, run 1.5, after queue/merge 0", lines)
        self.assertIn("  all: d: last on 2, late start 0.0, run 1.5, after queue/merge 0", lines)
        self.assertTrue(lines[-1].startswith("largest observed wait: "))

    def test_table_groups_by_repository_and_week(self):
        out = self.stages([stage_node(1, repo="tuna-os/b", approved=None), stage_node(2)])
        lines = out.splitlines()
        self.assertEqual([line.split()[:2] for line in lines[2:4]],
                         [["tuna-os/a", "2026-W51"], ["tuna-os/b", "2026-W51"]])
        self.assertIn("-(0/1)", lines[3])
        self.assertTrue(lines[-1].startswith("largest observed wait: "))

    def test_json_out_writes_the_json_of_the_same_fetch(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp, "stages.json")
            out = self.stages([stage_node(1)], "--json-out", str(path))
            written = json.loads(path.read_text())
        self.assertIn("largest observed wait:", out)
        self.assertEqual(written, json.loads(self.stages([stage_node(1)], "--json")))

    def test_stages_does_not_combine_with_other_reports(self):
        for other in ("--ci", "--daily", "--weekly", "--backlog"):
            with self.assertRaises(SystemExit), contextlib.redirect_stderr(io.StringIO()):
                self.stages([], other)


class SpeedWorkflowTests(unittest.TestCase):
    """The scheduled and manually started runner of speed.py: .github/workflows/speed.yml."""

    def run_step(self, stub):
        workflow = Path(__file__).parent.parent / ".github/workflows/speed.yml"
        block = re.search(r"\n( +)run: \|\n((?:\1 .*\n|\n)+)", workflow.read_text())
        script = textwrap.dedent(block[2])
        self.assertNotIn("${{", script)
        with tempfile.TemporaryDirectory() as d:
            Path(d, "scripts").mkdir()
            Path(d, "scripts/speed.py").write_text(stub)
            env = dict(os.environ, SINCE="2026-12-01", UNTIL="$(echo no)",
                       GITHUB_STEP_SUMMARY=str(Path(d, "summary")))
            # The flags GitHub runs a `run:` block with by default.
            r = subprocess.run(["bash", "-e", "-c", script], cwd=d, env=env, capture_output=True, text=True)
            summary = Path(d, "summary")
            return r, summary.read_text() if summary.exists() else ""

    def test_prints_the_window_to_log_and_summary(self):
        r, summary = self.run_step(
            "import json, pathlib, sys\n"
            "pathlib.Path(sys.argv[sys.argv.index('--json-out') + 1]).write_text('the json\\n')\n"
            "print(json.dumps(sys.argv[1:]))\n")
        self.assertEqual(r.returncode, 0, r.stderr)
        args = ["--weekly", "--json-out", "speed.json", "--since", "2026-12-01", "--until", "$(echo no)"]
        self.assertEqual(r.stdout, json.dumps(args) + "\nthe json\n")
        for want in (json.dumps(args), "the json"):
            self.assertIn(want, summary)

    def test_a_failed_script_fails_the_step(self):
        r, _ = self.run_step("raise SystemExit('gh api graphql failed')\n")
        self.assertNotEqual(r.returncode, 0)


class CICostWorkflowTests(unittest.TestCase):
    """.github/workflows/ci-cost.yml: speed.py --ci for the repositories issue #410 follows."""

    REPOS = ("tuna-desktop", "escape-hatch", "tunaOS", "tunaos-packages", "hive-lite")

    def run_step(self, stub, **inputs):
        workflow = Path(__file__).parent.parent / ".github/workflows/ci-cost.yml"
        block = re.search(r"\n( +)run: \|\n((?:\1 .*\n|\n)+)", workflow.read_text())
        script = textwrap.dedent(block[2])
        self.assertNotIn("${{", script)
        with tempfile.TemporaryDirectory() as d:
            Path(d, "scripts").mkdir()
            Path(d, "scripts/speed.py").write_text(stub)
            env = dict(os.environ, SINCE="", UNTIL="", SAMPLE="", REPO="",
                       GITHUB_STEP_SUMMARY=str(Path(d, "summary")))
            env.update(inputs)
            r = subprocess.run(["bash", "-e", "-c", script], cwd=d, env=env, capture_output=True, text=True)
            read = lambda name: Path(d, name).read_text() if Path(d, name).exists() else ""
            return r, read("summary"), read("ci-cost.json")

    STUB = "import json, sys\nprint(json.dumps(sys.argv[1:]))\n"

    def args(self, **inputs):
        r, summary, report = self.run_step(self.STUB, **inputs)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(r.stdout, report)  # one run: the log and the file
        self.assertIn(report, summary)
        return json.loads(report)

    def value(self, args, flag):
        return args[args.index(flag) + 1]

    def test_measures_the_repositories_over_the_last_7_days(self):
        args = self.args()
        self.assertEqual(args[:2], ["--ci", "--json"])
        self.assertEqual([args[i + 1] for i, a in enumerate(args) if a == "--repo"],
                         [f"tuna-os/{name}" for name in self.REPOS])
        since, until = speed.ts(self.value(args, "--since")), speed.ts(self.value(args, "--until"))
        self.assertEqual((until - since).days, 7)
        self.assertLess(abs((datetime.now(timezone.utc) - until).total_seconds()), 300)
        self.assertEqual(self.value(args, "--sample"), "10")

    def test_inputs_set_the_window_and_sample(self):
        args = self.args(SINCE="2026-12-19", UNTIL="2026-12-24T21:00:00Z", SAMPLE="20")
        self.assertEqual([self.value(args, f) for f in ("--since", "--until", "--sample")],
                         ["2026-12-19", "2026-12-24T21:00:00Z", "20"])
        args = self.args(UNTIL="2026-12-24T21:00:00Z")
        self.assertEqual(self.value(args, "--since"), "2026-12-17T21:00:00Z")

    def test_repo_input_limits_the_run_to_that_repository(self):
        for name in self.REPOS:
            with self.subTest(name):
                args = self.args(REPO=f"tuna-os/{name}", SAMPLE="100")
                self.assertEqual([args[i + 1] for i, a in enumerate(args) if a == "--repo"], [f"tuna-os/{name}"])
                self.assertEqual(self.value(args, "--sample"), "100")

    def test_repo_input_rejects_any_other_value(self):
        for value in ("tuna-os/other", "tuna-desktop", "tuna-os/tuna-desktop --repo tuna-os/x",
                      "tuna-os/*", "$(echo tuna-os/hive-lite)"):
            with self.subTest(value):
                r, _, report = self.run_step(self.STUB, REPO=value)
                self.assertNotEqual(r.returncode, 0)
                self.assertEqual(report, "")  # speed.py never ran

    def test_repo_input_reaches_the_script_through_env(self):
        workflow = (Path(__file__).parent.parent / ".github/workflows/ci-cost.yml").read_text()
        self.assertRegex(workflow, r"\n      repo:\n")
        self.assertIn("REPO: ${{ inputs.repo }}", workflow)

    def test_a_failed_measurement_fails_the_step(self):
        r, _, _ = self.run_step("raise SystemExit('gh api graphql failed')\n")
        self.assertNotEqual(r.returncode, 0)


class RateLimitTests(unittest.TestCase):
    LIMITED = "gh: API rate limit exceeded for installation ID 1. (HTTP 403)"
    SECONDARY = "gh: You have exceeded a secondary rate limit. (HTTP 403)"

    def call(self, errors, remaining=0, args=("graphql",)):
        """api() against a gh that fails with each of errors, then succeeds."""
        errors, now = list(errors), 1_000_000
        limits = {"resources": {k: {"remaining": remaining, "reset": now + 600} for k in ("core", "graphql")}}

        def gh(cmd, **_kwargs):
            if cmd[-1] == "rate_limit":
                return speed.subprocess.CompletedProcess(cmd, 0, json.dumps(limits), "")
            if errors:
                return speed.subprocess.CompletedProcess(cmd, 1, "", errors.pop(0))
            return speed.subprocess.CompletedProcess(cmd, 0, '{"ok": 1}', "")

        log = io.StringIO()
        with (
            patch.object(speed.subprocess, "run", side_effect=gh),
            patch.object(speed.time, "time", return_value=now),
            patch.object(speed.time, "sleep") as sleep,
            patch.object(speed, "waited", 0),
            contextlib.redirect_stderr(log),
        ):
            try:
                res = speed.api(list(args))
            except SystemExit as e:
                res = str(e)
        return res, [c.args[0] for c in sleep.call_args_list], log.getvalue()

    def test_waits_for_the_reset_and_retries(self):
        for args in (("graphql",), ("repos/tuna-os/a/commits/x",)):
            res, sleeps, log = self.call([self.LIMITED], args=args)
            self.assertEqual((res, sleeps), ({"ok": 1}, [605]))
            self.assertIn("rate limit", log)

    def test_secondary_limit_backs_off(self):
        res, sleeps, _ = self.call([self.SECONDARY] * 3, remaining=100)
        self.assertEqual((res, sleeps), ({"ok": 1}, [60, 120, 240]))

    def test_waits_do_not_use_up_the_ordinary_retries(self):
        res, _, _ = self.call(["boom", self.LIMITED, self.LIMITED, self.LIMITED, "boom"])
        self.assertEqual(res, {"ok": 1})
        res, sleeps, _ = self.call(["boom"] * 3)
        self.assertEqual((res, sleeps), ("gh api failed: boom", []))

    def test_total_wait_is_bounded(self):
        res, sleeps, _ = self.call([self.LIMITED] * 100)
        self.assertIn("rate limit", res)
        self.assertLessEqual(sum(sleeps), speed.MAX_WAIT_S)


class StagesWorkflowTests(unittest.TestCase):
    def run_step(self, days):
        """Run the speed-report.yml measuring step against a stand-in speed.py."""
        root = Path(__file__).resolve().parent.parent
        text = (root / ".github/workflows/speed-report.yml").read_text()
        script = textwrap.dedent(text.split("        run: |\n")[1].split("\n      - ")[0])
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "scripts").mkdir()
            Path(tmp, "scripts/speed.py").write_text("import sys\nprint(' '.join(sys.argv[1:]))\n")
            env = {**os.environ, "DAYS": days, "GITHUB_STEP_SUMMARY": str(Path(tmp, "summary"))}
            r = subprocess.run(["bash", "-eo", "pipefail", "-c", script], cwd=tmp, env=env,
                               capture_output=True, text=True)
            summary = Path(tmp, "summary")
            return r, summary.read_text() if summary.exists() else ""

    def test_window_is_whole_days_and_reaches_log_and_summary(self):
        for days, want in (("", 7), ("2", 2)):  # a scheduled run has no input
            before = datetime.now(timezone.utc).date()
            r, summary = self.run_step(days)
            self.assertEqual(r.returncode, 0, r.stderr)
            args = r.stdout.split()
            since, until = (datetime.fromisoformat(args[args.index(a) + 1]).date() for a in ("--since", "--until"))
            self.assertEqual((until - since).days, want)
            self.assertGreaterEqual(until, before)
            self.assertIn(r.stdout.strip(), summary)
            self.assertIn("public", summary)

    def test_days_must_be_a_positive_integer(self):
        for days in ("0", "-1", "1.5", "7; echo no", "$(echo 7)"):
            r, summary = self.run_step(days)
            self.assertNotEqual(r.returncode, 0, days)
            self.assertNotIn("--stages", r.stdout + summary)


class WorkflowTests(unittest.TestCase):
    def step(self, gh, after=""):
        """Run the speed.yml measuring step against a fake gh."""
        root = Path(__file__).resolve().parent.parent
        text = (root / ".github/workflows/speed.yml").read_text()
        script = textwrap.dedent(text.split("        run: |\n")[1].split("\n      - ")[0]) + "\n" + after
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            (tmp / "scripts").symlink_to(root / "scripts")
            (tmp / "gh").write_text("#!/bin/sh\n" + gh + "\n")
            (tmp / "gh").chmod(0o755)
            env = {**os.environ, "PATH": f"{tmp}:{os.environ['PATH']}", "GITHUB_STEP_SUMMARY": str(tmp / "summary")}
            r = subprocess.run(["bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", script],
                               cwd=tmp, env=env, capture_output=True, text=True)
            summary = tmp / "summary"
            return r, summary.read_text() if summary.exists() else ""

    def test_weekly_workflow_reports_both_outputs(self):
        empty = {"data": {"search": {"pageInfo": {"hasNextPage": False}, "nodes": []}}}
        r, summary = self.step(f"echo '{json.dumps(empty)}'")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn('"days": 28.0,', r.stdout)  # no inputs: whole weeks only
        for want in ("issue_to_merge_h_median", '"hive-lite"', "public repositories"):
            self.assertIn(want, summary)
        self.assertIn("issue_to_merge_h_median", r.stdout)
        self.assertIn('"hive-lite"', r.stdout)

    def test_weekly_workflow_fetches_each_day_once(self):
        empty = {"data": {"search": {"pageInfo": {"hasNextPage": False}, "nodes": []}}}
        r, _ = self.step(f"echo x >> calls\necho '{json.dumps(empty)}'", after="wc -l < calls")
        self.assertEqual(r.stdout.splitlines()[-1].strip(), str(28 * len(speed.APPS)))

    def test_weekly_workflow_fails_when_the_measure_fails(self):
        r, _ = self.step("exit 1")
        self.assertNotEqual(r.returncode, 0)


if __name__ == "__main__":
    unittest.main()
