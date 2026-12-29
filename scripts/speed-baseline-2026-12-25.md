# Speed baseline, before removing a wait (issue #407)

- Window: `2026-12-18T00:00Z..2026-12-25T00:00Z`
- Run: https://github.com/tuna-os/hive-lite/actions/runs/51763095714 (`speed-stages` artifact, `speed-stages.json`)
- Largest wait over all PRs, as the report states it: `ci_run`. The report gives no all-PR medians.
- Only repositories readable by the workflow token are counted.

The 10 repositories with the most merged PRs in the window, one row per ISO week as in the report
(weekly medians cannot be combined). A stage cell is median hours (available/unavailable).

| repository | week | merged | cycle h | fix_rounds | ci_queue | ci_run | review_after_ci | ready_idle | merge_queue | largest |
|---|---|---|---|---|---|---|---|---|---|---|
| tuna-os/tuna-desktop | 2026-W51 | 90 | 11.54 | 0.41 (90/0) | 0.0 (60/30) | 0.66 (60/30) | 0.06 (21/69) | 0.0 (21/69) | 0.31 (90/0) | ci_run |
| tuna-os/tuna-desktop | 2026-W52 | 699 | 1.25 | 0.13 (699/0) | 0.0 (522/177) | 0.24 (522/177) | 0.11 (429/270) | 0.01 (429/270) | 0.27 (699/0) | merge_queue |
| tuna-os/escape-hatch | 2026-W51 | 39 | 0.3 | 0.12 (39/0) | 0.0 (29/10) | 0.1 (29/10) | 0.0 (22/17) | 0.0 (22/17) | 0.0 (39/0) | fix_rounds |
| tuna-os/escape-hatch | 2026-W52 | 233 | 1.57 | 0.11 (233/0) | 0.01 (184/49) | 0.84 (184/49) | 0.0 (153/80) | 0.01 (153/80) | 0.15 (233/0) | ci_run |
| tuna-os/tunaOS | 2026-W51 | 72 | 8.68 | 1.3 (72/0) | 0.0 (48/24) | 0.59 (48/24) | 0.02 (21/51) | 0.0 (21/51) | 0.36 (72/0) | fix_rounds |
| tuna-os/tunaOS | 2026-W52 | 170 | 2.62 | 0.0 (170/0) | 0.0 (99/71) | 0.56 (98/72) | 0.03 (52/118) | 0.01 (52/118) | 0.25 (170/0) | ci_run |
| tuna-os/hive-lite | 2026-W51 | 85 | 0.74 | 0.0 (85/0) | 0.0 (85/0) | 0.04 (84/1) | 0.05 (33/52) | 0.0 (33/52) | 0.0 (85/0) | review_after_ci |
| tuna-os/hive-lite | 2026-W52 | 154 | 0.65 | 0.0 (154/0) | 0.0 (154/0) | 0.1 (154/0) | 0.2 (98/56) | 0.01 (98/56) | 0.09 (154/0) | review_after_ci |
| tuna-os/gtk-office-suite | 2026-W51 | 95 | 0.36 | 0.0 (95/0) | 0.0 (95/0) | 0.19 (95/0) | 0.0 (74/21) | 0.0 (74/21) | 0.0 (95/0) | ci_run |
| tuna-os/gtk-office-suite | 2026-W52 | 100 | 2.17 | 0.44 (100/0) | 0.0 (100/0) | 0.71 (100/0) | 0.0 (50/50) | 0.01 (50/50) | 0.0 (100/0) | ci_run |
| tuna-os/tunaos-packages | 2026-W51 | 80 | 0.61 | 0.08 (80/0) | 0.0 (69/11) | 0.2 (69/11) | 0.03 (55/25) | 0.0 (55/25) | 0.0 (80/0) | ci_run |
| tuna-os/tunaos-packages | 2026-W52 | 107 | 0.63 | 0.0 (107/0) | 0.0 (96/11) | 0.17 (96/11) | 0.04 (80/27) | 0.01 (80/27) | 0.0 (107/0) | ci_run |
| tuna-os/ci | 2026-W51 | 59 | 0.52 | 0.0 (59/0) | 0.0 (8/51) | 0.01 (8/51) | 0.01 (6/53) | 0.0 (6/53) | 0.0 (59/0) | ci_run |
| tuna-os/ci | 2026-W52 | 55 | 0.06 | 0.0 (55/0) | 0.0 (28/27) | 0.01 (28/27) | 0.05 (12/43) | 0.0 (12/43) | 0.0 (55/0) | review_after_ci |
| tuna-os/cluster | 2026-W51 | 40 | 0.07 | 0.0 (40/0) | 0.0 (40/0) | 0.01 (40/0) | 0.05 (6/34) | 0.0 (6/34) | 0.0 (40/0) | review_after_ci |
| tuna-os/cluster | 2026-W52 | 65 | 0.02 | 0.0 (65/0) | 0.0 (65/0) | 0.01 (65/0) | 0.03 (8/57) | 0.01 (8/57) | 0.0 (65/0) | review_after_ci |
| tuna-os/spindle | 2026-W51 | 34 | 1.14 | 0.0 (34/0) | 0.0 (34/0) | 0.55 (34/0) | 0.06 (29/5) | 0.0 (29/5) | 0.0 (34/0) | ci_run |
| tuna-os/spindle | 2026-W52 | 63 | 1.18 | 0.0 (63/0) | 0.0 (63/0) | 0.55 (63/0) | 0.15 (30/33) | 0.01 (30/33) | 0.0 (63/0) | ci_run |
| tuna-os/installer | 2026-W51 | 31 | 3.61 | 1.02 (31/0) | 0.0 (31/0) | 0.66 (31/0) | 0.02 (22/9) | 0.0 (22/9) | 0.0 (31/0) | fix_rounds |
| tuna-os/installer | 2026-W52 | 57 | 1.18 | 0.0 (57/0) | 0.0 (56/1) | 0.44 (56/1) | 0.05 (52/5) | 0.01 (52/5) | 0.0 (57/0) | ci_run |

