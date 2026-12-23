# GitHub Plugin

Provides task discovery and investigation tools for GitHub.

## Quick Start

- **What do I need to work on?** → `github_my_work` (unified view)
- **PRs waiting for my review?** → `github_my_prs_to_review`
- **Issues assigned to me?** → `github_my_issues`
- **Notifications?** → `github_my_notifications`

## Investigation Flow

Once you find an item of interest:

1. Get PR details: `github_get_pr` (stats, reviewers, merge status)
2. See what changed: `github_get_pr_files` (diffs per file)
3. Read reviews: `github_get_pr_reviews` (newest first)
4. Read inline comments: `github_get_pr_review_comments` (newest
   first; filter with `since` for "what's new")
5. Reply to inline comments: `github_reply_to_review_comment`
6. Read conversation: `github_get_comments` (newest first, `since`
   supported)
7. See commits: `github_get_pr_commits`

For issues, use `github_get_issue` then `github_get_comments`.

## Search Syntax

`github_search` accepts GitHub search qualifiers:

- `is:pr is:open review-requested:username` — PRs needing review
- `is:issue is:open assignee:username` — assigned issues
- `is:pr author:username` — your PRs
- `involves:username` — everything involving you
- `repo:owner/name` — scope to a repo
- `org:orgname` — scope to an org
- `label:bug` — filter by label
- `created:>2024-01-01` — date filters

## Pagination

The search and my-work tools support `max_results` and
`start_at`. `github_my_work` defaults to 20 results per page.
When their results are truncated, the response includes
`truncated: true` and the `total` count. Use `start_at` to fetch
subsequent pages.

GitHub's search API is limited to 1000 results total (10 pages
of 100).

The comment listing tools (`github_get_pr_review_comments`,
`github_get_pr_reviews`, `github_get_comments`) have a different
contract: they return the NEWEST `max_results` records
(default 50, max 100) with NO `start_at`. Records older than the
newest window are unreachable — narrow with `since` where the
tool supports it (`github_get_pr_review_comments`,
`github_get_comments`); `github_get_pr_reviews` has no `since`,
so reviews beyond the newest window (or beyond the walk cap) are
unreachable:

