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
