# reviews

A PR review dashboard and review nag bot. It shows open PRs across an organization's repos, grouped by ticket key and
classified by who has to act next, publishes review-load metrics for Prometheus, and (optionally) DMs reviewers on
Slack about the reviews routed to them.

It reads a read-only GitHub mirror on Gitea and stores state in local SQLite. The service
holds no GitHub credential and makes no GitHub call.

## Quick start

```
export GITEA_URL=https://git.example.com GITEA_TOKEN=...   # read-only token
export GITEA_MIRROR_BOT=mirror-bot                         # the mirror bot's Gitea login
export GITHUB_ORGS=acme                                   # the GitHub org the mirror stands for
make build
./reviews                                                 # dashboard on :8080
```

Open http://localhost:8080.

```
./reviews --port 3000 --db ./reviews.db   # custom port and database
./reviews sync [--verbose]                # one-shot sync, print a summary
./reviews import-seed history-seed.json   # once: PR history from before the mirror began
./reviews chunk --git-dir DIR --base-sha SHA --head-sha SHA [--diff FILE] [--repo OWNER/NAME --number N]
                                          # one PR head's review chunks as JSON (see internal/chunk)
```

## What it does

- Syncs open PRs (and merged and closed history) from every non-archived repo of the mirror's org.
- Classifies each PR: needs review, author's court, approved, skipped (see DESIGN.md).
- Groups PRs by ticket key from the title (`[A-Z]+-\d+`), sorted by last activity.
- `/metrics`: review-load and wait-time series for Prometheus (see METRICS.md).
- `/nag`, `/me`, `/admin`: the review nag's plan, each reviewer's own page, and admin tools.
- The nag (off by default) routes PRs waiting for review to reviewers by fair share and DMs them on Slack once a day.
- `reviews chunk` splits one PR head's diff (merge base to head) into chunks a reviewer must read, may skim or need
  not read, each with a reason: Go by top-level declaration, other files by hunk context, file rules as data in
  `internal/chunk/rules.json`. Test code folds only when it is new (a Go declaration that doesn't exist on base, or
  a whole new file); any change to existing test code is review. No model call, no network, no code text in its
  output: a Go chunk's symbol is the declaration's name, every other chunk's symbol is null. The review runner
  stores the result per head; `GET /api/prs/{owner}/{repo}/{number}/chunks` serves the latest, with `stale: true`
  when the PR has moved past the head it chunked and `synced_head_sha`, the head the last sync saw (null when the
  PR isn't in the database), so a reader can tell chunks ahead of the sync from chunks behind it.
- Serves sets of PRs and their stored reviews: `GET /api/sets` (the open PRs that belong together, once one is posted in
  the review channel), `GET /api/sets/{id}` and `GET /api/prs/{owner}/{repo}/{number}/review` (findings joined to
  chunks, scores, what a person must read, what is out of date; `?format=md` for agents). See
  [docs/api.md](docs/api.md); `make sample` starts a local server with made-up data to build a UI against.
- Serves the same over MCP at `/mcp` (`list_sets`, `get_review`, `kick_review`), with its own OAuth sign-in:
  `claude mcp add --transport http reviews https://reviews.example.com/mcp`.

## Configuration

Everything site-specific comes from the environment. No site setting has a default in code: an unset setting means
"none" (the startup log lists the unset ones).

### Sources

| Variable | Meaning | Example |
|---|---|---|
| `GITEA_URL`, `GITEA_TOKEN` | The Gitea instance holding the GitHub mirror, and a read-only token. Required to sync. | `https://git.example.com` |
| `GITEA_MIRROR_BOT` | The Gitea login of the bot that mirrors GitHub PRs into Gitea; it also prefixes the bot's markers (`<!-- <login>:pr-facts ... -->`). Required with `GITEA_URL`: the service refuses to start without it. | `mirror-bot` |
| `GITEA_ORG` | The Gitea org the mirrored repos live in (default `github`). | `github` |
| `GITHUB_ORGS` | The GitHub org(s) the mirror stands for, comma-separated. Empty: no sync. | `acme` |
| `JIRA_BASE_URL`, `JIRA_EMAIL`, `JIRA_TOKEN` | Optional Jira, for ticket titles. | `https://acme.example.com` |
| `CHUNK_RESULTS_DIR` | Optional: the review runner's results tree, read for `GET /api/prs/{owner}/{repo}/{number}/chunks` (`OWNER/REPO/N/chunks/latest.json`). Unset: that route answers 404. The set and review routes read `sets/ID/REVISION/*.json` under it. | `/var/lib/review-runner/results` |
| `RESULTS_API_TOKEN` | The review scheduler's bearer token. It reads the list of sets, `GET /api/sets`, and nothing else. Keep it on the host. | |
| `RESULTS_KICKS_PER_DAY` | Kicks one set may get in a UTC day. | `3` |
| `RISK_TIERS_PATH` | Optional JSON file of risk tiers per open PR (`{"prs":[{"repo":"api","github":12,"tier":"high"}]}`); shows a badge and tightens nag thresholds. | `/var/lib/tiers/last-run.json` |

### Sign-in

Reading a review and asking for one need a person who signed in with Google and is on a team. The dashboard, `/nag`, `/me`
and `/metrics` stay open. An admin puts people on teams at `/admin`, and ties each GitHub login to an email and a Slack
account first: the service takes nobody on a team without all three. Leaving the last team ends the access at once. People who
signed in with Google and aren't on a team are listed there too.

Admins are the emails in `ADMIN_EMAILS`. They sign in the same way, in a browser, and need no team. Without a client id and secret sign-in is off: reviews and kicks answer 404, there is no `/mcp`, and the log
says so once at the start. See [docs/api.md](docs/api.md#sign-in).

| Variable | Meaning | Example |
|---|---|---|
| `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET` | A Google OAuth client of type "Web application". Its redirect URI is `PUBLIC_URL` and `/auth/google/callback`. | |
| `ALLOWED_EMAIL_DOMAIN` | The Google Workspace domain people's accounts must be in. Unset: nobody gets in. | `example.com` |
| `ADMIN_EMAILS` | Who may use `/admin`, by the email they sign in with. Empty: nobody. | `alice@example.com,bob@example.com` |
| `PUBLIC_URL` | Also the sign-in's address: https (or http on localhost), without a path. | `https://reviews.example.com` |
| `GOOGLE_ISSUER` | Another OpenID Connect issuer, for tests. | |

### Identity

| Variable | Meaning | Example |
|---|---|---|
| `BOT_LOGINS` | Logins that are bots even if GitHub calls them users. | `ci-bot,deploy-bot` |
| `BRIDGE_APP_LOGIN` | GitHub login of the app that ships Gitea PRs to GitHub. | `acme-bridge` |
| `BRIDGE_LOGIN_MAP` | Gitea login to GitHub login, `gitea=github,...`. | `alice=alice-gh` |
| `LOGIN_ALIASES` | One person's old and new login, `old=new,...`. | `bob-old=bob` |

### Dashboard and metrics

| Variable | Meaning | Example |
|---|---|---|
| `PUBLIC_URL` | The dashboard's public URL, for links in DMs. | `https://reviews.example.com` |
| `NAG_POLICY_REPOS` | Repos (`owner/repo`) the nag and the SLA series cover. Empty: none. | `acme/api,acme/web` |
| `APPROVED_LANE_REPOS` | Repo names where merging without review is the approved process. | `docs` |
| `DIGEST_LEADS` | Logins the weekly digest (`/admin/digest`) is for. | `alice,bob` |

### Nag

| Variable | Meaning | Example |
|---|---|---|
| `NAG_LINK_KEY` | Signs the links in DMs. Unset: a key the service makes once and keeps in its database. Coming from a version with `ADMIN_TOKEN`, set it to that value, or the links in DMs already sent stop working. | |
| `NAG_MODE` | `off` (default), `shadow` (plan only), `digest` (one daily DM to the admin), `redirect` (every DM to one Slack user), `live`. | `shadow` |
| `NAG_ENABLED`, `NAG_DRY_RUN` | `NAG_ENABLED=false` or `NAG_DRY_RUN=true` caps any mode at shadow. | `true`, `false` |
| `NAG_ADMIN_LOGIN` | The admin's GitHub login (digest recipient; never routed reviews). | `alice` |
| `NAG_LIVE_ALLOWLIST` | Logins live mode may DM. Required for live. | `alice,bob,carol` |
| `NAG_REDIRECT_SLACK_ID` | The Slack user every DM goes to in redirect mode. | `U1000001` |
| `NAG_CADENCE` | `daily` (default) or `prompt`. | `daily` |
| `NAG_THRESHOLD_DAYS` | Days open before an author hears their PR is open too long (default 7). | `7` |
| `NAG_BOOSTS` | JSON routing nudges by path: `[{"login":"bob","paths":["api/billing/**"],"weight":0.5}]`. | |
| `NAG_HOLIDAYS` | Company holidays, `YYYY-MM-DD,...`, treated like a Saturday. A malformed date refuses to start. | `2026-12-25` |
| `SLACK_BOT_TOKEN` | Slack bot token (DMs; `channels:history` for the channel readers). | |
| `SLACK_MAPPINGS` | `login=SLACKID[:Zone],...`. | `alice=U1000001:America/Chicago` |
| `NAG_REVIEWS_CHANNEL`, `NAG_REVIEWS_SINCE` | A Slack channel where PRs are posted for review, and the date from which a post counts; only posted PRs are nagged. | `C1000001`, `2026-11-01` |
| `NAG_REVIEWS_POSTED_FILE` | Hand-kept list of posted PRs, `owner/repo#123 <RFC 3339 time>` per line. | |
| `NAG_TEAM_CHANNELS`, `NAG_TEAM_CHANNELS_SINCE` | Team review channels, `team=channelID[:name],...`; a PR posted only there rotates within the team. | `web=C1000002` |
| `NAG_TEAMS_OFF` | Teams that don't count for teammates-first routing. | `web` |
| `NAG_VERBOSE` | `true` logs every tick. | |

Example `.env` for a local trial (all values made up):

```
GITEA_URL=https://git.example.com
GITEA_TOKEN=xxxxxxxx
GITEA_MIRROR_BOT=mirror-bot
GITHUB_ORGS=acme
NAG_POLICY_REPOS=acme/api,acme/web
NAG_ADMIN_LOGIN=alice
NAG_MODE=shadow
PUBLIC_URL=http://localhost:8080
```

## Requirements

- Go (see `go.mod`); no CGO (pure-Go SQLite).
- A Gitea instance mirroring the GitHub org, and a read-only token for it.