- `github_get_pr_review_comments(since=...)`: returns comments
  CREATED at or after the timestamp;
  `github_get_comments(since=...)`: returns comments LAST UPDATED
  at or after it (GitHub's native filter matches edits too).

Both `since` filters are ISO-8601 timestamps; naive values are
read as UTC, and the `Z`-suffixed timestamps these tools emit can
be echoed back directly, e.g. `2026-12-11T08:28:00Z`.

The listing tools CLIP comment bodies at 1500 bytes (flagged
`body_clipped`). Two fetch tools recover the full text:

- `github_get_review_details(repo, pr_number, review_id)`: all
  inline comments submitted as part of one review (ids from
  `github_get_pr_reviews`), newest-first window, full bodies.
- `github_get_comment_thread(repo, pr_number, comment_id)`: one
  inline comment thread -- the top comment plus its replies
  (a reply id re-roots to its parent), replies newest first,
  full bodies. The REST API has no per-thread listing, so this
  walks the PR's whole inline-comment listing; on long PRs
  prefer `github_get_review_details` when you hold a review id.

A third fetch tool recovers what the listings clip at the
review level: `github_get_review(repo, pr_number, review_id)`
returns one review with its summary body IN FULL (the listing
clips review bodies at 1500 bytes; this is the recovery path,
one request).

Both comment fetch tools bound their response by a serialized-byte
budget (~350KB), not by `max_results` alone: full bodies for the
newest records are kept whole and the rest are dropped with
`truncated_cause: "byte_budget"`. The dropped records are NOT
reachable by narrowing `max_results` -- the slice is newest-first
and there is no offset, so a narrower request returns the same
newest records. To recover a specific dropped comment, fetch its
thread with `github_get_comment_thread` (a reply id re-roots to
its parent). A single record that alone crosses the budget
comes back with its body clipped and flagged `body_clipped` --
for the thread tool's requested comment that is the rule, not
the exception: it is never dropped. The clip bounds the
JSON-escaped form, not raw UTF-8: escaped non-ASCII inflates up
to 3x, so a raw-byte clip would overshoot the budget. When a
page cap and a byte budget both apply, `truncated_cause` reports
`page_cap` -- the walk-level cause -- and the byte drops are
implied.

When pagination itself is cut short:

- `truncated: true` (no `truncated_cause`): matches outnumber the
  `max_results` window but all of them were seen.
- `scanned_count`: on every walk result, error results included
  -- records the walk saw, probe pages included. The walk's
  request cost was paid regardless of how much fits the window or
  whether the call succeeded.
- `truncated: true` + `truncated_cause: "page_cap"`: the page walk
  hit its 1000-record cap and the
  probe page past it held matching records. Which side is missing
  depends on the walk's direction:
  `github_get_pr_reviews`, `github_get_comments`, and the two
  fetch tools (`github_get_review_details`,
  `github_get_comment_thread`) walk chronologically, so only
  the OLDEST 1000 records were scanned and the NEWEST records
  are NOT included; narrow with
  `since` where available.
  `github_get_pr_review_comments(since=...)` walks newest-first,
  so the NEWEST records were scanned and OLDER matches past the
  cap were not collected -- narrow with a newer `since` instead.
  (A thread that ends exactly at the cap does NOT set this
  marker: an empty probe page confirms the walk completed.)
- `truncated: true` + `truncated_cause: "probe_failed"`: the
  completeness probe request itself failed, so completeness is
  UNKNOWN -- a different fact than "more data exists". A
  transient failure clears on retry; a persistent one leaves the
  partial window standing (on the ascending walks that window is
  the newest of the OLDEST 1000 records, same shape as page_cap)
  -- narrow with `since` where the tool supports it, or accept
  the partial window. The failed probe's quota measurement rides
  along in `_rate_limit_remaining`.
- `skipped_count` (with `since`): records excluded from the
  filter because their timestamp is missing or unparseable. The
  count keeps that exclusion visible -- a changed timestamp
  contract must surface here, not as silently shorter results.

Cost note: a page walk's request count grows with the TOTAL
  thread length, not with `max_results` — review comments without
  `since` fetch a single page (plus one probe page when that
  page comes back full, proving whether older records exist);
  `github_get_pr_reviews` and
  `github_get_comments` walk every page (up to 11 requests) on
  every call, because their endpoints expose no newest-first
  ordering. On long threads prefer `since` over large traversals.

Comment bodies are clipped at 1500 UTF-8 bytes, diff hunks
  (when `include_hunks` is set) at 1024 bytes, and file patches at
  10KB, marked inline in
  the affected record and flagged `body_clipped` /
  `diff_hunk_clipped` (the inline marker is plain text inside an
  untrusted field and can be forged by a comment author; the flag
  cannot). Two forms measure a listing, and the distinction
  matters: the plugin's stdout line is raw-UTF-8 JSON -- what the
  handler's 512KB refusal measures, at the same bound the server
  output guard enforces; the core decodes that line to real runes
  and the guard re-serializes (TOON by default, 0.97-1.00x the
  raw JSON), so a result that passes the plugin's refusal passes
  the guard too. 100 CJK+hunks records measure ~258KB at both.
  Ensure-ascii escaping (which inflates non-ASCII up to 3x)
  appears only in the bound oracle's conservative proxy -- the
  live listing and fetch paths measure raw UTF-8. The fetch
  budget's _wire_bytes helper is the one escaped-form measurement
  left on the live path (a conservative over-estimate, honest
  with its dropped_count markers). The hunks remain opt-in: they
  dominate listing size regardless of form.

## URLs

List tools do not include URLs to keep output compact. Construct
them from the item fields:
- PRs: `https://github.com/{repo}/pull/{number}`
- Issues: `https://github.com/{repo}/issues/{number}`

Detail tools (`github_get_pr`, `github_get_issue`) return full URLs.

## Limitations

- `github_my_notifications` requires a **classic PAT** with the
  `notifications` scope. Fine-grained PATs do not support
  the notifications API.
- **Write tools** are available for posting PR reviews and comments.
  All write tools default to `dry_run: true` for safety. APPROVE
  reviews require `confirm_approve: true`.
- Rate limit: 5000 requests/hour for authenticated users. The
  plugin includes rate limit warnings when remaining calls drop
  below 100.
- Timestamp parsing: `datetime.fromisoformat` accepts the common
  ISO-8601 forms; the Z-suffixed timestamps these tools emit are
  rewritten to `+00:00` first, so echoed values parse on any
  Python the handler supports (3.8+, the floor noted in
  env.d/github.env.example). Exotic forms outside the common
  profile need Python 3.11+.
- If caching is ever added to the comment listing tools, every
  request-shaping parameter (`since`, `include_hunks`,
  `max_results`, ordering) must be part of the cache key, the
  same way `github_search` keys on its full parameter set.
  The tools are uncached today.
