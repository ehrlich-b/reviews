# /metrics

Gauges are computed from SQLite at scrape time. "#reviews" below means the channel in `NAG_REVIEWS_CHANNEL`, where PRs are posted for review. "Policy repos" are `NAG_POLICY_REPOS` (no default). Merged-PR series cover PRs merged in the last 30 days that had a human review.

Source: the service reads only the GitHub mirror on Gitea (`GITEA_URL`, org `github`; one repo per GitHub repo of `GITHUB_ORGS`, GitHub's PR numbers from the mirror's `[#N]` titles). It holds no GitHub credential. History from before the mirror began comes from a one-time seed (`reviews import-seed`).

## Existing series (names, labels and meaning unchanged; inputs corrected)

| Series | Question |
|---|---|
| `reviews_wip_prs{team}` | How many PRs does each team have open? |
| `reviews_wip_prs_by_bucket{team,bucket}` | Of those, how many need review, sit in the author's court, are approved, or are skipped? |
| `reviews_wip_loc_additions` / `_deletions{team}` | How much code is in flight? |
| `reviews_wip_pr_oldest_age_seconds` / `_avg_age_seconds{team}` | How old is the team's work in flight? |
| `reviews_merged_prs_total{team}` | How much does each team ship? (counter; use `increase()`) |
| `reviews_merged_recent_prs{team,days}` | PRs merged in the last 1, 7 and 30 days by GitHub's merge time (gauge). Reads right from the first scrape: `increase()` over the counter reads high over any range holding a jump (such as the first sync of merges) |

Input fixes: a bridge-shipped PR counts for its real author (from the bridge's source marker), not the bridge app (`BRIDGE_APP_LOGIN`); bot reviews (GraphQL `Bot` or the denylist) never make a PR "reviewed"; every open PR is fetched (the old query stopped at 50 per repo). Merged PRs are re-attributed only from now on, so the counter never goes down.

## New series

| Series | Question |
|---|---|
| `reviews_time_to_first_review_seconds{repo,tier,quantile}` | How long after ready-for-review does a human first review? (p50/p75/p90) |
| `reviews_first_review_prs{repo,tier}` | How many PRs is that quantile built from? |
| `reviews_reviewers_per_pr` | How many distinct people review a PR? |
| `reviews_top_reviewer_share` | Is review concentrated on one person? (share of PRs the busiest reviewer touched) |
| `reviews_court_prs{court}` | How many open PRs are waiting on a reviewer vs their author? |
| `reviews_court_wait_seconds{court,quantile}` | How long have they been waiting in that court? |
| `reviews_rereview_wait_seconds{quantile}` | After the author pushes fixes, how long until the reviewer looks again? (current waits) |
| `reviews_approved_unmerged_prs` / `_age_seconds{quantile}` | What's approved but not merged, and for how long? |
| `reviews_nag_planned{court}` | What would the nag have sent in the last 30 days? (reviewer, author, escalation) |
| `reviews_nag_suppressed{reason}` | What did it hold back, and why? (window, already-today, over-5, away, cap-abort, reread-court-changed, ...) |
| `reviews_nag_routed_prs{outcome}` | When the router picked someone, did that person review? (`first_choice_reviewed`, `someone_else_reviewed`, `not_reviewed_yet`) |
| `reviews_nag_mode{mode}` / `reviews_nag_tripped` | Is the nag off, shadow, digest or live, and has the cap circuit tripped? |

No series names a person: `/metrics` is unauthenticated, and the design keeps no list of who's behind. Per-person detail is in `/admin/nag-plan`.

## What the nag sent, and the PRs breaking the SLA

`reviews_nag_planned`, `reviews_nag_suppressed` and the per-login `reviews_nag_*_total` counters say what live *would* send, shadow included. These say what it really sent (`internal/server/metrics_nagsent.go`).

**A DM** is one person's local day with nag_plan rows in mode `live` and `sent = 1` (there is no separate sent table: `MarkNagSent` flags the day's would-send rows once Slack took the DM). Shadow never sends; redirect DMs go to one tester and are left out by their mode, as is a shadow row flagged on the day of a switch to live. A row past the DM's five lines (`over-5`, "and N more on your page") was never in the DM, and isn't counted even when flagged sent (under `NAG_CADENCE=prompt`, `MarkNagSentRun` flags a digest's or queue DM's "and N more" rows). A moved-on line has no line of its own and an escalation is no one's review. The admin's daily digest has no nag_plan rows and is not counted. Windows are by the DM's send time: the last 1, 7 and 30 days (24-hour multiples). Under `NAG_CADENCE=prompt`, each queue DM counts once per tick, as the day cap counts them.