## Second snapshot: long poles, and the one wait to remove

- Window: `2026-12-18T00:00Z..2026-12-25T00:00Z` (the dates of the table above, read again; this is not an "after" figure).
- Run: https://github.com/tuna-os/hive-lite/actions/runs/51794910620 (`speed-stages` artifact, `speed-stages.json`)
- Largest wait over all PRs: `ci_run`.
- Only repositories readable by the workflow token are counted.

A long pole is the check run on the final head that completed last. `late start` is the median hours from
the first check run's start to its start (`needs:`, a serial job, a runner or a trigger); `duration` is
the check's own median run time; `after q/m` counts the PRs where it completed after they were queued or
merged, so they did not wait for it.

### Long poles over all PRs

Checks of the same name in different repositories are counted as one.

| check | times last | late start h | duration h | after q/m |
|---|---|---|---|---|
| proof-lanes | 431 | 0.25 | 0.0 | 43 |
| ci-gate | 136 | 0.26 | 0.0 | 2 |
| hive-lite-test | 117 | 0.0 | 0.1 | 0 |

### The 10 repositories with the most merged PRs

`ci_run` is median hours (available/unavailable). The report keeps at most 3 check names per row.

| repository | week | ci_run | check | times last | late start h | duration h | after q/m |
|---|---|---|---|---|---|---|---|
| tuna-desktop | W51 | 0.66 (60/30) | ci-gate | 54 | 0.48 | 0.0 | 1 |
| tuna-desktop | W51 | 0.66 (60/30) | Pipelines as Code CI / tuna-check | 5 | 1.15 | 0.77 | 1 |
| tuna-desktop | W51 | 0.66 (60/30) | proof-lanes | 1 | 0.81 | 0.0 | 1 |
| tuna-desktop | W52 | 0.24 (522/177) | proof-lanes | 430 | 0.25 | 0.0 | 42 |
| tuna-desktop | W52 | 0.24 (522/177) | ci-gate | 82 | 0.21 | 0.0 | 1 |
| tuna-desktop | W52 | 0.24 (522/177) | Pipelines as Code CI / tuna-check | 7 | 0.0 | 0.74 | 1 |
| escape-hatch | W51 | 0.1 (29/10) | windows-winui-preview / Native preview XAML and packaging build | 10 | 0.0 | 0.15 | 2 |
| escape-hatch | W51 | 0.1 (29/10) | windows-ci / fast tier (bats + go) | 6 | 0.01 | 0.11 | 6 |
| escape-hatch | W51 | 0.1 (29/10) | actions-security / zizmor | 2 | 0.06 | 0.0 | 0 |
| escape-hatch | W52 | 0.84 (184/49) | el10-gnome-win11pro / e2e | 81 | 0.21 | 0.65 | 4 |
| escape-hatch | W52 | 0.84 (184/49) | bootc-migrate-ci / required-checks | 27 | 1.58 | 0.0 | 0 |
| escape-hatch | W52 | 0.84 (184/49) | e2e-proof-gate | 17 | 2.64 | 0.0 | 2 |
| tunaOS | W51 | 0.59 (48/24) | Pipelines as Code CI / tunaos-unit-tests | 13 | 0.0 | 0.66 | 0 |
| tunaOS | W51 | 0.59 (48/24) | test / Upload coverage | 11 | 0.31 | 0.0 | 0 |
| tunaOS | W51 | 0.59 (48/24) | Upload coverage | 6 | 5.76 | 0.0 | 0 |
| tunaOS | W52 | 0.56 (98/72) | test / Upload coverage | 24 | 0.93 | 0.0 | 0 |
| tunaOS | W52 | 0.56 (98/72) | Upload coverage / Codecov | 19 | 0.18 | 0.0 | 6 |
| tunaOS | W52 | 0.56 (98/72) | cosmic | 7 | 0.09 | 1.22 | 0 |
| hive-lite | W51 | 0.04 (84/1) | Pipelines as Code CI / hive-lite-test | 58 | 0.0 | 0.1 | 2 |
| hive-lite | W51 | 0.04 (84/1) | test | 26 | 0.0 | 0.01 | 0 |
| hive-lite | W52 | 0.1 (154/0) | hive-lite-test | 117 | 0.0 | 0.1 | 0 |
| hive-lite | W52 | 0.1 (154/0) | Build daemon and runner | 30 | 0.0 | 0.05 | 3 |
| hive-lite | W52 | 0.1 (154/0) | Pipelines as Code CI / hive-lite-test | 7 | 0.0 | 0.1 | 3 |
| gtk-office-suite | W51 | 0.19 (95/0) | Post the render parity report | 38 | 0.62 | 0.0 | 37 |
| gtk-office-suite | W51 | 0.19 (95/0) | Lifafa (check, tests) | 21 | 0.0 | 0.16 | 17 |
| gtk-office-suite | W51 | 0.19 (95/0) | Real documents (decks) | 10 | 0.01 | 0.54 | 9 |
| gtk-office-suite | W52 | 0.71 (100/0) | Post the render parity report | 37 | 1.16 | 0.0 | 16 |
| gtk-office-suite | W52 | 0.71 (100/0) | Five-app appearance journey | 18 | 0.0 | 0.61 | 0 |
| gtk-office-suite | W52 | 0.71 (100/0) | Mandelbrot gate | 16 | 0.69 | 0.0 | 0 |
| tunaos-packages | W51 | 0.2 (69/11) | Package factory gate | 31 | 0.26 | 0.0 | 25 |
| tunaos-packages | W51 | 0.2 (69/11) | required-checks | 30 | 0.17 | 0.0 | 0 |
| tunaos-packages | W51 | 0.2 (69/11) | Pipelines as Code CI / tunaos-packages-lint | 7 | 0.0 | 0.07 | 0 |
| tunaos-packages | W52 | 0.17 (96/11) | Package factory gate | 47 | 0.41 | 0.0 | 9 |
| tunaos-packages | W52 | 0.17 (96/11) | required-checks | 34 | 0.09 | 0.0 | 2 |
| tunaos-packages | W52 | 0.17 (96/11) | Pipelines as Code CI / tunaos-packages-lint | 12 | 0.0 | 0.12 | 0 |
| ci | W51 | 0.01 (8/51) | build | 5 | 0.0 | 0.01 | 0 |
| ci | W51 | 0.01 (8/51) | pytest-kubeconform | 2 | 0.0 | 0.01 | 0 |
| ci | W51 | 0.01 (8/51) | test | 1 | 0.0 | 0.0 | 0 |
| ci | W52 | 0.01 (28/27) | pytest-kubeconform | 27 | 0.0 | 0.01 | 6 |
| ci | W52 | 0.01 (28/27) | test | 1 | 0.0 | 0.0 | 0 |
| cluster | W51 | 0.01 (40/0) | Pipelines as Code CI / cluster-validate | 40 | 0.0 | 0.01 | 1 |
| cluster | W52 | 0.01 (65/0) | Pipelines as Code CI / cluster-validate | 65 | 0.0 | 0.01 | 10 |
| spindle | W51 | 0.55 (34/0) | Rust quality gate | 34 | 0.36 | 0.0 | 1 |
| spindle | W52 | 0.55 (63/0) | Rust quality gate | 54 | 0.37 | 0.0 | 0 |
| spindle | W52 | 0.55 (63/0) | complement-suite | 4 | 1.15 | 0.0 | 0 |
| spindle | W52 | 0.55 (63/0) | Pipelines as Code CI / spindle-rust | 2 | 0.0 | 2.35 | 2 |
| installer | W51 | 0.66 (31/0) | Pipelines as Code CI / installer-screenshots | 5 | 0.0 | 0.66 | 1 |
| installer | W51 | 0.66 (31/0) | E2E (install kde) | 4 | 1.1 | 0.08 | 0 |
| installer | W51 | 0.66 (31/0) | Pipelines as Code CI / installer-python | 4 | 0.0 | 0.47 | 0 |
| installer | W52 | 0.44 (56/1) | E2E (install kde) | 9 | 0.2 | 0.05 | 0 |
| installer | W52 | 0.44 (56/1) | cosmic / publish / Build OCI (Freedesktop, x86_64) | 8 | 0.01 | 0.17 | 0 |
| installer | W52 | 0.44 (56/1) | kde / publish / Build OCI (KDE, x86_64) | 7 | 0.01 | 0.18 | 0 |

