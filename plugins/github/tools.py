"""GitHub tool implementations."""

import base64
import hashlib
import json
import re
from datetime import datetime, timezone

import handler

_VALID_ORG = re.compile(r"^[a-zA-Z0-9._-]+$")
_VALID_REPO = re.compile(r"^[a-zA-Z0-9._-]+/[a-zA-Z0-9._-]+$")
_VALID_FILTER = {"assigned", "created", "mentioned", "subscribed", "repos", "all"}
_VALID_PR_STATE = {"open", "closed", "all"}
_RATE_LIMIT_WARN = 100
_MAX_CONTENT_BYTES = 50000
_MAX_DIR_ENTRIES = 200
_MAX_DIFF_HUNK_BYTES = 1024
_MAX_PATCH_BYTES = 10 * 1024

# Serialized-byte budget for the fetch tools and the file listing.
# Budgeting the JSON wire form is a conservative proxy for the
# server guard's TOON wire (measured to exceed JSON by under 1% on
# mixed content); the margin below the 512KB guard absorbs that
# difference plus the envelope.
_MAX_FETCH_RESULT_BYTES = 350 * 1024


def _clip_text(text, limit):
    """Clip text to limit UTF-8 bytes with an inline byte marker.

    The server's output guard measures SERIALIZED bytes, so the clip
    bounds the encoded form, not the char count: ASCII keeps `limit`
    chars, 3-byte CJK keeps limit/3. The guard truncates the tail of
    oversized output silently, so anything returned must be bounded
    in the unit the guard measures.

    Returns (text, clipped). clipped is False for input under the
    limit, so callers can set a structured per-record flag: the
    inline marker is plain text inside an untrusted field and a
    comment author can forge it; the flag cannot be forged.
    """
    text = text or ""
    total = len(text.encode("utf-8"))
    if total <= limit:
        return text, False
    clipped = text.encode("utf-8")[:limit].decode("utf-8", errors="ignore")
    return clipped + f" [... {total} bytes total, clipped]", True


_MAX_COMMENT_BODY_BYTES = 1500
_MAX_PAGES = 10


def _parse_iso8601(text):
    """Parse an ISO-8601 timestamp as an aware datetime (UTC when
    naive); returns None if unparseable.

    Accepts the Z suffix GitHub emits (rewritten to +00:00 so the
    value parses on any supported Python) and treats naive values
    as UTC, so comparisons never mix naive and aware datetimes.
    """
    if not isinstance(text, str) or not text.strip():
        return None
    text = text.strip()
    if text.endswith("Z"):
        text = text[:-1] + "+00:00"
    try:
        parsed = datetime.fromisoformat(text)
    except ValueError:
        return None
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=timezone.utc)
    return parsed


def _parse_since(value):
    """Parse the `since` param (ISO-8601; naive means UTC).

    Returns (datetime, None) on success, (None, error dict) on bad
    input so callers get a validation error, not a handler error.
    """
    parsed = _parse_iso8601(value)
    if parsed is None:
        return None, {"error": "since must be an ISO-8601 timestamp, e.g. 2026-12-11T08:00:00Z"}
    return parsed, None


class _WalkFailed(Exception):
    """Mid-walk HTTP failure; the whole call fails rather than
    return a silently partial result.

    Carries the failing response's (status, body, headers) and the
    records the walk already scanned, so the caller can build an
    error result that reports the spend -- the walk paid for those
    requests whether the thread resolved or not.
    """

    def __init__(self, status, body, headers, scanned=0):
        super().__init__(f"HTTP {status}")
        self.status = status
        self.body = body
        self.headers = headers
        self.scanned = scanned


def _probe_page(path, base_query, page, headers):
    """Fetch the diagnostic page past a walk's stopping point.

    The probe is spent only when a walk reaches its cap or its
    window page comes back full; its records are diagnostic, not
    data. A failed probe proves nothing -- completeness stays the
    caller's unknown -- but its response still carries the freshest
    quota measurement the call saw, so the headers come back either
    way: a transport failure carries no measurement, and headers,
    the walk's own last one, is then the freshest the call saw.
    Returns (ok, body, headers).
    """
    query = dict(base_query)
    query["page"] = str(page)
    status, body, probe_headers = handler.http("GET", path, query=query)
    ok = 200 <= status < 300 and isinstance(body, list)
    return ok, body, probe_headers or headers


def _walk_ascending(path, base_query, record_fn):
    """Walk a chronologically-ascending listing to its end.

    Returns (records, scanned_count, page_cap, probe_failed, headers)
    with records in ascending order. page_cap is True when the walk
    stopped at _MAX_PAGES and a probe page past the cap held records;
    probe_failed is True when that probe request itself failed, so
    completeness stays unknown -- a different fact than "more data
    exists", and the failed response's quota measurement still rides
    in the returned headers. A full page at the cap does not prove
    the listing continues: a thread of exactly 1000 records ends on
    a full page, and the probe is spent only when the cap was
    reached. Raises _WalkFailed on any page's HTTP failure; records
    from earlier pages are discarded.
    """
    records = []
    scanned = 0
    page_cap = False
    probe_failed = False
    page = 1
    while True:
        query = dict(base_query)
        query["per_page"] = "100"
        if page > 1:
            query["page"] = str(page)
        status, body, headers = handler.http("GET", path, query=query)
        if status < 200 or status >= 300 or not isinstance(body, list):
            raise _WalkFailed(status, body, headers, scanned)
        records.extend(record_fn(r) for r in body)
        scanned += len(body)
        if len(body) < 100:
            break
        if page >= _MAX_PAGES:
            # A full page 10 does not prove the listing continues: a
            # thread of exactly 1000 records ends on a full page.
            ok, p_body, headers = _probe_page(path, query, page + 1, headers)
            if ok:
                scanned += len(p_body)
                page_cap = len(p_body) > 0
            else:
                probe_failed = True
            break
        page += 1
    return records, scanned, page_cap, probe_failed, headers


def _apply_walk_markers(result, page_cap, probe_failed):
    """Set the walk-level truncation markers on a result.

    Cause precedence: page_cap (records beyond the walked window
    are missing) over probe_failed (completeness unknown -- the
    caller retries the call). Window- and budget-level causes are
    the caller's, and fill in only when no walk-level cause
    applies.
    """
    if page_cap:
        result["truncated"] = True
        result["truncated_cause"] = "page_cap"
    elif probe_failed:
        result["truncated"] = True
        result["truncated_cause"] = "probe_failed"


