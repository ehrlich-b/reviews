#!/usr/bin/env python3
"""Generate the made-up #reviews fixture for reader_test.go.

    python3 genfixture.py   (run from this directory)

It writes history.json (top-level messages, newest first), replies.json (thread replies) and expected.json. Every
message, user, repo and PR number here is invented. expected.json is ground truth recorded while the messages are
built (which PRs each message links, counted or not), not the output of the Go parser, so the test checks the
parser against an independent count. The output is deterministic: the same script always writes the same files.
"""
import json
import random
from datetime import datetime, timedelta, timezone

rng = random.Random(20261204)
UTC = timezone.utc
ORG = "acme"
REPOS = ["catalog", "cms", "connect", "bolt", "agora", "deploy", "mesh", "echo", "galaxy", "pubsite", "slate"]
USERS = ["U1%07d" % n for n in range(101, 113)]
TITLES = ["Add retry to the export job", "Fix pagination on the list view", "Bump the logging library",
          "Show a spinner while saving", "Cache the settings lookup", "Remove the unused feature flag",
          "Validate the upload size", "Speed up the nightly report", "Rename the status column",
          "Handle an empty response from the search API", "Add a health check endpoint", "Tidy the config loader"]

START = datetime(2026, 5, 4, 13, 0, tzinfo=UTC)
NOV1 = datetime(2026, 11, 1, 4, 0, tzinfo=UTC)  # midnight New York
NEWEST = datetime(2026, 11, 10, 11, 30, 0, 104200, tzinfo=UTC)
TOTAL_TOP = 600
SINCE_NOV1 = 70  # 51..75 so the reader takes 3 pages of 25

# The PRs reader_test.go names. Every other PR number is below 9000, so the test's own 9000+ PRs are never in it.
REPOST = ("cms", 4101, datetime(2026, 10, 28, 15, 2, 11, 200100, tzinfo=UTC), datetime(2026, 11, 9, 16, 20, 5, 300200, tzinfo=UTC))
MAY_ONLY = ("connect", 3101, datetime(2026, 5, 12, 14, 0, 0, 500100, tzinfo=UTC))
EXISTS = ("catalog", 5101)
BROADCAST = ("pubrest", 2101)


def ts(t):
    return "%d.%06d" % (int(t.timestamp()), t.microsecond)


def url(repo, n, scheme="https", org=ORG, suffix=""):
    return "%s://github.com/%s/%s/pull/%d%s" % (scheme, org, repo, n, suffix)


# Link forms. Each returns (text, counted PRs as (repo, number), uncounted links' PRs).
def form_plain(r, n):
    return "<%s>" % url(r, n), [(r, n)]


def form_label(r, n):
    return "<%s|%s#%d>" % (url(r, n), r, n), [(r, n)]


def form_full_label(r, n):
    u = url(r, n)
    return "<%s|%s>" % (u, u.split("://", 1)[1]), [(r, n)]


def form_http(r, n):
    return "<%s|%s>" % (url(r, n, scheme="http"), r), [(r, n)]


def form_changes(r, n):
    return "<%s|%s>" % (url(r, n, suffix="/changes"), r), [(r, n)]


def form_anchor(r, n):
    return "<%s>" % url(r, n, suffix="/changes#top"), [(r, n)]


def form_slash(r, n):
    return "<%s>" % url(r, n, suffix="/"), [(r, n)]


def form_files(r, n):
    return "<%s|files>" % url(r, n, suffix="/files"), [(r, n)]


def form_case(r, n):
    return "<%s>" % url(r.capitalize(), n, org="Acme"), [(r, n)]


def form_codeblock(r, n):
    return "```%s```" % url(r, n), [(r, n)]


FORMS = [form_plain, form_plain, form_plain, form_label, form_label, form_full_label, form_full_label, form_http,
         form_changes, form_anchor, form_slash, form_files, form_case, form_codeblock]

# Links that are never PRs in GITHUB_ORGS: they go in messages and must not count.
NOISE = [
    "<https://github.com/acme/catalog/actions/runs/101/job/202?pr=3|ci>",
    "<https://github.com/acme/handbook/blob/main/arch/pairing.md>",
    "<https://github.com/other/catalog/pull/5>",
    "<https://git.example.com/github/catalog/pulls/5>",
    "<https://example.slack.com/archives/C1000009/p1784000000000100|thread>",
    "<https://example.com/x|https://github.com/acme/catalog/pull/8999>",
    "see github.com/acme/catalog/pull/8998 (no scheme)",
]

used = set()


def fresh_pr():
    while True:
        r = rng.choice(REPOS)
        n = rng.randint(10, 8900)
        if (r, n) not in used and (r, n) not in {REPOST[:2], MAY_ONLY[:2], EXISTS, BROADCAST}:
            used.add((r, n))
            return r, n


def message_text(prs, extra_noise=False):
    """A message linking prs (a list of (repo, n)), with a made-up title; returns text and counted PRs."""
    key = "[ABC-%d] " % rng.randint(100, 999) if rng.random() < 0.6 else ("[No ticket] " if rng.random() < 0.2 else "")
    lines = [key + rng.choice(TITLES)]
    counted = []
    for i, (r, n) in enumerate(prs):
        text, c = rng.choice(FORMS)(r, n)
        lines.append(("• " if len(prs) > 1 else "") + text)
        counted += c
    if prs and rng.random() < 0.05:  # the same PR linked twice in one message
        r, n = prs[0]
        lines.append("again <%s|#%d>" % (url(r, n), n))
    if extra_noise:
        lines.append(rng.choice(NOISE))
    if rng.random() < 0.1:
        lines.append("<!subteam^S1000001>")
    return "\n".join(lines), counted