### Ranking

Score: PRs where the check was last, less those in `after q/m`, times the hours of the part named. It is an
upper bound in PR-hours, not a forecast: it multiplies a count by a median, the median includes the PRs in
`after q/m`, and a late start includes real work the check waits for. Rows are one repository, week and check,
except the first, which adds two gates that wait for the same jobs.

"Last" does not mean "required": a check no merge waits for can complete last, and gates that finish together
split the count between them. Which checks are required was looked into for tuna-desktop only (below); for
the other rows it was not checked, and some may be optional or only collect other jobs' results.

| repository, week | check | part | PRs x h | upper bound PR-h |
|---|---|---|---|---|
| tuna-desktop W52 | `check` and `check-scripts`, behind `ci-gate` (seen as `ci-gate` and `proof-lanes`) | duration of the jobs the gates wait for | 81 x 0.21 + 388 x 0.25 | 114 |
| escape-hatch W52 | `el10-gnome-win11pro / e2e` | duration | 77 x 0.65 | 50 |
| escape-hatch W52 | `bootc-migrate-ci / required-checks` | late start | 27 x 1.58 | 43 |
| escape-hatch W52 | `e2e-proof-gate` | late start | 15 x 2.64 | 40 |
| tunaOS W51 | `Upload coverage` | late start | 6 x 5.76 | 35 |