def _walk_error(failure):
    """Error result for a failed walk.

    The failing response still carries quota information, and the
    failure path is where quota matters most: a walk that dies on
    page 10 has already spent the budget of pages 1-9, and a caller
    that retries on the error would spend it again. Keep the
    rate-limit signal and the scanned count so the retrier sees
    both the budget and the spend.
    """
    result = _http_error(failure.status, failure.body)
    result["scanned_count"] = failure.scanned
    _check_rate_limit(failure.headers, result)
    return result


def _wire_bytes(value):
    """Serialized size of a value in compact ensure-ascii JSON.

    A conservative proxy for the server guard's TOON wire (measured
    to exceed the JSON form by under 1% on mixed content); the
    fetch budget's margin below the guard absorbs the difference.
    """
    return len(json.dumps(value, separators=(",", ":"), ensure_ascii=True).encode("utf-8"))


def _clip_body_to_wire(body, wire_limit):
    """Clip a body so its JSON-escaped form fits wire_limit bytes.

    _clip_text bounds raw UTF-8 bytes, but the escaped wire form
    inflates non-ASCII up to 3x (astral) and control characters up
    to 6x -- a raw-byte clip can still overshoot a byte budget.
    This clip bounds the escaped form itself; the marker reports
    the raw UTF-8 total, same unit as _clip_text's markers.
    """
    body = body or ""
    if len(json.dumps(body, ensure_ascii=True)) - 2 <= wire_limit:
        return body, False
    # Prefix search: the escaped form grows monotonically with the
    # prefix, so bisect the cut point instead of re-escaping per char.
    lo, hi = 0, len(body)
    while lo < hi:
        mid = (lo + hi + 1) // 2
        if len(json.dumps(body[:mid], ensure_ascii=True)) - 2 <= wire_limit:
            lo = mid
        else:
            hi = mid - 1
    total = len(body.encode("utf-8"))
    return body[:lo] + f" [... {total} bytes total, clipped]", True


def _fit_single_record(record, budget):
    """Fit one over-budget record by clipping its body.

    The headroom is the record's own non-body wire size, MEASURED
    rather than a fixed allowance -- hunks or a long path ride
    outside a fixed one and would push the record past the budget.
    The clip bounds the JSON-escaped form because the budget is
    measured in wire bytes. Returns (fitted_record, clipped).
    """
    record = dict(record)
    body = record.get("body") or ""
    rest = _wire_bytes(record) - _wire_bytes(body)
    record["body"], clipped = _clip_body_to_wire(body, max(0, budget - rest - 64))
    if clipped:
        record["body_clipped"] = True
    return record, clipped


def _budget_slice(records, budget, keep_first=True):
    """Newest-first slice of records under a serialized-byte budget.

    The fetch tools return full bodies, so a record count alone
    cannot bound the response: eight max-size bodies already cross
    the server's output guard. Records pass whole while they fit;
    the first record that does not fit ends the slice, and the rest
    count as dropped -- full bodies for the newest records beat
    clipped bodies for all of them. The dropped records are NOT
    retrievable by narrowing max_results: the slice is newest-first
    and there is no offset, so a narrower request returns the same
    newest records; a specific dropped comment is recovered through
    github_get_comment_thread (a reply id re-roots to its parent).
    The one exception is a
    single record over the whole budget: it is kept with its body
    clipped to fit and flagged body_clipped, because dropping it
    would leave the caller with nothing. That exception serves
    listings whose first record IS the answer; a thread's replies
    are not that -- with keep_first=False a record that cannot fit
    is dropped like any other, because a body clipped to a bare
    marker serves nobody and hides behind no result-level marker.

    Input must be newest-first. Returns (shown, dropped_count).
    """
    shown = []
    used = 0
    dropped = 0
    for index, record in enumerate(records):
        size = _wire_bytes(record)
        if used + size <= budget:
            shown.append(record)
            used += size
            continue
        if index == 0 and size > budget and not keep_first:
            dropped = len(records)
            break
        if index == 0 and size > budget:
            # The one record a caller cannot retry around is never
            # dropped -- clipped to fit and flagged, so there is
            # always an answer.
            record, _clipped = _fit_single_record(record, budget)
            shown.append(record)
        dropped = len(records) - len(shown)
        break
    return shown, dropped


def _fetch_result(key, records, scanned, page_cap, probe_failed, headers, max_results, dropped):
    """Assemble a walked-and-budgeted listing result.

    records must already be newest-first and budget-sliced. Cause
    precedence: page_cap (records beyond the walked window are
    missing) over probe_failed (completeness unknown -- the caller
    retries the call) over byte_budget (records were dropped for
    size, reported with dropped_count), which fills in only when no
    walk-level cause applies.
    """
    shown = records[:max_results]
    result = {"count": len(shown), key: shown, "scanned_count": scanned}
    _apply_walk_markers(result, page_cap, probe_failed)
    if "truncated_cause" not in result and len(records) > max_results:
        result["truncated"] = True
    if dropped:
        result["dropped_count"] = dropped
        result["truncated"] = True
        result.setdefault("truncated_cause", "byte_budget")
    _check_rate_limit(headers, result)
    return result


def _http_error(status, body):
    """Format an HTTP error response.

    HTTP errors carry their detail under "message"; transport
    failures (status 0) carry it under "error" -- a string or the
    proxy's error envelope -- so a walk that dies mid-loop says why
    instead of reporting a bare "HTTP 0".
    """
    msg = f"HTTP {status}"
    if isinstance(body, dict):
        detail = body.get("message", "")
        if not detail:
            error = body.get("error")
            if isinstance(error, dict):
                detail = error.get("message", "")
            elif isinstance(error, str):
                detail = error
        if detail:
            msg += f": {detail}"
    return {"error": msg}


def _check_rate_limit(headers, result):
    """Add rate limit warning if remaining calls are low.

    The proxy hands headers over as Go's canonical MIME casing
    (X-Ratelimit-Remaining), so the lookup matches
    case-insensitively: exact-case lookups missed the canonical
    form on every path, and the signal never propagated. A value
    the int() cannot read is logged rather than swallowed -- a
    proxy contract change must not kill the signal invisibly,
    exactly in the low-quota case where it matters.
    """
    remaining = None
    for key, value in headers.items():
        if key.lower() == "x-ratelimit-remaining":
            remaining = value
            break
    if remaining is not None:
        try:
            remaining_int = int(remaining)
            if remaining_int < _RATE_LIMIT_WARN:
                result["_rate_limit_remaining"] = remaining_int
        except (ValueError, TypeError):
            handler.log(f"unparseable x-ratelimit-remaining value: {remaining!r}")