# Message times: TOTAL_TOP - SINCE_NOV1 between START and the day before NOV1, SINCE_NOV1 between NOV1 and NEWEST.
def spread(a, b, k):
    span = (b - a).total_seconds()
    out = sorted(a + timedelta(seconds=rng.random() * span, microseconds=rng.randint(0, 999) * 100) for _ in range(k))
    return [t.replace(microsecond=(t.microsecond // 100) * 100 + 9) for t in out]


before = spread(START, NOV1 - timedelta(hours=6), TOTAL_TOP - SINCE_NOV1 - 3)  # 3 fixed messages added below
after = spread(NOV1 + timedelta(hours=10), NEWEST - timedelta(minutes=5), SINCE_NOV1 - 2)  # REPOST's 2nd + NEWEST

messages = []  # (time, text, counted PRs, user, is thread parent)
posted_prs = []
for t in before + after:
    if posted_prs and rng.random() < 0.09:  # a repost of an earlier PR
        prs = [rng.choice(posted_prs)]
    else:
        prs = [fresh_pr() for _ in range(rng.choices([0, 1, 2, 3, 4], [2, 60, 20, 12, 6])[0])]
    text, counted = message_text(prs, extra_noise=rng.random() < 0.06)
    posted_prs += [p for p in prs if p not in posted_prs]
    messages.append((t, text, counted, rng.choice(USERS)))

# Every form and every kind of noise at least once.
for i, f in enumerate(FORMS):
    r, n = fresh_pr()
    text, counted = f(r, n)
    messages.append((before[i * 7] + timedelta(seconds=1), "form check\n" + text, counted, USERS[0]))
for i, noise in enumerate(NOISE):
    messages.append((before[i * 11] + timedelta(seconds=2), "not a PR here: " + noise, [], USERS[1]))
messages.append((REPOST[2], "please review\n<%s>" % url(REPOST[0], REPOST[1]), [REPOST[:2]], USERS[2]))
messages.append((REPOST[3], "still waiting on this one\n<%s|%s#%d>" % (url(REPOST[0], REPOST[1]), REPOST[0], REPOST[1]),
                 [REPOST[:2]], USERS[2]))
messages.append((MAY_ONLY[2], "<%s>" % url(MAY_ONLY[0], MAY_ONLY[1]), [MAY_ONLY[:2]], USERS[3]))
messages.append((before[len(before) // 2] + timedelta(seconds=3), "<%s>" % url(*EXISTS), [EXISTS], USERS[4]))
messages.append((NEWEST, "[No ticket] Tidy the config loader", [], USERS[5]))
messages.sort(key=lambda m: m[0], reverse=True)

# Thread parents: a few messages get replies.
parents = [m for m in messages if m[2]][5:400:11]
history = []
for t, text, counted, user in messages:
    m = {"type": "message", "ts": ts(t), "user": user, "text": text}
    if any(p[0] == t for p in parents):
        m["thread_ts"] = ts(t)
    history.append(m)

# Replies: 35, seven of them linking PRs never posted top-level (one of them BROADCAST), some linking top-level PRs.
reply_only = [BROADCAST] + [fresh_pr() for _ in range(6)]
replies = []
for i in range(35):
    pt = parents[i % len(parents)][0]
    rt = pt + timedelta(hours=1 + i % 20, seconds=i)
    if rt > NEWEST:
        rt = pt + timedelta(seconds=30 + i)
    if i < len(reply_only):
        r, n = reply_only[i]
        text = "also needs <%s|%s#%d>" % (url(r, n), r, n)
    elif i % 5 == 0:
        r, n = parents[i % len(parents)][2][0]
        text = "updated <%s>" % url(r, n)
    else:
        text = rng.choice(["bump", "approved", "lgtm", "left a few comments", "can someone take this one?", "thanks!"])
    replies.append({"type": "message", "ts": ts(rt), "user": rng.choice(USERS), "text": text, "thread_ts": ts(pt)})
replies.sort(key=lambda m: m["ts"], reverse=True)


def key(p):
    return "%s/%s#%d" % (ORG, p[0].lower(), p[1])


first, count, since = {}, {}, set()
for t, _, counted, _ in sorted(messages, key=lambda m: m[0]):
    for p in set(counted):
        k = key(p)
        count[k] = count.get(k, 0) + 1
        if k not in first:
            first[k] = ts(t)
        if t >= NOV1:
            since.add(k)
expected = {
    "top_level": len(messages),
    "top_level_since_nov1": sum(1 for m in messages if m[0] >= NOV1),
    "replies": len(replies),
    "messages": len(messages) + len(replies),
    "prs_top_level": len(first),
    "prs_since_nov1": len(since),
    "posted_more_than_once": sum(1 for c in count.values() if c > 1),
    "reply_only_prs": sorted(key(p) for p in reply_only),
    "first_posted": dict(sorted(first.items())),
    "newest_ts": ts(NEWEST),
    "repost": {"key": key(REPOST[:2]), "first": ts(REPOST[2]), "since_nov1": ts(REPOST[3])},
    "may_only": key(MAY_ONLY[:2]),
    "exists": key(EXISTS),
    "broadcast": key(BROADCAST),
}
assert 51 <= expected["top_level_since_nov1"] <= 75, expected["top_level_since_nov1"]
assert all(key(p) not in first for p in reply_only)


def dump(path, ms):
    with open(path, "w") as f:
        f.write("[\n" + ",\n".join(json.dumps(m, indent=0, ensure_ascii=False) for m in ms) + "\n]\n")


dump("history.json", history)
dump("replies.json", replies)
with open("expected.json", "w") as f:
    json.dump(expected, f, indent=1)
    f.write("\n")