No top-10 row has a late start of tens of hours. The 5.76 h one rests on 6 PRs and may be a later re-run on
the same head, so treat it as doubtful. Outside the top 10, `tuna-os/.github` W51 shows late starts of 73.4 h
and 71.39 h with a duration of 0.0 h: that is noise, not a wait to remove.

### The one wait: the `check` job behind `ci-gate` in tuna-os/tuna-desktop

**From the report.** In W52, `proof-lanes` completed last on 430 tuna-desktop PRs (388 before queue or merge)
and `ci-gate` on 82 (81), together 512 of the 522 measured. Both run for 0.0 h and start late (medians
0.25 h and 0.21 h after the first check run). The report names no job that they wait for.

**From the review of this document** ([PR #471](https://github.com/tuna-os/hive-lite/pull/471)), which read
tuna-desktop's ruleset, `ci.yml` and job times; these are not in the artifact:

- The `main` ruleset (28229332) requires only `ci-gate`. No ruleset requires `proof-lanes`, so it holds no
  merge, and starting it earlier or removing it would save about nothing.
- Both gates need `check` and `check-scripts`. In six successful pull request runs from around 2026-12-24 the
  two gates started and finished within 1 second of each other (run 51685850230, for example), and one of
  `check` and `check-scripts` was the last prerequisite to finish. Each took about 11 to 14 minutes.
- tuna-desktop PR #3187, merged 2026-12-25T17:11Z (after the window), cut `check-scripts` from 12-15 minutes
  to 8 min 19 s. Its description says a passing merge is not faster yet, because `check` still takes 13-17
  minutes.

So the wait to remove is the run time of `check`: duration, not late start.

- **Expected saving:** only the time taken off whichever prerequisite finishes last counts. With
  `check-scripts` near 8 minutes and `check` at 13-17, shortening `check` can save about 5 to 9 minutes per
  PR before `check-scripts`, or another job, becomes the last one. Over the 469 PRs counted above that is
  roughly 40 to 70 PR-hours a week, well under the 114 in the ranking. This is an estimate from a few runs,
  not a measurement, and it is not clearly more than the next rows could save.
  `merge_queue` (0.27 h) is the largest stage in the W52 row, so the
  median `cycle_h` may move less.
- **Where:** another repository, so this change edits only this document.

**Before and after.** Before, from the W52 row above (only its days inside the window): `cycle_h` 1.25,
`ci_run` 0.24, `ci-gate` late start 0.21. This predates PR #3187, so a later window includes that change too
and the report alone cannot separate the two. Therefore also take the job durations of `check` and
`check-scripts`, and the `ci-gate` start, from successful pull request runs: those between PR #3187 and the
follow-up change against those after it. Then run the same `--stages` report over a 7-day window that starts
after the change merges (a Monday run of `speed-report.yml` covers one whole ISO week) and compare the
`ci-gate` late start, `ci_run`, `cycle_h` and the measured counts. `proof-lanes` leaving the long poles is
not a gain by itself: `ci-gate` can take its place with the same `ci_run`.

### Proposed follow-up

- **Repository:** `tuna-os/tuna-desktop`
- **Title:** `perf(ci): shorten the check job that ci-gate waits for`
- **Body:** The `main` ruleset requires only `ci-gate`, which needs `check` and `check-scripts`. In hive-lite's
  stage report for 2026-12-18..25 (run 51794910620), `ci-gate` or `proof-lanes`, which waits for the same two
  jobs but is not required, completed last on 512 of the 522 measured PRs in W52. PR #3187 cut
  `check-scripts` to 8 min 19 s but says passing merges are not faster yet, because `check` still takes 13-17
  minutes. Shorten `check`: time its steps in recent runs and cut the slowest wait. Do not drop or weaken a
  required check or review, and add no service or daemon. Report the `check`, `check-scripts` and `ci-gate`
  timings before and after to tuna-os/hive-lite#407. Before, from the report: `ci_run` 0.24 h, `cycle_h`
  1.25 h.

After measurement: [speed-jobs-2026-12-25.md](speed-jobs-2026-12-25.md) (job timing before and after, run 52290811218).