def _validate_org(org):
    if org and not _VALID_ORG.match(org):
        raise ValueError(f"invalid org name: {org!r}")
    if org == "..":
        raise ValueError(f"invalid org name: {org!r}")


def _validate_repo(repo):
    if not _VALID_REPO.match(repo):
        raise ValueError(f"invalid repo format: {repo!r} (expected owner/repo)")
    if ".." in repo.split("/"):
        raise ValueError(f"invalid repo format: {repo!r} (path traversal)")


def _validate_path(path):
    if not path or not path.strip():
        raise ValueError("path is required")
    if ".." in path.split("/"):
        raise ValueError(f"path traversal in path: {path!r}")
    if path.startswith("/"):
        raise ValueError(f"absolute path not allowed: {path!r}")


def _validate_filter(f):
    if f not in _VALID_FILTER:
        raise ValueError(f"invalid filter: {f!r} (valid: {', '.join(sorted(_VALID_FILTER))})")


def _split_repo(repo):
    """Split owner/repo into (owner, repo)."""
    parts = repo.split("/", 1)
    return parts[0], parts[1]


def _extract_search_item(item):
    """Extract brief fields from a search result item."""
    is_pr = "pull_request" in item
    repo_url = item.get("repository_url", "")
    repo = "/".join(repo_url.rstrip("/").split("/")[-2:]) if repo_url else ""

    result = {
        "type": "pr" if is_pr else "issue",
        "repo": repo,
        "number": item.get("number"),
        "title": item.get("title"),
        "state": item.get("state"),
        "author": (item.get("user") or {}).get("login", ""),
        "updated": item.get("updated_at"),
        "labels": [lb.get("name", "") for lb in (item.get("labels") or [])],
    }

    # Best-effort involvement detection
    if handler.username:
        assignees = [a.get("login", "") for a in (item.get("assignees") or [])]
        if item.get("user", {}).get("login") == handler.username:
            result["involvement"] = "author"
        elif handler.username in assignees:
            result["involvement"] = "assignee"
        else:
            result["involvement"] = "mentioned"

    return result