| Series | Question | Definition | Window |
|---|---|---|---|
| `reviews_nag_sent_dms{days}` | How many DMs did the nag really send? | Live DMs, as above | last 1, 7, 30 days |
| `reviews_nag_sent_people{days}` | How many people got one? | Distinct recipients of those DMs (`LOGIN_ALIASES` folded) | last 1, 7, 30 days |
| `reviews_nag_sent_prs{role,days}` | What was in them? | PRs listed, each once per role in the window. `assigned`: "Reviews assigned to you today". `previous`: "from previous days": a reviewer row for a PR a live DM listed to that person on an earlier local day with no review by them since, plus the batches the DM carries from history with no row that tick (rebuilt: listed to them on an earlier day and, at the DM's time, still open, approved by nobody, not reviewed (approval, changes requested, comment review) or declined by them since, not already on a line, up to the list's five lines). `asked`: an ask (nag_plan court `asked`). `author`: "open too long" | DMs in the last 1, 7, 30 days |
| `reviews_nag_sent_outcome_prs{outcome,days}` | Did the reviewers act? | Each reviewer line (`assigned`, `previous`, `asked`; a line is a batch: a ticket, a #reviews message's group or a lone PR) once per DM, by what happened before that person's next DM with a reviewer line (`nag.Routings`, like `reviews_nag_acted_total`): `acted` (approved, changes requested or a comment review with a body or inline comments), `acked` ("I'll review this" in force, not acted yet), `declined` ("I can't review this"), `missed` (none of those, and the DM's local day is over), `left` (merged, closed, or approved, changes requested or a comment review by someone else first), `open` (the DM's day isn't over yet) | lines from DMs in the last 1, 7, 30 days |
| `reviews_sla_waiting_nag_prs{status[,reason]}` | Of the PRs breaking the 4-hour first-review SLA, which did the nag tell someone about, and why not the rest? | Exactly the PRs of `reviews_first_review_sla_waiting_prs{business_hours="4"}` (every repo the sync sees; it sums to that series), each once, first match wins (below) | now |

The statuses of `reviews_sla_waiting_nag_prs`, in the order they are tested:

| status | reason | Meaning |
|---|---|---|
| `nagged` | | In a reviewer line (assigned, previous or ask) of a live DM sent at or after it was last ready for review |
| `outside` | `not-policy-repo` | Not in `NAG_POLICY_REPOS`, and not a team rotation's PR (`NAG_TEAM_CHANNELS`: first posted in a team channel since `NAG_TEAM_CHANNELS_SINCE` and never in #reviews; such a PR is the nag's in any repo and gets its status from the plan below) |
| `outside` | `not-open` | Not in the sync's open PR list (the stats have it open; the nag's source doesn't) |
| `outside` | `no-facts` | Open, but without the facts the planner needs (it skips such a PR) |
| `outside` | `not-posted` | Under the #reviews gate (`NAG_REVIEWS_SINCE`), never posted in #reviews, and not a team rotation's PR |
| `outside` | `posted-before-since` | Under the #reviews gate, first posted before `NAG_REVIEWS_SINCE` |
| `outside` | `draft`, `wip`, `blocked`, `bot-authored`, `incomplete` | The nag's court is nobody's, for that reason (its facts disagree with the stats' ready state) |
| `author-court` | | The nag's court says it's the author's move (changes requested, or a comment review with no push since) |
| `held` | `gate-closed` | The #reviews gate (reader stale or failing) or the sync gate (no full sync since start, a policy repo stale) has the tick planning nothing; or it was posted in a team channel whose reader is stale (that channel plans nothing; tested before `not-policy-repo`) |
| `held` | `mode-off`, `mode-shadow`, ... | The nag isn't live, so nothing would be sent |
| `due-today` | | Routed to someone whose DM today hasn't gone and whose send slot is still ahead today |
| `due-next` | | Routed to someone, for their next DM: today's went already, their slot is over, or it's the weekend or a company holiday (`NAG_HOLIDAYS`) |
| `held` | `no-candidate`, `no-room`, `over-target`, `everyone-missed` | The planner holds it back with nobody to tell: its held-back code (`nag.HeldBackReason`; /nag's "Held back") |
| `held` | `over-5` | Routed, but past the five lines of that person's DM ("and N more on your page") |
| `held` | `not-allowlisted` | Routed to someone live doesn't DM (not on `NAG_LIVE_ALLOWLIST`) |
| `held` | `away`, ... | Any other suppress reason on its entry |
| `held` | `not-due` | In the reviewer's court but under the nag's own threshold: 8 working hours (4 for tier high, half that for a re-review), 9-5 weekdays in the person's zone (default New York), company holidays off; the SLA counts 4 business hours of the whole UTC weekday, so a PR can break the SLA long before the nag's threshold |
| `held` | `unplanned` | None of the above (the plan has no line for it): should stay 0 |

`held` and `outside` always carry `reason`; the others never do. The plan behind `due-*` and `held` is the live tick's plan (`Planner.Plan` in live, as `/nag`'s clean start reads nag_plan), rebuilt at most once a minute; every scrape classifies the current waiting set against it, so the sum is exact.

Caveats: "drafted" can't be told from the stats (no draft-time history), so a PR put back to draft after a DM counts as `missed` or `open`, not `left`. The rebuilt previous-days list doesn't know the author's court after someone else's review (no push history), so it can count a PR the DM left out.

Caveats: latency comes from merged PRs only, so PRs still waiting show up in the court series, not here. Re-review time is the current wait of open PRs, not completed cycles. Time is wall-clock; the nag's thresholds use working hours.

## Review load

One series per row of a review-load baseline report, plus cycle time and PR size. They cover **every repo the sync sees** (every non-archived repo of the mirror's org), not only the policy repos. Unless a row says otherwise the window is **PRs opened in the last 8 weeks**, about the span of the baseline.

The method:
- **Needs review** means merged, or open and not a draft. Bot authors are left out (GraphQL `Bot`, `[bot]` logins, `BOT_LOGINS` and the built-in denylist). A bridge-shipped PR counts for its real author, not the bridge's bot.
- **A review** is any submitted review by someone other than the author: approve, request changes, or comment, the last including a review that was only inline comments. A bot's review (coderabbitai, Copilot) makes a PR reviewed but is never anyone's load: that reading matches how the baseline counts time to first review and unreviewed merges. `LOGIN_ALIASES` pairs count as one person.
- **Load** counts each reviewer once per PR: a second review of the same PR is the same piece of work. This matches the baseline's "max per week"; counting every submitted review gives a higher number. Pairs and give/take use the same unit. Repo depth counts every submitted review ("3 or more reviews in that repo"), which matches the baseline's top reviewer shares. Approvals and lines approved count every approval.
- **Give/take** covers people who both reviewed and authored in the window (the baseline's 0.05 floor leaves out authors who never review; `/admin/review-load` shows them).
- **Business hours** are Monday to Friday in UTC, the whole 24 hours of each weekday, except company holidays (`NAG_HOLIDAYS`, by UTC date). A business day is 24 weekday hours.
- **Unknown, not guessed:** without the bridge's facts marker, a mirrored PR's draft state and whether a closed one merged are unknown. Those PRs are left out of every series below and counted in `reviews_stats_unknown_prs`.

| Series | Row | Definition |
|---|---|---|
| `reviews_stats_unknown_prs{fact}` | (all) | PRs left out because the mirror doesn't say: `draft` (open, draft state unknown), `merge` (closed, merged or not unknown) |
| `reviews_waiting_prs{business_days}` | Waiting queue | Ready PRs with no review, by business days since ready: `0-1`, `1-3`, `3-10`, `10-20`, `20+`. Target: none older than 3 business days. Any age: an old PR still waiting counts |
| `reviews_time_to_first_review_business_hours{quantile}`, `..._by_repo{repo,quantile}` | Time to first review | Business hours from ready to the first review by someone other than the author, a bot's included (p50, p75, p90). Target: p75 <= 4, p90 <= 8. The wall-clock `reviews_time_to_first_review_seconds` keeps its name and meaning |
| `reviews_review_load_gini` | Load per person | Gini coefficient of PRs reviewed per reviewer. Target < 0.3 |
| `reviews_review_load_over_2x_people` | Load per person | Reviewers doing more than twice an even share (PRs reviewed / reviewers). Target: 0 |
| `reviews_give_take_ratio{quantile}` | Give/take | PRs reviewed / PRs authored, across everyone who did both (quantiles 0, 0.25, 0.5, 0.75, 1) |
| `reviews_give_take_in_band_share` | Give/take | Share of those people inside 0.7 to 1.5 (the target) |
| `reviews_repo_qualified_reviewers{repo}` | Repo depth | People with 3 or more reviews in the repo in the last 90 days. Target: at least 4 |
| `reviews_repo_top_reviewer_share{repo}` | Repo depth | The busiest reviewer's share of the repo's reviews, last 90 days. Target <= 30% |
| `reviews_top_pairs_share` | Fixed pairs | Share of reviews from the top 20 author-reviewer pairs. Target <= 25% |
| `reviews_unreviewed_merged_prs{repo}` | Unreviewed merges | Merged with no review by someone other than the author (a bot's review counts, as in the baseline). With an approved lane (`APPROVED_LANE_REPOS`, e.g. a `docs` repo) the target is `sum(reviews_unreviewed_merged_prs{repo!="docs"}) == 0` |
| `reviews_approvals_without_comment_share` | Review depth | Share of approvals with no body and no inline comment. Track it |
| `reviews_lines_approved_per_week{quantile}` | Review depth | Changed lines (additions + deletions) of the PRs each approver approved, each PR once, per week, across approvers |
| `reviews_lines_approved_over_10k_people` | Review depth | Approvers above 10,000 lines a week. Flag anyone |
| `reviews_cycle_time_business_hours{quantile}`, `..._by_repo` | Cycle time | Business hours from ready to merge, merged PRs |
| `reviews_pr_size_lines{quantile}`, `..._by_repo` | PR size | Changed lines per PR without lockfiles and generated files (go.sum, package-lock.json, yarn.lock, *.pb.go, *.gen.go, vendor/, mock_*, ...) |
| `reviews_pr_size_over_400_share` | PR size | Share of PRs above 400 such lines |
| `reviews_waiting_over_30_days_prs` | Waiting queue | Ready PRs with no review, ready more than 30 calendar days ("older than 30 days") |
| `reviews_first_review_sla_missed_prs{business_hours}`, `_share`, `reviews_first_review_sla_waiting_prs` | SLA misses | PRs opened in the window whose first review came later than 4 (or 24) business hours, plus those still waiting past it; the share is over reviewed plus waiting-past-it |
| `reviews_first_review_over_business_hours_share{business_hours}` | Wait more than a business day | Share of reviewed PRs whose first review took longer than 4 or 24 business hours ("more than a business day" is `24`) |
| `reviews_review_load_max_per_week`, `reviews_review_load_peak_week` | Load per person | The busiest reviewer's PRs reviewed per week (the baseline's "max"), and the most anyone did in one week |
| `reviews_review_load_top_share{top}` | Top 5 / top 10 | Share of reviews by the 1, 5 and 10 busiest reviewers |
| `reviews_reviewers` | People who review | People with a review in the window |
| `reviews_needs_review_prs_per_week{scope}` | PRs needing review per week | `code` leaves out `APPROVED_LANE_REPOS`, `all` doesn't |
| `reviews_approvals_without_comment_share_by_reviewer{quantile}` | Review depth | No-comment share across the 10 busiest reviewers who approved (0 lowest, 1 highest) |

Not measurable from this data, and not faked: AI vs non-AI PRs (neither the seed nor the sync carries a marker), group claims and CODEOWNERS coverage (the sync doesn't read CODEOWNERS).

No series names a person. Per-person numbers (reviews and PRs authored a week, give/take, lines approved, with no capacity weights) are on `/admin/review-load`. `/admin/digest` previews the five oldest waiting PRs, repos below 4 qualified reviewers and people above 2x an even share. It is a page only: nothing sends it.

How Gitea data differs from GitHub's:
- The mirror stamps a PR 1-2 minutes after GitHub. The facts marker carries GitHub's created time; without it the mirror's is used.
- A review that was only inline comments arrives as its comments. They are grouped back into one review per person, split at a 30-minute gap. An approval counts as commented when it had a body or the same person's inline comments in the 6 hours before it.
- A review with neither a body nor inline comments isn't mirrored.
- A PR opened and closed between two bridge runs never reaches Gitea.
- A Gitea reviewer's approval counts for that person; on GitHub it reads as the bridge App's.
