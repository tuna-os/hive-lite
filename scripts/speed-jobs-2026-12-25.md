# Job timing before and after, for tuna-os/hive-lite#407 and tuna-os/tuna-desktop#3231

Measured around the 2026-12-25 merges of tuna-os/tuna-desktop#3237 and the #3190 changes, which made `check` reuse its test build.

- Repository: `tuna-os/tuna-desktop`
- Run: https://github.com/tuna-os/hive-lite/actions/runs/52290811218 (`speed-jobs` artifact, `speed-jobs.json`)
- Window before: `2026-12-18T18:00Z..2026-12-25T18:00Z`
- Window after: `2026-12-25T20:32Z..2026-12-28T12:02Z`
- The after window is shorter than 7 days because the run came 3 days after the merges.
- Durations and start delays are medians in minutes. `measured` is the number of jobs the median rests on.
- Per event, the report read a sample of 100 runs out of all runs in the window.

## Jobs, pull_request

Runs in the window (sampled): before 1290 (100), after 269 (100).

| job | period | measured | duration min | start delay min |
|---|---|---|---|---|
| check | before | 98 | 11.6 | 1.1 |
| check | after | 98 | 12.88 | 0.53 |
| check-scripts | before | 90 | 10.32 | 1.16 |
| check-scripts | after | 98 | 7.42 | 0.53 |
| ci-gate | before | 99 | 0.07 | 15.0 |
| ci-gate | after | 99 | 0.05 | 13.53 |

## Jobs, merge_group

Runs in the window (sampled): before 971 (100), after 197 (100).

| job | period | measured | duration min | start delay min |
|---|---|---|---|---|
| check | before | 100 | 12.11 | 0.72 |
| check | after | 100 | 12.95 | 0.52 |
| check-scripts | before | 80 | 10.02 | 1.87 |
| check-scripts | after | 100 | 7.34 | 0.52 |
| ci-gate | before | 100 | 0.05 | 16.81 |
| ci-gate | after | 100 | 0.05 | 13.49 |

## Slowest steps of `check`

Median duration in minutes, slowest first, as the report lists them. A step name that begins with
`Run scripts/ci-apt-get update && scripts/ci-apt-get install -y` or `Run sudo apt-get ... update && sudo apt-get install -y`
is cut after that point; the package list that follows differs between rows.

| event | period | step | measured | duration min |
|---|---|---|---|---|
| pull_request | before | Run cargo test --workspace | 98 | 6.89 |
| pull_request | before | Run python3 scripts/lib/maintained-media-tests.py | 7 | 1.2 |
| pull_request | before | Prove private PAM helper conversations and retirement | 98 | 1.09 |
| pull_request | before | Run Swatinem/rust-cache@v2.9.3 | 98 | 0.89 |
| pull_request | before | Run cargo clippy --workspace --all-targets -- -D warnings | 7 | 0.77 |
| pull_request | after | Run cargo test --workspace | 98 | 9.86 |
| pull_request | after | Run Swatinem/rust-cache@v2.9.3 | 98 | 1.38 |
| pull_request | after | Run scripts/ci-apt-get update && scripts/ci-apt-get install -y ... (list with python3-gi, libgstreamer1.0-dev, libgstreamer-plugins-base1.0-dev, gstreamer1.0-plugins-base, gstreamer1.0-plugins-good) | 56 | 0.75 |
| pull_request | after | Run scripts/ci-apt-get update && scripts/ci-apt-get install -y ... (list ending in shellcheck, without the gstreamer packages) | 42 | 0.7 |
| pull_request | after | Run actions/checkout@v7.0.1 | 98 | 0.27 |
| merge_group | before | Run cargo test --workspace | 100 | 6.47 |
| merge_group | before | Run python3 scripts/lib/maintained-media-tests.py | 20 | 1.33 |
| merge_group | before | Prove private PAM helper conversations and retirement | 100 | 1.18 |
| merge_group | before | Run sudo apt-get -o Acquire::Retries=3 -o Acquire::http::Timeout=20 -o Acquire::https::Timeout=20 update && sudo apt-get install -y ... | 6 | 0.82 |
| merge_group | before | Run scripts/ci-apt-get update && scripts/ci-apt-get install -y ... (list ending in shellcheck, without python3-gi) | 6 | 0.75 |
| merge_group | after | Run cargo test --workspace | 100 | 10.08 |
| merge_group | after | Run Swatinem/rust-cache@v2.9.3 | 100 | 1.38 |
| merge_group | after | Run scripts/ci-apt-get update && scripts/ci-apt-get install -y ... (list with python3-gi, libgstreamer1.0-dev, libgstreamer-plugins-base1.0-dev, gstreamer1.0-plugins-base, gstreamer1.0-plugins-good) | 68 | 0.71 |
| merge_group | after | Run scripts/ci-apt-get update && scripts/ci-apt-get install -y ... (list ending in shellcheck, without the gstreamer packages) | 32 | 0.65 |
| merge_group | after | Run actions/checkout@v7.0.1 | 100 | 0.27 |

## Stage report values

`merge_queue` is median hours (available). `cycle_h` is the median over merged PRs. The W52 column is the
2026-W52 row of the baseline in [speed-baseline-2026-12-25.md](speed-baseline-2026-12-25.md).

| value | W52 | before | after |
|---|---|---|---|
| ci_run, median_h (available) | 0.24 | 0.26 (719) | 0.23 (169) |
| merge_queue, median_h (available) | 0.27 | 0.28 (924) | 0.24 (206) |
| cycle_h_median (merged) | 1.25 | 1.24 (924) | 0.76 (206) |

## Reading

`check` took longer after the merges: its median duration went from 11.6 to 12.88 min on pull_request (+1.28) and from 12.11 to 12.95 min on merge_group (+0.84). The `ci-gate` start delay fell from 15.0 to 13.53 min on pull_request (-1.47) and from 16.81 to 13.49 min on merge_group (-3.32), while `check-scripts` fell from 10.32 to 7.42 min and from 10.02 to 7.34 min. `ci_run` went from 0.26 h to 0.23 h (-0.03; W52 0.24 h) and `cycle_h` from 1.24 h to 0.76 h (-0.48; W52 1.25 h). All job counts are 80 or more, but four before-window step counts are under 20 (7, 7, 6 and 6) and too small to trust, and the after window is under 7 days, so its medians may move.