def _search_issues(query, sort, max_results, start_at):
    """Shared search implementation for GitHub search/issues endpoint."""
    per_page = min(max_results, 100)
    page = (start_at // per_page) + 1 if per_page > 0 else 1

    cache_input = f"{query}|{sort}|{max_results}|{start_at}"
    cache_key = f"search:{hashlib.sha256(cache_input.encode()).hexdigest()[:12]}"
    cached = handler.cache_get(cache_key)
    if cached:
        return cached

    status, body, headers = handler.http(
        "GET",
        "/search/issues",
        query={
            "q": query,
            "sort": sort,
            "per_page": str(per_page),
            "page": str(page),
        },
    )
    if status < 200 or status >= 300 or not isinstance(body, dict):
        return _http_error(status, body)

    items = body.get("items", [])
    total = body.get("total_count", len(items))

    result = {
        "total": total,
        "count": len(items),
        "start_at": start_at,
        "items": [_extract_search_item(i) for i in items],
    }

    if total > start_at + len(items):
        result["truncated"] = True

    _check_rate_limit(headers, result)
    handler.cache_set(cache_key, result, ttl=300)
    return result


# --- Primary tools ---


def my_work(params):
    """Unified view of all open items involving the authenticated user."""
    org = params.get("org", "")
    repo = params.get("repo", "")
    sort = params.get("sort", "updated")
    max_results = min(int(params.get("max_results", 20)), 100)
    start_at = max(int(params.get("start_at", 0)), 0)

    if org:
        _validate_org(org)
    if repo:
        _validate_repo(repo)

    if not handler.username:
        return {"error": "username not available — check GITHUB_TOKEN"}

    q = f"involves:{handler.username} is:open"
    if org:
        q += f" org:{org}"
    if repo:
        q += f" repo:{repo}"

    return _search_issues(q, sort, max_results, start_at)


def my_prs_to_review(params):
    """List open PRs where the user is a requested reviewer."""
    org = params.get("org", "")
    repo = params.get("repo", "")
    max_results = min(int(params.get("max_results", 30)), 100)

    if org:
        _validate_org(org)
    if repo:
        _validate_repo(repo)

    if not handler.username:
        return {"error": "username not available — check GITHUB_TOKEN"}

    q = f"is:pr is:open review-requested:{handler.username}"
    if org:
        q += f" org:{org}"
    if repo:
        q += f" repo:{repo}"

    return _search_issues(q, "updated", max_results, 0)


def my_issues(params):
    """List open issues assigned to the authenticated user."""
    filter_val = params.get("filter", "assigned")
    labels = params.get("labels", "")
    sort = params.get("sort", "updated")
    max_results = min(int(params.get("max_results", 30)), 100)

    _validate_filter(filter_val)

    cache_input = f"issues|{filter_val}|{labels}|{sort}|{max_results}"
    cache_key = f"myissues:{hashlib.sha256(cache_input.encode()).hexdigest()[:12]}"
    cached = handler.cache_get(cache_key)
    if cached:
        return cached

    query = {
        "filter": filter_val,
        "state": "open",
        "sort": sort,
        "per_page": str(max_results),
    }
    if labels:
        query["labels"] = labels

    status, body, headers = handler.http("GET", "/issues", query=query)
    if status < 200 or status >= 300 or not isinstance(body, list):
        return _http_error(status, body)

    issues = [
        {
            "repo": "/".join((i.get("repository", {}).get("full_name", "")).split("/")[-2:]),
            "number": i.get("number"),
            "title": i.get("title"),
            "state": i.get("state"),
            "assignee": (i.get("assignee") or {}).get("login", ""),
            "labels": [lb.get("name", "") for lb in (i.get("labels") or [])],
            "updated": i.get("updated_at"),
            "url": i.get("html_url", ""),
            "type": "pr" if i.get("pull_request") else "issue",
        }
        for i in body[:max_results]
    ]

    result = {"total": len(issues), "count": len(issues), "issues": issues}
    _check_rate_limit(headers, result)
    handler.cache_set(cache_key, result, ttl=300)
    return result


def my_notifications(params):
    """List GitHub notifications."""
    participating = params.get("participating", True)
    show_all = params.get("all", False)
    max_results = min(int(params.get("max_results", 30)), 50)

    cache_input = f"notif|{participating}|{show_all}|{max_results}"
    cache_key = f"notif:{hashlib.sha256(cache_input.encode()).hexdigest()[:12]}"
    cached = handler.cache_get(cache_key)
    if cached:
        return cached

    query = {
        "participating": str(participating).lower(),
        "all": str(show_all).lower(),
        "per_page": str(max_results),
    }

    status, body, headers = handler.http("GET", "/notifications", query=query)
    if status < 200 or status >= 300 or not isinstance(body, list):
        return _http_error(status, body)

    notifications = [
        {
            "id": n.get("id"),
            "reason": n.get("reason"),
            "unread": n.get("unread"),
            "updated": n.get("updated_at"),
            "subject_type": (n.get("subject") or {}).get("type", ""),
            "subject_title": (n.get("subject") or {}).get("title", ""),
            "repo": (n.get("repository") or {}).get("full_name", ""),
        }
        for n in body[:max_results]
    ]

    result = {"count": len(notifications), "notifications": notifications}
    _check_rate_limit(headers, result)
    handler.cache_set(cache_key, result, ttl=120)
    return result


# --- Deferred tools ---


def get_pr(params):
    """Get detailed info about a specific PR."""
    repo = params["repo"]
    pr_number = int(params["pr_number"])
    _validate_repo(repo)
    owner, name = _split_repo(repo)

    cache_key = f"pr:{owner}/{name}/{pr_number}"
    cached = handler.cache_get(cache_key)
    if cached:
        return cached

    status, body, headers = handler.http("GET", f"/repos/{owner}/{name}/pulls/{pr_number}")
    if status < 200 or status >= 300 or not isinstance(body, dict):
        return _http_error(status, body)

    result = {
        "number": body.get("number"),
        "title": body.get("title"),
        "state": body.get("state"),
        "draft": body.get("draft"),
        "body": body.get("body", ""),
        "author": (body.get("user") or {}).get("login", ""),
        "base": (body.get("base") or {}).get("ref", ""),
        "head": (body.get("head") or {}).get("ref", ""),
        "head_sha": (body.get("head") or {}).get("sha", ""),
        "merged": body.get("merged"),
        "mergeable": body.get("mergeable"),
        "mergeable_state": body.get("mergeable_state"),
        "additions": body.get("additions"),
        "deletions": body.get("deletions"),
        "changed_files": body.get("changed_files"),
        "commits": body.get("commits"),
        "comments": body.get("comments"),
        "review_comments": body.get("review_comments"),
        "labels": [lb.get("name", "") for lb in (body.get("labels") or [])],
        "assignees": [a.get("login", "") for a in (body.get("assignees") or [])],
        "requested_reviewers": [r.get("login", "") for r in (body.get("requested_reviewers") or [])],
        "created_at": body.get("created_at"),
        "updated_at": body.get("updated_at"),
        "merged_at": body.get("merged_at"),
        "url": body.get("html_url", ""),
    }
    _check_rate_limit(headers, result)
    handler.cache_set(cache_key, result, ttl=300)
    return result


def get_issue(params):
    """Get detailed info about a specific issue."""
    repo = params["repo"]
    issue_number = int(params["issue_number"])
    _validate_repo(repo)
    owner, name = _split_repo(repo)

    cache_key = f"issue:{owner}/{name}/{issue_number}"
    cached = handler.cache_get(cache_key)
    if cached:
        return cached

    status, body, headers = handler.http("GET", f"/repos/{owner}/{name}/issues/{issue_number}")
    if status < 200 or status >= 300 or not isinstance(body, dict):
        return _http_error(status, body)

    result = {
        "number": body.get("number"),
        "title": body.get("title"),
        "state": body.get("state"),
        "body": body.get("body", ""),
        "author": (body.get("user") or {}).get("login", ""),
        "assignees": [a.get("login", "") for a in (body.get("assignees") or [])],
        "labels": [lb.get("name", "") for lb in (body.get("labels") or [])],
        "milestone": (body.get("milestone") or {}).get("title", ""),
        "comments": body.get("comments"),
        "created_at": body.get("created_at"),
        "updated_at": body.get("updated_at"),
        "closed_at": body.get("closed_at"),
        "url": body.get("html_url", ""),
    }
    _check_rate_limit(headers, result)
    handler.cache_set(cache_key, result, ttl=300)
    return result


def get_pr_files(params):
    """List files changed in a PR."""
    repo = params["repo"]
    pr_number = int(params["pr_number"])
    max_results = max(1, min(int(params.get("max_results", 30)), 100))
    _validate_repo(repo)
    owner, name = _split_repo(repo)

    path = f"/repos/{owner}/{name}/pulls/{pr_number}/files"
    query = {"per_page": str(max_results)}
    status, body, headers = handler.http("GET", path, query=query)
    if status < 200 or status >= 300 or not isinstance(body, list):
        return _http_error(status, body)

    # A full window page cannot prove completeness: a 100-file PR
    # behind a 30-file window looks exactly like a 30-file PR.
    # Probe one page deeper; the probe's records are diagnostic,
    # not data. A failed probe keeps completeness unknown, its own
    # cause, and the freshest quota measurement.
    scanned = len(body)
    overflow = False
    probe_failed = False
    if len(body) >= max_results:
        ok, p_body, headers = _probe_page(path, query, 2, headers)
        if ok:
            scanned += len(p_body)
            overflow = bool(p_body)
        else:
            probe_failed = True

    files = []
    for f in body[:max_results]:
        record = {
            "filename": f.get("filename"),
            "status": f.get("status"),
            "additions": f.get("additions"),
            "deletions": f.get("deletions"),
            "changes": f.get("changes"),
        }
        # Patches are the listing's bulk: an unclipped page of large
        # diffs crosses the server's output guard, which truncates
        # the tail silently. Clip in the unit the guard measures,
        # with the unforgeable flag beside the inline marker.
        record["patch"], patch_clipped = _clip_text(f.get("patch", ""), _MAX_PATCH_BYTES)
        if patch_clipped:
            record["patch_clipped"] = True
        files.append(record)

    # A record count cannot bound a full-patch response: budget the
    # serialized form like the fetch tools, keeping whole records
    # while they fit and counting the rest as dropped.
    budgeted, dropped = _budget_slice(files, _MAX_FETCH_RESULT_BYTES)
    result = _fetch_result("files", budgeted, scanned, False, probe_failed, headers, max_results, dropped)
    if "truncated_cause" not in result and overflow:
        # The probe proved files past the window exist.
        result["truncated"] = True
    return result


def _review_record(r):
    record = {
        "id": r.get("id"),
        "user": (r.get("user") or {}).get("login", ""),
        "state": r.get("state"),
        "submitted_at": r.get("submitted_at"),
    }
    record["body"], body_clipped = _clip_text(r.get("body", ""), _MAX_COMMENT_BODY_BYTES)
    if body_clipped:
        record["body_clipped"] = True
    return record


def get_pr_reviews(params):
    """List reviews on a PR, newest first."""
    repo = params["repo"]
    pr_number = int(params["pr_number"])
    max_results = max(1, min(int(params.get("max_results", 50)), 100))
    _validate_repo(repo)
    owner, name = _split_repo(repo)

    try:
        reviews, scanned, page_cap, probe_failed, headers = _walk_ascending(
            f"/repos/{owner}/{name}/pulls/{pr_number}/reviews", {}, _review_record
        )
    except _WalkFailed as failure:
        return _walk_error(failure)

    # The endpoint lists chronologically; walk, reverse, keep the
    # newest slice. On a page cap the walk covered only the oldest
    # records, so the result is the newest of what was scanned and
    # is marked truncated accordingly.
    return _walk_result(reviews, scanned, page_cap, probe_failed, headers, max_results, "reviews")


def get_pr_review_comments(params):
    """List inline review comments on a PR."""
    repo = params["repo"]
    pr_number = int(params["pr_number"])
    max_results = max(1, min(int(params.get("max_results", 50)), 100))
    include_hunks = bool(params.get("include_hunks", False))
    since_dt = None
    if params.get("since") is not None:
        since_dt, err = _parse_since(params["since"])
        if err:
            return err
    _validate_repo(repo)
    owner, name = _split_repo(repo)

    path = f"/repos/{owner}/{name}/pulls/{pr_number}/comments"
    # Without `since` one newest page is the contract ("N most
    # recent"). With `since` the fetch walks newest-first pages
    # until records stop matching or the page cap trips, then the
    # matches are sliced to max_results -- filtering before slicing,
    # never the other way around.
    per_page = 100 if since_dt is not None else max_results
    base_query = {
        "sort": "created",
        "direction": "desc",
        "per_page": str(per_page),
    }

    comments = []
    scanned = 0
    page_cap = False
    probe_failed = False
    skipped = 0
    overflow = False
    page = 1
    while True:
        query = dict(base_query)
        if page > 1:
            query["page"] = str(page)
        status, body, headers = handler.http("GET", path, query=query)
        if status < 200 or status >= 300 or not isinstance(body, list):
            # Mid-loop failures drop earlier pages by design: a
            # monitoring caller gets no data rather than silently
            # partial data. The quota signal and the scanned count
            # ride along so a caller retrying the call knows what
            # the failed walk already spent.
            result = _http_error(status, body)
            result["scanned_count"] = scanned
            _check_rate_limit(headers, result)
            return result

        records = []
        for c in body:
            record = {
                "id": c.get("id"),
                "user": (c.get("user") or {}).get("login", ""),
                "path": c.get("path"),
                "line": c.get("line"),
                "side": c.get("side"),
            }
            if include_hunks:
                record["diff_hunk"], hunk_clipped = _clip_text(c.get("diff_hunk", ""), _MAX_DIFF_HUNK_BYTES)
                if hunk_clipped:
                    record["diff_hunk_clipped"] = True
            record["body"], body_clipped = _clip_text(c.get("body", ""), _MAX_COMMENT_BODY_BYTES)
            if body_clipped:
                record["body_clipped"] = True
            record["created_at"] = c.get("created_at")
            record["in_reply_to_id"] = c.get("in_reply_to_id")
            records.append(record)
        scanned += len(records)

        if since_dt is None:
            comments = records[:max_results]
            if len(records) >= per_page:
                # A full window page cannot prove completeness: a
                # 58-comment thread behind a 50-record window looks
                # exactly like a complete 50-comment thread. Probe
                # one page deeper; a non-empty probe means records
                # older than the window exist. The probe's own
                # records are diagnostic, not data -- they sit past
                # the window the caller asked for. A FAILED probe
                # proves nothing: completeness stays unknown, which
                # gets its own cause, and the failed response's
                # quota measurement rides along.
                ok, p_body, headers = _probe_page(path, query, 2, headers)
                if ok:
                    scanned += len(p_body)
                    overflow = bool(p_body)
                else:
                    probe_failed = True
            break

        skipped += sum(1 for r in records if _parse_iso8601(r["created_at"]) is None)
        page_matches = [r for r in records if (ts := _parse_iso8601(r["created_at"])) is not None and ts >= since_dt]
        comments.extend(page_matches)

        # Newest-first: a record predating since marks the boundary,
        # so everything after it is older too.
        boundary = any((ts := _parse_iso8601(r["created_at"])) is not None and ts < since_dt for r in records)
        if len(records) < per_page or boundary:
            break
        if page >= _MAX_PAGES:
            # A full page 10 does not prove the walk continues: a
            # thread of exactly 1000 records ends on a full page.
            # Probe one page past the cap before claiming page_cap;
            # the +1 request is spent only when the cap was reached.
            # A failed probe keeps today's conservative marker --
            # the probe is diagnostic, not data, and discarding a
            # complete 1000-record walk over a failed diagnostic
            # would be worse than the marker it prevents.
            ok, p_body, headers = _probe_page(path, query, page + 1, headers)
            if ok:
                scanned += len(p_body)
                # page_cap means matches exist past the cap, so the
                # probe itself is the test: a probe match proves the
                # walk continues, while a probe of only older records
                # (or an empty one) proves it ended. A probe that
                # straddles the boundary still holds matches that were
                # never collected, so it must count as a cap.
                page_cap = any(
                    (ts := _parse_iso8601(r.get("created_at"))) is not None and ts >= since_dt for r in p_body
                )
            else:
                # The probe could not tell us anything: completeness
                # stays unknown, which is a different fact than "more
                # data exists" and gets its own cause -- the caller
                # retries the call instead of narrowing the window.
                probe_failed = True
            break
        page += 1

    shown = comments[:max_results]
    # scanned_count is on every result: the walk's request cost was
    # paid regardless of how much fits the window.
    result = {"count": len(shown), "comments": shown, "scanned_count": scanned}
    if skipped:
        # Records with missing or unparseable timestamps are
        # excluded by the filter; without a count, a changed
        # timestamp contract would surface as silently shorter
        # results.
        result["skipped_count"] = skipped
    _apply_walk_markers(result, page_cap, probe_failed)
    if "truncated_cause" not in result and (len(comments) > max_results or overflow):
        # More records than the window: with since the walk saw
        # everything and the overflow is exact; without it the
        # probe proved records older than the window exist.
        result["truncated"] = True
    _check_rate_limit(headers, result)
    return result


def _inline_comment_record(include_hunks):
    """Record builder for inline review comments, with FULL bodies.

    The fetch tools exist to recover what the listing tools clipped,
    so bodies are NOT clipped here; the caller bounds the response
    via max_results. Hunks stay opt-in and clipped -- context, not
    the recovered content.
    """

    def build(c):
        record = {
            "id": c.get("id"),
            "user": (c.get("user") or {}).get("login", ""),
            "path": c.get("path"),
            "line": c.get("line"),
            "side": c.get("side"),
            "created_at": c.get("created_at"),
            "in_reply_to_id": c.get("in_reply_to_id"),
        }
        if include_hunks:
            record["diff_hunk"], hunk_clipped = _clip_text(c.get("diff_hunk", ""), _MAX_DIFF_HUNK_BYTES)
            if hunk_clipped:
                record["diff_hunk_clipped"] = True
        record["body"] = c.get("body") or ""
        return record

    return build


def _walk_result(records, scanned, page_cap, probe_failed, headers, max_results, key):
    """Newest-first window over a fully walked chronological listing.

    Walked listings arrive oldest-first; _fetch_result expects
    newest-first and no budget drops, so reverse here and delegate.
    """
    records.reverse()
    return _fetch_result(key, records, scanned, page_cap, probe_failed, headers, max_results, 0)


def get_review(params):
    """Fetch one review, its summary body in full."""
    repo = params["repo"]
    pr_number = int(params["pr_number"])
    review_id = int(params["review_id"])
    _validate_repo(repo)
    owner, name = _split_repo(repo)

    # The listing clips review summary bodies at 1500 bytes; this is
    # the recovery path, so the body comes back whole -- one request,
    # bounded by the review object itself.
    status, body, headers = handler.http("GET", f"/repos/{owner}/{name}/pulls/{pr_number}/reviews/{review_id}")
    if status < 200 or status >= 300 or not isinstance(body, dict):
        result = _http_error(status, body)
        _check_rate_limit(headers, result)
        return result
    review = {
        "id": body.get("id"),
        "user": (body.get("user") or {}).get("login", ""),
        "state": body.get("state"),
        "body": body.get("body") or "",
        "submitted_at": body.get("submitted_at"),
    }
    result = {"review": review}
    _check_rate_limit(headers, result)
    return result


def get_review_details(params):
    """List the inline comments submitted as part of one review."""
    repo = params["repo"]
    pr_number = int(params["pr_number"])
    review_id = int(params["review_id"])
    max_results = max(1, min(int(params.get("max_results", 100)), 100))
    include_hunks = bool(params.get("include_hunks", False))
    _validate_repo(repo)
    owner, name = _split_repo(repo)

    try:
        comments, scanned, page_cap, probe_failed, headers = _walk_ascending(
            f"/repos/{owner}/{name}/pulls/{pr_number}/reviews/{review_id}/comments",
            {},
            _inline_comment_record(include_hunks),
        )
    except _WalkFailed as failure:
        return _walk_error(failure)

    comments.reverse()  # newest first
    # Window first, budget second: records past max_results are not
    # part of the request, so they must not consume budget or show
    # up in dropped_count -- a window that fits reports no drops
    # even when the full listing is oversized.
    windowed = comments[:max_results]
    budgeted, dropped = _budget_slice(windowed, _MAX_FETCH_RESULT_BYTES)
    result = _fetch_result("comments", budgeted, scanned, page_cap, probe_failed, headers, max_results, dropped)
    if len(comments) > max_results and "truncated" not in result:
        result["truncated"] = True
    return result


def get_comment_thread(params):
    """Fetch one inline review-comment thread: top comment and replies."""
    repo = params["repo"]
    pr_number = int(params["pr_number"])
    comment_id = int(params["comment_id"])
    max_results = max(1, min(int(params.get("max_results", 100)), 100))
    include_hunks = bool(params.get("include_hunks", False))
    _validate_repo(repo)
    owner, name = _split_repo(repo)

    # The REST API has no per-thread listing; replies are the
    # records whose in_reply_to_id points at the top comment, so
    # the walk collects the whole PR listing and the thread is
    # filtered out of it.
    try:
        records, scanned, page_cap, probe_failed, headers = _walk_ascending(
            f"/repos/{owner}/{name}/pulls/{pr_number}/comments",
            {},
            _inline_comment_record(include_hunks),
        )
    except _WalkFailed as failure:
        return _walk_error(failure)

    # A reply id re-roots to its parent thread: callers hold reply
    # ids as often as top-level ids.
    by_id = {r["id"]: r for r in records}
    comment = by_id.get(comment_id)
    if comment is not None and comment["in_reply_to_id"]:
        parent = by_id.get(comment["in_reply_to_id"])
        if parent is None:
            # The reply itself was fetched; only its parent is
            # missing (deleted, or past the walked window). Say
            # that instead of reporting a scanned record as
            # absent, and keep the quota signal on this path like
            # every other result path of the tool.
            result = {
                "error": (
                    f"comment {comment_id} is a reply whose parent "
                    f"({comment['in_reply_to_id']}) is not in the walked listing"
                )
            }
            result["scanned_count"] = scanned
            # The walk-level markers bound the absence claim: a
            # capped or unprobed walk has not seen the whole
            # listing, and the parent may exist past it.
            _apply_walk_markers(result, page_cap, probe_failed)
            _check_rate_limit(headers, result)
            return result
        comment = parent
    if comment is None:
        result = {"error": f"comment {comment_id} not found on this pull request"}
        result["scanned_count"] = scanned
        # The walk-level markers bound the absence claim: a capped
        # or unprobed walk has not seen the whole listing, and the
        # comment may exist past it.
        _apply_walk_markers(result, page_cap, probe_failed)
        _check_rate_limit(headers, result)
        return result

    replies = [r for r in records if r["in_reply_to_id"] == comment["id"]]
    # The requested comment is never dropped -- that is the one
    # record the caller asked for. If it alone crosses the budget,
    # clip its body and spend what is left on the replies.
    comment_bytes = _wire_bytes(comment)
    if comment_bytes > _MAX_FETCH_RESULT_BYTES:
        # The requested comment is never dropped; clip it to the
        # budget and spend what is left on the replies.
        comment, _clipped = _fit_single_record(comment, _MAX_FETCH_RESULT_BYTES)
        comment_bytes = _wire_bytes(comment)
    budget = max(0, _MAX_FETCH_RESULT_BYTES - comment_bytes)
    replies.reverse()  # newest first
    # Window first (see get_review_details), and no keep-first: a
    # reply that cannot fit is dropped with honest markers, never
    # emitted as a body clipped to a bare marker.
    windowed = replies[:max_results]
    budgeted, dropped = _budget_slice(windowed, budget, keep_first=False)
    result = _fetch_result("replies", budgeted, scanned, page_cap, probe_failed, headers, max_results, dropped)
    if len(replies) > max_results and "truncated" not in result:
        result["truncated"] = True
    result["comment"] = comment
    return result


def _issue_comment_record(c):
    record = {
        "id": c.get("id"),
        "user": (c.get("user") or {}).get("login", ""),
        "created_at": c.get("created_at"),
        "updated_at": c.get("updated_at"),
        "association": c.get("author_association", ""),
    }
    record["body"], body_clipped = _clip_text(c.get("body", ""), _MAX_COMMENT_BODY_BYTES)
    if body_clipped:
        record["body_clipped"] = True
    return record


def get_comments(params):
    """List conversation comments on an issue or PR."""
    repo = params["repo"]
    issue_number = int(params["issue_number"])
    max_results = max(1, min(int(params.get("max_results", 50)), 100))
    since_dt = None
    if params.get("since") is not None:
        since_dt, err = _parse_since(params["since"])
        if err:
            return err
    _validate_repo(repo)
    owner, name = _split_repo(repo)

    # The endpoint's native `since` filters on LAST UPDATED, unlike
    # the review-comments tool's created-at filter -- GitHub's
    # semantics, forwarded as UTC.
    base_query = {}
    if since_dt is not None:
        # isoformat, not strftime: strftime truncates to whole
        # seconds, widening the filter for fractional input;
        # isoformat keeps microseconds when present and drops
        # them when not, so echoed values round-trip exactly.
        base_query["since"] = since_dt.astimezone(timezone.utc).isoformat().replace("+00:00", "Z")
    try:
        comments, scanned, page_cap, probe_failed, headers = _walk_ascending(
            f"/repos/{owner}/{name}/issues/{issue_number}/comments", base_query, _issue_comment_record
        )
    except _WalkFailed as failure:
        return _walk_error(failure)

    # The endpoint lists chronologically; keep the newest slice. On
    # a page cap the walk covered only the oldest records, so the
    # result is the newest of what was scanned and is marked
    # truncated accordingly.
    return _walk_result(comments, scanned, page_cap, probe_failed, headers, max_results, "comments")


def get_pr_commits(params):
    """List commits in a PR."""
    repo = params["repo"]
    pr_number = int(params["pr_number"])
    _validate_repo(repo)
    owner, name = _split_repo(repo)

    status, body, headers = handler.http("GET", f"/repos/{owner}/{name}/pulls/{pr_number}/commits")
    if status < 200 or status >= 300 or not isinstance(body, list):
        return _http_error(status, body)

    commits = []
    for c in body:
        record = {
            "sha": c.get("sha", "")[:12],
            "author": (c.get("author") or {}).get("login", "")
            or (c.get("commit", {}).get("author") or {}).get("name", ""),
            "date": (c.get("commit", {}).get("author") or {}).get("date", ""),
        }
        # Commit messages are unbounded input from untrusted repos;
        # clip like every other listing field.
        record["message"], msg_clipped = _clip_text((c.get("commit") or {}).get("message", ""), _MAX_COMMENT_BODY_BYTES)
        if msg_clipped:
            record["message_clipped"] = True
        commits.append(record)

    result = {"count": len(commits), "commits": commits}
    _check_rate_limit(headers, result)
    return result


def search(params):
    """General-purpose issue/PR search."""
    query = params.get("query", "")
    sort = params.get("sort", "updated")
    max_results = min(int(params.get("max_results", 30)), 100)
    start_at = max(int(params.get("start_at", 0)), 0)

    if not query:
        return {"error": "query parameter is required"}

    return _search_issues(query, sort, max_results, start_at)


def get_file_contents(params):
    """Get file or directory contents from a repository."""
    repo = params.get("repo", "")
    path = params.get("path", "")
    ref = params.get("ref", "")
    _validate_repo(repo)
    _validate_path(path)
    owner, name = _split_repo(repo)

    query = {}
    if ref:
        query["ref"] = ref

    cache_input = f"file:{owner}/{name}/{path}:{ref}"
    cache_key = f"file:{hashlib.sha256(cache_input.encode()).hexdigest()[:12]}"
    cached = handler.cache_get(cache_key)
    if cached:
        return cached

    status, body, headers = handler.http("GET", f"/repos/{owner}/{name}/contents/{path}", query=query or None)
    if status < 200 or status >= 300:
        return _http_error(status, body)

    if isinstance(body, list):
        entries = [
            {"name": e.get("name", ""), "type": e.get("type", ""), "path": e.get("path", ""), "size": e.get("size", 0)}
            for e in body[:_MAX_DIR_ENTRIES]
        ]
        result = {"type": "directory", "path": path, "count": len(entries), "entries": entries}
        if len(body) > _MAX_DIR_ENTRIES:
            result["truncated"] = True
        _check_rate_limit(headers, result)
        handler.cache_set(cache_key, result, ttl=300)
        return result

    content_b64 = body.get("content")
    size = body.get("size", 0)
    result = {
        "name": body.get("name", ""),
        "path": body.get("path", ""),
        "size": size,
        "type": body.get("type", "file"),
        "sha": body.get("sha", ""),
        "html_url": body.get("html_url", ""),
    }

    if size > 1_000_000:
        result["content_available"] = False
        result["download_url"] = body.get("download_url", "")
        _check_rate_limit(headers, result)
        handler.cache_set(cache_key, result, ttl=300)
        return result

    if content_b64 is None:
        result["content_available"] = False
        result["download_url"] = body.get("download_url", "")
        result["git_url"] = body.get("git_url", "")
    else:
        try:
            decoded = base64.b64decode(content_b64)
            if b"\x00" in decoded[:1024]:
                result["content_available"] = False
                result["binary"] = True
            elif len(decoded) > _MAX_CONTENT_BYTES:
                result["content"] = decoded[:_MAX_CONTENT_BYTES].decode("utf-8", errors="replace")
                result["content"] += f"\n[TRUNCATED at {_MAX_CONTENT_BYTES // 1000}KB, full file is {size} bytes]"
            else:
                result["content"] = decoded.decode("utf-8", errors="replace")
        except (ValueError, UnicodeDecodeError):
            result["content_available"] = False
            result["encoding"] = body.get("encoding", "")

    _check_rate_limit(headers, result)
    handler.cache_set(cache_key, result, ttl=300)
    return result


def search_code(params):
    """Search for code across repositories."""
    query = params.get("query", "")
    max_results = min(int(params.get("max_results", 30)), 100)
    if not query:
        raise ValueError("query is required")

    cache_input = f"code_search|{query}|{max_results}"
    cache_key = f"csearch:{hashlib.sha256(cache_input.encode()).hexdigest()[:12]}"
    cached = handler.cache_get(cache_key)
    if cached:
        return cached

    status, body, headers = handler.http("GET", "/search/code", query={"q": query, "per_page": str(max_results)})
    if status < 200 or status >= 300 or not isinstance(body, dict):
        return _http_error(status, body)

    items = [
        {
            "name": i.get("name", ""),
            "path": i.get("path", ""),
            "sha": i.get("sha", "")[:12],
            "html_url": i.get("html_url", ""),
            "repo": (i.get("repository") or {}).get("full_name", ""),
        }
        for i in body.get("items", [])[:max_results]
    ]

    result = {"total": body.get("total_count", 0), "count": len(items), "items": items}
    _check_rate_limit(headers, result)
    handler.cache_set(cache_key, result, ttl=300)
    return result


def search_repositories(params):
    """Search for repositories."""
    query = params.get("query", "")
    max_results = min(int(params.get("max_results", 30)), 100)
    if not query:
        raise ValueError("query is required")

    cache_input = f"repo_search|{query}|{max_results}"
    cache_key = f"rsearch:{hashlib.sha256(cache_input.encode()).hexdigest()[:12]}"
    cached = handler.cache_get(cache_key)
    if cached:
        return cached

    status, body, headers = handler.http(
        "GET", "/search/repositories", query={"q": query, "per_page": str(max_results)}
    )
    if status < 200 or status >= 300 or not isinstance(body, dict):
        return _http_error(status, body)

    items = [
        {
            "full_name": r.get("full_name", ""),
            "description": r.get("description", ""),
            "html_url": r.get("html_url", ""),
            "language": r.get("language", ""),
            "stars": r.get("stargazers_count", 0),
            "forks": r.get("forks_count", 0),
            "updated_at": r.get("updated_at", ""),
            "default_branch": r.get("default_branch", ""),
            "archived": r.get("archived", False),
        }
        for r in body.get("items", [])[:max_results]
    ]

    result = {"total": body.get("total_count", 0), "count": len(items), "items": items}
    _check_rate_limit(headers, result)
    handler.cache_set(cache_key, result, ttl=300)
    return result


def list_pull_requests(params):
    """List pull requests for a repository."""
    repo = params.get("repo", "")
    state = params.get("state", "open")
    max_results = min(int(params.get("max_results", 30)), 100)
    _validate_repo(repo)
    if state not in _VALID_PR_STATE:
        raise ValueError(f"invalid state: {state!r} (valid: {', '.join(sorted(_VALID_PR_STATE))})")
    owner, name = _split_repo(repo)

    cache_input = f"prs:{owner}/{name}:{state}:{max_results}"
    cache_key = f"prs:{hashlib.sha256(cache_input.encode()).hexdigest()[:12]}"
    cached = handler.cache_get(cache_key)
    if cached:
        return cached

    status, body, headers = handler.http(
        "GET",
        f"/repos/{owner}/{name}/pulls",
        query={"state": state, "per_page": str(max_results)},
    )
    if status < 200 or status >= 300 or not isinstance(body, list):
        return _http_error(status, body)

    prs = [
        {
            "number": pr.get("number"),
            "title": pr.get("title", ""),
            "state": pr.get("state", ""),
            "draft": pr.get("draft", False),
            "author": (pr.get("user") or {}).get("login", ""),
            "base": (pr.get("base") or {}).get("ref", ""),
            "head": (pr.get("head") or {}).get("ref", ""),
            "labels": [lb.get("name", "") for lb in (pr.get("labels") or [])],
            "created_at": pr.get("created_at", ""),
            "updated_at": pr.get("updated_at", ""),
            "html_url": pr.get("html_url", ""),
        }
        for pr in body[:max_results]
    ]

    result = {"count": len(prs), "pull_requests": prs}
    _check_rate_limit(headers, result)
    handler.cache_set(cache_key, result, ttl=300)
    return result


def list_commits(params):
    """List commits for a repository."""
    repo = params.get("repo", "")
    sha = params.get("sha", "")
    max_results = min(int(params.get("max_results", 20)), 100)
    _validate_repo(repo)
    owner, name = _split_repo(repo)

    query = {"per_page": str(max_results)}
    if sha:
        query["sha"] = sha

    cache_input = f"commits:{owner}/{name}:{sha}:{max_results}"
    cache_key = f"commits:{hashlib.sha256(cache_input.encode()).hexdigest()[:12]}"
    cached = handler.cache_get(cache_key)
    if cached:
        return cached

    status, body, headers = handler.http("GET", f"/repos/{owner}/{name}/commits", query=query)
    if status < 200 or status >= 300 or not isinstance(body, list):
        return _http_error(status, body)

    commits = []
    for c in body[:max_results]:
        record = {
            "sha": c.get("sha", "")[:12],
            "author": (c.get("author") or {}).get("login", "")
            or (c.get("commit", {}).get("author") or {}).get("name", ""),
            "date": (c.get("commit", {}).get("author") or {}).get("date", ""),
            "html_url": c.get("html_url", ""),
        }
        record["message"], msg_clipped = _clip_text((c.get("commit") or {}).get("message", ""), _MAX_COMMENT_BODY_BYTES)
        if msg_clipped:
            record["message_clipped"] = True
        commits.append(record)

    result = {"count": len(commits), "commits": commits}
    _check_rate_limit(headers, result)
    handler.cache_set(cache_key, result, ttl=300)
    return result


TOOLS = {
    "github_my_work": my_work,
    "github_my_prs_to_review": my_prs_to_review,
    "github_my_issues": my_issues,
    "github_my_notifications": my_notifications,
    "github_get_pr": get_pr,
    "github_get_issue": get_issue,
    "github_get_pr_files": get_pr_files,
    "github_get_pr_reviews": get_pr_reviews,
    "github_get_pr_review_comments": get_pr_review_comments,
    "github_get_review_details": get_review_details,
    "github_get_review": get_review,
    "github_get_comment_thread": get_comment_thread,
    "github_get_comments": get_comments,
    "github_get_pr_commits": get_pr_commits,
    "github_search": search,
    "github_get_file_contents": get_file_contents,
    "github_search_code": search_code,
    "github_search_repositories": search_repositories,
    "github_list_pull_requests": list_pull_requests,
    "github_list_commits": list_commits,
}
