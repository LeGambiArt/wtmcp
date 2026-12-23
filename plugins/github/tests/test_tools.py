"""Unit tests for GitHub plugin tools."""

import ast
import base64
import inspect
import json
import os
import sys
import time
from unittest.mock import patch

import handler
import pytest
import tools
import tools_write
import yaml


def _mock_http(status, body, headers=None):
    return patch.object(handler, "http", return_value=(status, body, headers or {}))


def _mock_cache_get(value=None):
    return patch.object(handler, "cache_get", return_value=value)


def _mock_cache_set():
    return patch.object(handler, "cache_set")


SEARCH_ITEMS = [
    {
        "number": 1,
        "title": "Fix bug",
        "state": "open",
        "user": {"login": "alice"},
        "labels": [{"name": "bug"}],
        "updated_at": "2026-03-25T10:00:00Z",
        "html_url": "https://github.com/org/repo/issues/1",
        "repository_url": "https://api.github.com/repos/org/repo",
        "assignees": [{"login": "testuser"}],
    },
    {
        "number": 42,
        "title": "Add feature",
        "state": "open",
        "user": {"login": "testuser"},
        "labels": [],
        "updated_at": "2026-03-24T10:00:00Z",
        "html_url": "https://github.com/org/repo/pull/42",
        "repository_url": "https://api.github.com/repos/org/repo",
        "pull_request": {"url": "..."},
        "assignees": [],
    },
]

SEARCH_RESPONSE = {"total_count": 2, "incomplete_results": False, "items": SEARCH_ITEMS}

ISSUES_RESPONSE = [
    {
        "number": 10,
        "title": "Task A",
        "state": "open",
        "assignee": {"login": "testuser"},
        "labels": [{"name": "task"}],
        "updated_at": "2026-03-25T10:00:00Z",
        "html_url": "https://github.com/org/repo/issues/10",
        "repository": {"full_name": "org/repo"},
    },
]

NOTIFICATIONS_RESPONSE = [
    {
        "id": "1",
        "reason": "review_requested",
        "unread": True,
        "updated_at": "2026-03-25T10:00:00Z",
        "subject": {"type": "PullRequest", "title": "PR Title"},
        "repository": {"full_name": "org/repo"},
    },
]

PR_RESPONSE = {
    "number": 42,
    "title": "Add feature",
    "state": "open",
    "draft": False,
    "body": "Description",
    "user": {"login": "alice"},
    "base": {"ref": "main"},
    "head": {"ref": "feature", "sha": "abc123def456"},
    "merged": False,
    "mergeable": True,
    "mergeable_state": "clean",
    "additions": 10,
    "deletions": 5,
    "changed_files": 3,
    "commits": 2,
    "comments": 1,
    "review_comments": 0,
    "labels": [{"name": "enhancement"}],
    "assignees": [],
    "requested_reviewers": [{"login": "testuser"}],
    "created_at": "2026-03-20T10:00:00Z",
    "updated_at": "2026-03-25T10:00:00Z",
    "merged_at": None,
    "html_url": "https://github.com/org/repo/pull/42",
}

ISSUE_RESPONSE = {
    "number": 10,
    "title": "Task A",
    "state": "open",
    "body": "Do the thing",
    "user": {"login": "alice"},
    "assignees": [{"login": "testuser"}],
    "labels": [{"name": "task"}],
    "milestone": {"title": "v1.0"},
    "comments": 3,
    "created_at": "2026-03-20T10:00:00Z",
    "updated_at": "2026-03-25T10:00:00Z",
    "closed_at": None,
    "html_url": "https://github.com/org/repo/issues/10",
}


# --- github_my_work ---


class TestMyWork:
    def test_basic(self):
        with (
            patch.object(handler, "username", "testuser"),
            _mock_cache_get(None),
            _mock_http(200, SEARCH_RESPONSE),
            _mock_cache_set(),
        ):
            result = tools.my_work({})
            assert result["total"] == 2
            assert result["count"] == 2
            assert result["items"][0]["type"] == "issue"
            assert result["items"][1]["type"] == "pr"

    def test_involvement_author(self):
        with (
            patch.object(handler, "username", "testuser"),
            _mock_cache_get(None),
            _mock_http(200, SEARCH_RESPONSE),
            _mock_cache_set(),
        ):
            result = tools.my_work({})
            assert result["items"][1]["involvement"] == "author"

    def test_involvement_assignee(self):
        with (
            patch.object(handler, "username", "testuser"),
            _mock_cache_get(None),
            _mock_http(200, SEARCH_RESPONSE),
            _mock_cache_set(),
        ):
            result = tools.my_work({})
            assert result["items"][0]["involvement"] == "assignee"

    def test_no_username(self):
        with patch.object(handler, "username", ""):
            result = tools.my_work({})
            assert "error" in result

    def test_org_filter(self):
        with (
            patch.object(handler, "username", "testuser"),
            _mock_cache_get(None),
            _mock_http(200, SEARCH_RESPONSE) as mock_http,
            _mock_cache_set(),
        ):
            tools.my_work({"org": "myorg"})
            query = mock_http.call_args[1].get("query") or mock_http.call_args[0][2]
            assert "org:myorg" in query["q"]

    def test_invalid_org_rejected(self):
        with patch.object(handler, "username", "testuser"):
            try:
                tools.my_work({"org": "my org; drop"})
                assert False, "should have raised"
            except ValueError:
                pass

    def test_cache_hit(self):
        cached = {"total": 1, "count": 1, "items": []}
        with (
            patch.object(handler, "username", "testuser"),
            _mock_cache_get(cached),
        ):
            result = tools.my_work({})
            assert result == cached


# --- github_my_prs_to_review ---


class TestMyPrsToReview:
    def test_basic(self):
        with (
            patch.object(handler, "username", "testuser"),
            _mock_cache_get(None),
            _mock_http(200, SEARCH_RESPONSE),
            _mock_cache_set(),
        ):
            result = tools.my_prs_to_review({})
            assert result["count"] == 2

    def test_query_includes_review_requested(self):
        with (
            patch.object(handler, "username", "testuser"),
            _mock_cache_get(None),
            _mock_http(200, SEARCH_RESPONSE) as mock_http,
            _mock_cache_set(),
        ):
            tools.my_prs_to_review({})
            query = mock_http.call_args[1].get("query") or mock_http.call_args[0][2]
            assert "review-requested:testuser" in query["q"]
            assert "is:pr" in query["q"]


# --- github_my_issues ---


class TestMyIssues:
    def test_basic(self):
        with _mock_cache_get(None), _mock_http(200, ISSUES_RESPONSE), _mock_cache_set():
            result = tools.my_issues({})
            assert result["count"] == 1
            assert result["issues"][0]["number"] == 10

    def test_invalid_filter(self):
        try:
            tools.my_issues({"filter": "invalid"})
            assert False, "should have raised"
        except ValueError:
            pass

    def test_labels_passed(self):
        with _mock_cache_get(None), _mock_http(200, ISSUES_RESPONSE) as mock_http, _mock_cache_set():
            tools.my_issues({"labels": "bug,urgent"})
            query = mock_http.call_args[1].get("query") or mock_http.call_args[0][2]
            assert query["labels"] == "bug,urgent"


# --- github_my_notifications ---


class TestMyNotifications:
    def test_basic(self):
        with _mock_cache_get(None), _mock_http(200, NOTIFICATIONS_RESPONSE), _mock_cache_set():
            result = tools.my_notifications({})
            assert result["count"] == 1
            assert result["notifications"][0]["reason"] == "review_requested"
            assert result["notifications"][0]["subject_type"] == "PullRequest"

    def test_http_error(self):
        with _mock_cache_get(None), _mock_http(401, {"message": "Bad credentials"}):
            result = tools.my_notifications({})
            assert "error" in result


# --- github_get_pr ---


class TestGetPr:
    def test_basic(self):
        with _mock_cache_get(None), _mock_http(200, PR_RESPONSE), _mock_cache_set():
            result = tools.get_pr({"repo": "org/repo", "pr_number": 42})
            assert result["number"] == 42
            assert result["title"] == "Add feature"
            assert result["additions"] == 10
            assert result["head_sha"] == "abc123def456"
            assert result["requested_reviewers"] == ["testuser"]

    def test_invalid_repo(self):
        try:
            tools.get_pr({"repo": "invalid", "pr_number": 1})
            assert False, "should have raised"
        except ValueError:
            pass

    def test_path_traversal_repo_rejected(self):
        try:
            tools.get_pr({"repo": "../..", "pr_number": 1})
            assert False, "should have raised"
        except ValueError as e:
            assert "path traversal" in str(e)


# --- github_get_issue ---


class TestGetIssue:
    def test_basic(self):
        with _mock_cache_get(None), _mock_http(200, ISSUE_RESPONSE), _mock_cache_set():
            result = tools.get_issue({"repo": "org/repo", "issue_number": 10})
            assert result["number"] == 10
            assert result["milestone"] == "v1.0"
            assert result["assignees"] == ["testuser"]


# --- github_get_pr_files ---


class TestGetPrFiles:
    def test_basic(self):
        files = [
            {
                "filename": "main.go",
                "status": "modified",
                "additions": 5,
                "deletions": 2,
                "changes": 7,
                "patch": "@@ ...",
            },
        ]
        with _mock_http(200, files) as mock_http:
            result = tools.get_pr_files({"repo": "org/repo", "pr_number": 42})
            assert result["count"] == 1
            assert result["files"][0]["filename"] == "main.go"
            assert result["files"][0]["patch"] == "@@ ..."
            assert "patch_clipped" not in result["files"][0]
            # The window page was not full: no probe request.
            assert mock_http.call_count == 1

    def test_patch_clipped_with_flag(self):
        # An unclipped page of large diffs crosses the server's
        # output guard, which truncates the tail silently. Patches
        # clip in the unit the guard measures, with the unforgeable
        # flag beside the inline marker.
        files = [
            {
                "filename": f"file{i}.go",
                "status": "modified",
                "additions": 1,
                "deletions": 1,
                "changes": 2,
                "patch": "x" * (tools._MAX_PATCH_BYTES + 500),
            }
            for i in range(3)
        ]
        with _mock_http(200, files):
            result = tools.get_pr_files({"repo": "org/repo", "pr_number": 42})
            patch = result["files"][0]["patch"]
            assert patch.startswith("x" * tools._MAX_PATCH_BYTES)
            assert patch.endswith("clipped]")
            assert all(f["patch_clipped"] is True for f in result["files"])

    def test_output_bounded_under_guard(self):
        # Bound oracle: a full window of max-size patches must stay
        # under the server's 512KB output guard, dropping whole
        # records with the byte_budget cause rather than being
        # truncated silently by the guard.
        import json as json_mod

        files = [
            {
                "filename": f"src/file{i}.go",
                "status": "modified",
                "additions": 1,
                "deletions": 1,
                "changes": 2,
                "patch": "x" * tools._MAX_PATCH_BYTES,
            }
            for i in range(100)
        ]
        with _mock_http(200, files) as mock_http:
            result = tools.get_pr_files({"repo": "org/repo", "pr_number": 42, "max_results": 100})
            assert mock_http.call_count == 2  # window page + probe
            wire = json_mod.dumps(result, separators=(",", ":"), ensure_ascii=True)
            assert len(wire.encode("utf-8")) < 512 * 1024
            assert result["truncated"] is True
            assert result["truncated_cause"] == "byte_budget"
            assert result["dropped_count"] == 100 - result["count"]
            assert result["count"] < 100

    def test_full_window_probes_second_page(self):
        # A full window page cannot prove completeness: 58 files
        # behind a 30-file window look exactly like a 30-file PR.
        page = [
            {"filename": f"f{i}", "status": "modified", "additions": 1, "deletions": 1, "changes": 2, "patch": ""}
            for i in range(30)
        ]
        older = [
            {"filename": f"g{i}", "status": "modified", "additions": 1, "deletions": 1, "changes": 2, "patch": ""}
            for i in range(8)
        ]
        with patch.object(
            handler,
            "http",
            side_effect=[(200, page, {}), (200, older, {})],
        ) as mock_http:
            result = tools.get_pr_files({"repo": "org/repo", "pr_number": 42})
            assert mock_http.call_count == 2
            assert result["count"] == 30
            assert result["truncated"] is True
            assert "truncated_cause" not in result
            assert result["scanned_count"] == 30 + 8
            # The probe's records are diagnostic, not data.
            assert all(f["filename"].startswith("f") for f in result["files"])

    def test_window_exactly_full_is_not_truncated(self):
        page = [
            {"filename": f"f{i}", "status": "modified", "additions": 1, "deletions": 1, "changes": 2, "patch": ""}
            for i in range(30)
        ]
        with patch.object(
            handler,
            "http",
            side_effect=[(200, page, {}), (200, [], {})],
        ) as mock_http:
            result = tools.get_pr_files({"repo": "org/repo", "pr_number": 42})
            assert mock_http.call_count == 2
            assert result["count"] == 30
            assert "truncated" not in result

    def test_full_window_probe_failure_reports_probe_failed(self):
        page = [
            {"filename": f"f{i}", "status": "modified", "additions": 1, "deletions": 1, "changes": 2, "patch": ""}
            for i in range(30)
        ]
        with patch.object(
            handler,
            "http",
            side_effect=[
                (200, page, {"x-ratelimit-remaining": "5"}),
                (0, {"error": "request failed"}, {}),
            ],
        ):
            result = tools.get_pr_files({"repo": "org/repo", "pr_number": 42})
            assert result["count"] == 30
            assert result["truncated"] is True
            assert result["truncated_cause"] == "probe_failed"
            assert result["_rate_limit_remaining"] == 5

    def test_max_results_clamped_at_bottom(self):
        page = [
            {"filename": f"f{i}", "status": "modified", "additions": 1, "deletions": 1, "changes": 2, "patch": ""}
            for i in range(60)
        ]
        for bad in (0, -5):
            with patch.object(handler, "http", side_effect=[(200, page, {}), (200, [], {})]):
                result = tools.get_pr_files({"repo": "org/repo", "pr_number": 42, "max_results": bad})
                assert result["count"] == 1, bad
                assert result["files"][0]["filename"] == "f0"

    def test_error_status(self):
        with _mock_http(404, {"message": "Not Found"}):
            result = tools.get_pr_files({"repo": "org/repo", "pr_number": 42})
            assert "error" in result


# --- github_get_pr_reviews ---


class TestGetPrReviews:
    def test_basic(self):
        reviews = [
            {
                "id": 1,
                "user": {"login": "bob"},
                "state": "APPROVED",
                "body": "LGTM",
                "submitted_at": "2026-03-25T10:00:00Z",
            },
        ]
        with _mock_http(200, reviews):
            result = tools.get_pr_reviews({"repo": "org/repo", "pr_number": 42})
            assert result["count"] == 1
            assert result["reviews"][0]["state"] == "APPROVED"
            assert "truncated" not in result

    def test_newest_first_across_pages(self):
        # Two chronological pages; the endpoint walks, reverses, and
        # keeps the newest slice. Single-page fixtures cannot show
        # the reversal.
        page1 = [
            {
                "id": i,
                "user": {"login": "bob"},
                "state": "COMMENTED",
                "body": "",
                "submitted_at": "2026-03-25T10:00:00Z",
            }
            for i in range(100)
        ]
        page2 = [
            {
                "id": 100 + i,
                "user": {"login": "alice"},
                "state": "APPROVED",
                "body": "",
                "submitted_at": "2026-03-26T10:00:00Z",
            }
            for i in range(75)
        ]
        with patch.object(
            handler,
            "http",
            side_effect=[(200, page1, {}), (200, page2, {})],
        ) as mock_http:
            result = tools.get_pr_reviews({"repo": "org/repo", "pr_number": 42})
            assert mock_http.call_count == 2
            assert result["count"] == 50
            assert result["reviews"][0]["id"] == 174  # newest first
            assert result["reviews"][-1]["id"] == 125
            # Complete walk, more records than the window: the
            # overflow is marked (no cause -- everything was seen).
            assert result["truncated"] is True
            assert "truncated_cause" not in result

    def test_max_results_caps_the_count(self):
        page = [
            {
                "id": i,
                "user": {"login": "bob"},
                "state": "COMMENTED",
                "body": "",
                "submitted_at": "2026-03-25T10:00:00Z",
            }
            for i in range(120)
        ]
        with patch.object(handler, "http", side_effect=[(200, page, {}), (200, [], {})]) as mock_http:
            result = tools.get_pr_reviews({"repo": "org/repo", "pr_number": 42, "max_results": 10})
            assert mock_http.call_count == 2
            assert result["count"] == 10
            assert result["reviews"][0]["id"] == 119

    def test_walker_probe_failure_reports_probe_failed(self):
        # The shared walker's probe-failure branch: completeness is
        # unknown -- NOT the same fact as "more data exists" -- and
        # the failed response's quota measurement must survive.
        full_page = [
            {
                "id": i,
                "user": {"login": "bob"},
                "state": "COMMENTED",
                "body": "",
                "submitted_at": "2026-03-25T10:00:00Z",
            }
            for i in range(100)
        ]
        pages = [(200, full_page, {})] * tools._MAX_PAGES + [
            (429, {"message": "rate limited"}, {"x-ratelimit-remaining": "7"})
        ]
        with patch.object(handler, "http", side_effect=pages):
            result = tools.get_pr_reviews({"repo": "org/repo", "pr_number": 42})
            assert result["truncated"] is True
            assert result["truncated_cause"] == "probe_failed"
            assert result["_rate_limit_remaining"] == 7

    def test_walker_probe_transport_failure_keeps_last_quota(self):
        # A transport failure carries no quota measurement at all;
        # the walk's last page is then the freshest one the call saw,
        # so its measurement must survive instead of being replaced
        # by nothing.
        full_page = [
            {
                "id": i,
                "user": {"login": "bob"},
                "state": "COMMENTED",
                "body": "",
                "submitted_at": "2026-03-25T10:00:00Z",
            }
            for i in range(100)
        ]
        pages = [(200, full_page, {"x-ratelimit-remaining": "42"})] * tools._MAX_PAGES + [
            (0, {"error": "request failed"}, {})
        ]
        with patch.object(handler, "http", side_effect=pages) as mock_http:
            result = tools.get_pr_reviews({"repo": "org/repo", "pr_number": 42})
            assert mock_http.call_count == tools._MAX_PAGES + 1
            assert result["truncated"] is True
            assert result["truncated_cause"] == "probe_failed"
            assert result["_rate_limit_remaining"] == 42

    def test_page_cap_marks_truncated(self):
        full_page = [
            {
                "id": i,
                "user": {"login": "bob"},
                "state": "COMMENTED",
                "body": "",
                "submitted_at": "2026-03-25T10:00:00Z",
            }
            for i in range(100)
        ]
        pages = [(200, full_page, {})] * (tools._MAX_PAGES + 1)
        with patch.object(handler, "http", side_effect=pages) as mock_http:
            result = tools.get_pr_reviews({"repo": "org/repo", "pr_number": 42})
            assert mock_http.call_count == tools._MAX_PAGES + 1
            # Only the oldest records were scanned: the output is the
            # newest of what was walked, and says so.
            assert result["truncated"] is True
            assert result["truncated_cause"] == "page_cap"
            assert result["scanned_count"] == 100 * (tools._MAX_PAGES + 1)

    def test_page_cap_probe_finds_true_end(self):
        # Exactly cap-sized thread: the probe returns an empty page,
        # so the walk completed -- no page_cap marker, only overflow.
        full_page = [
            {
                "id": i,
                "user": {"login": "bob"},
                "state": "COMMENTED",
                "body": "",
                "submitted_at": "2026-03-25T10:00:00Z",
            }
            for i in range(100)
        ]
        pages = [(200, full_page, {})] * tools._MAX_PAGES + [(200, [], {})]
        with patch.object(handler, "http", side_effect=pages) as mock_http:
            result = tools.get_pr_reviews({"repo": "org/repo", "pr_number": 42})
            assert mock_http.call_count == tools._MAX_PAGES + 1
            assert "truncated_cause" not in result
            assert result["truncated"] is True  # 1000 > window of 50
            assert result["count"] == 50

    def test_mid_loop_failure_fails_whole_call(self):
        full_page = [
            {
                "id": i,
                "user": {"login": "bob"},
                "state": "COMMENTED",
                "body": "",
                "submitted_at": "2026-03-25T10:00:00Z",
            }
            for i in range(100)
        ]
        with patch.object(
            handler,
            "http",
            side_effect=[
                (200, full_page, {}),
                (429, {"message": "rate limited"}, {}),
            ],
        ):
            result = tools.get_pr_reviews({"repo": "org/repo", "pr_number": 42})
            # Fail-whole, and the spend is reported: page 1 was
            # scanned before page 2 died.
            assert result["error"] == "HTTP 429: rate limited"
            assert result["scanned_count"] == 100

    def test_mid_loop_failure_keeps_rate_limit_info(self):
        # The walk spent page 1's request before dying on page 2; a
        # caller that retries would spend it again. The failing
        # response's quota signal must survive into the error result
        # so the retrier can see the budget.
        full_page = [
            {
                "id": i,
                "user": {"login": "bob"},
                "state": "COMMENTED",
                "body": "",
                "submitted_at": "2026-03-25T10:00:00Z",
            }
            for i in range(100)
        ]
        with patch.object(
            handler,
            "http",
            side_effect=[
                (200, full_page, {}),
                (403, {"message": "rate limited"}, {"x-ratelimit-remaining": "42"}),
            ],
        ):
            result = tools.get_pr_reviews({"repo": "org/repo", "pr_number": 42})
            assert result["error"] == "HTTP 403: rate limited"
            assert result["_rate_limit_remaining"] == 42

    def test_error_status(self):
        with _mock_http(404, {"message": "Not Found"}):
            result = tools.get_pr_reviews({"repo": "org/repo", "pr_number": 42})
            assert "error" in result

    def test_max_results_clamped_to_100(self):
        # A caller asking for 250 must not get 250: the advertised
        # cap is 100, and the walk pages at per_page=100 regardless.
        page = [
            {
                "id": i,
                "user": {"login": "bob"},
                "state": "COMMENTED",
                "body": "",
                "submitted_at": "2026-03-25T10:00:00Z",
            }
            for i in range(100)
        ]
        with patch.object(
            handler,
            "http",
            side_effect=[(200, page, {}), (200, page[:50], {})],
        ) as mock_http:
            result = tools.get_pr_reviews({"repo": "org/repo", "pr_number": 42, "max_results": 250})
            assert result["count"] == 100
            for call in mock_http.call_args_list:
                query = call[1].get("query") or call[0][2]
                assert query["per_page"] == "100"

    def test_max_results_clamped_at_bottom(self):
        # 0 must not walk 11 requests to return nothing, and a
        # negative must not slice from the end and return MORE than
        # requested (reviews[:-5] keeps all but the newest 5).
        page = [
            {
                "id": i,
                "user": {"login": "bob"},
                "state": "COMMENTED",
                "body": "",
                "submitted_at": "2026-03-25T10:00:00Z",
            }
            for i in range(100)
        ]
        for bad in (0, -5):
            with patch.object(handler, "http", side_effect=[(200, page, {}), (200, [], {})]):
                result = tools.get_pr_reviews({"repo": "org/repo", "pr_number": 42, "max_results": bad})
                assert result["count"] == 1, bad
                assert result["reviews"][0]["id"] == 99  # the newest record

    def test_rate_limit_warning_propagates(self):
        # Low remaining-quota header on the LAST page (the freshest
        # measurement the walk saw) surfaces in the result.
        page = [
            {
                "id": i,
                "user": {"login": "bob"},
                "state": "COMMENTED",
                "body": "",
                "submitted_at": "2026-03-25T10:00:00Z",
            }
            for i in range(100)
        ]
        with patch.object(
            handler,
            "http",
            side_effect=[(200, page, {}), (200, page[:42], {"x-ratelimit-remaining": "42"})],
        ):
            result = tools.get_pr_reviews({"repo": "org/repo", "pr_number": 42})
            assert result["count"] == 50
            assert result["_rate_limit_remaining"] == 42

    def test_rate_limit_header_casing_matches_canonical_form(self):
        # The proxy delivers Go's canonical MIME casing
        # (X-Ratelimit-Remaining) -- an exact-case lookup for any
        # other spelling silently drops the signal on every path.
        page = [
            {
                "id": i,
                "user": {"login": "bob"},
                "state": "COMMENTED",
                "body": "",
                "submitted_at": "2026-03-25T10:00:00Z",
            }
            for i in range(100)
        ]
        with patch.object(
            handler,
            "http",
            side_effect=[(200, page, {}), (200, page[:42], {"X-Ratelimit-Remaining": "42"})],
        ):
            result = tools.get_pr_reviews({"repo": "org/repo", "pr_number": 42})
            assert result["_rate_limit_remaining"] == 42

    def test_probe_query_carries_walk_context_and_rate_limit(self):
        # The probe must fetch page _MAX_PAGES+1 at per_page=100 (a
        # probe that refetched page 1 would always see records and
        # always claim page_cap), and its response is the freshest
        # quota measurement -- the headers must survive into the
        # result.
        full_page = [
            {
                "id": i,
                "user": {"login": "bob"},
                "state": "COMMENTED",
                "body": "",
                "submitted_at": "2026-03-25T10:00:00Z",
            }
            for i in range(100)
        ]
        pages = [(200, full_page, {})] * tools._MAX_PAGES + [(200, full_page[:1], {"x-ratelimit-remaining": "42"})]
        with patch.object(handler, "http", side_effect=pages) as mock_http:
            result = tools.get_pr_reviews({"repo": "org/repo", "pr_number": 42})
            assert mock_http.call_count == tools._MAX_PAGES + 1
            probe = mock_http.call_args_list[-1][1].get("query") or mock_http.call_args_list[-1][0][2]
            assert probe["page"] == str(tools._MAX_PAGES + 1)
            assert probe["per_page"] == "100"
            assert result["_rate_limit_remaining"] == 42

    def test_review_bodies_clip_with_flag(self):
        # A review body past the clip limit must come back clipped
        # and flagged -- removing this clip would reintroduce the
        # 65K-body guard blowout the series fixed, undetected.
        reviews = [
            {
                "id": 1,
                "user": {"login": "bot"},
                "state": "COMMENTED",
                "body": "x" * (tools._MAX_COMMENT_BODY_BYTES + 100),
                "submitted_at": "2026-03-26T10:00:00Z",
            }
        ]
        with _mock_http(200, reviews):
            result = tools.get_pr_reviews({"repo": "org/repo", "pr_number": 42})
            body = result["reviews"][0]["body"]
            assert body.startswith("x" * tools._MAX_COMMENT_BODY_BYTES)
            assert body.endswith("clipped]")
            assert result["reviews"][0]["body_clipped"] is True


# --- github_get_pr_review_comments ---


REVIEW_COMMENTS = [
    {
        "id": 400,
        "user": {"login": "bob"},
        "path": "src/app.py",
        "line": 10,
        "side": "RIGHT",
        "diff_hunk": "@@ -1,2 +1,3 @@\nline",
        "body": "Newest comment",
        "created_at": "2026-03-26T10:00:00Z",
        "in_reply_to_id": None,
    },
    {
        "id": 300,
        "user": {"login": "alice"},
        "path": "src/app.py",
        "line": 3,
        "side": "RIGHT",
        "diff_hunk": "@@ -1,2 +1,3 @@\nline",
        "body": "Older comment",
        "created_at": "2026-03-25T10:00:00Z",
        "in_reply_to_id": None,
    },
]


class TestGetPrReviewComments:
    def test_basic_newest_first_order_preserved(self):
        with _mock_http(200, REVIEW_COMMENTS):
            result = tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42})
            assert result["count"] == 2
            assert [c["id"] for c in result["comments"]] == [400, 300]
            first = result["comments"][0]
            assert first["user"] == "bob"
            assert first["path"] == "src/app.py"
            assert first["line"] == 10
            assert first["side"] == "RIGHT"
            assert first["body"] == "Newest comment"
            assert first["created_at"] == "2026-03-26T10:00:00Z"

    def test_query_sorts_newest_first(self):
        with _mock_http(200, REVIEW_COMMENTS) as mock_http:
            tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42})
            query = mock_http.call_args[1].get("query") or mock_http.call_args[0][2]
            # Bare direction=desc is ignored by GitHub -- sort must
            # accompany direction for newest-first ordering.
            assert query["sort"] == "created"
            assert query["direction"] == "desc"
            assert query["per_page"] == "50"

    def test_max_results_caps_the_count(self):
        with _mock_http(200, REVIEW_COMMENTS) as mock_http:
            result = tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42, "max_results": 1})
            assert result["count"] == 1
            assert result["comments"][0]["id"] == 400
            query = mock_http.call_args[1].get("query") or mock_http.call_args[0][2]
            assert query["per_page"] == "1"

    def test_error_status(self):
        with _mock_http(404, {"message": "Not Found"}):
            result = tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42})
            assert "error" in result

    def test_diff_hunk_omitted_by_default(self):
        with _mock_http(200, REVIEW_COMMENTS):
            result = tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42})
            assert all("diff_hunk" not in c for c in result["comments"])

    def test_include_hunks_opt_in(self):
        with _mock_http(200, REVIEW_COMMENTS):
            result = tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42, "include_hunks": True})
            assert all(c["diff_hunk"].startswith("@@") for c in result["comments"])

    def test_long_hunks_clipped_by_bytes(self):
        # The server's output guard truncates oversized output
        # silently, dropping the tail. Hunks on the opt-in path are
        # clipped in the unit the guard measures (UTF-8 bytes).
        huge = "@" * 4096
        comments = [
            {
                "id": i,
                "user": {"login": "alice"},
                "path": "src/app.py",
                "line": 1,
                "side": "RIGHT",
                "diff_hunk": huge,
                "body": "b",
                "created_at": "2026-03-25T10:00:00Z",
                "in_reply_to_id": None,
            }
            for i in range(3)
        ]
        with _mock_http(200, comments):
            result = tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42, "include_hunks": True})
            hunk = result["comments"][0]["diff_hunk"]
            assert len(hunk.encode("utf-8")) <= tools._MAX_DIFF_HUNK_BYTES + 40
            assert hunk.endswith(" [... 4096 bytes total, clipped]")
            # The structured flag is the unforgeable clip signal: the
            # inline marker is plain text inside an untrusted field.
            assert all(c["diff_hunk_clipped"] is True for c in result["comments"])
        # under-limit hunks pass through untouched:
        comment = dict(comments[0], diff_hunk="@@ -1,2 +1,3 @@\nctx")
        with _mock_http(200, [comment]):
            result = tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42, "include_hunks": True})
            assert result["comments"][0]["diff_hunk"] == "@@ -1,2 +1,3 @@\nctx"
            assert "diff_hunk_clipped" not in result["comments"][0]

    def test_bodies_clipped_by_bytes(self):
        # Bodies clip in UTF-8 BYTES (the unit the server guard
        # measures), with the marker reporting the ORIGINAL size in
        # the same unit.
        comments = [
            {
                "id": 1,
                "user": {"login": "alice"},
                "path": "src/app.py",
                "line": 1,
                "side": "RIGHT",
                "body": "x" * 2500,
                "created_at": "2026-03-25T10:00:00Z",
                "in_reply_to_id": None,
            },
        ]
        with _mock_http(200, comments):
            result = tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42})
            body = result["comments"][0]["body"]
            assert body.startswith("x" * tools._MAX_COMMENT_BODY_BYTES)
            assert body.endswith(" [... 2500 bytes total, clipped]")
            assert result["comments"][0]["body_clipped"] is True

    def test_clip_boundary_drops_partial_multibyte_char(self):
        # A clip landing mid-3-byte-char drops the partial char: the
        # clipped TEXT (before the marker) re-encodes to at most the
        # byte limit; the ~35-byte marker rides outside it.
        clip_point = tools._MAX_COMMENT_BODY_BYTES // 3 * 3 + 1  # cut inside a char
        text = "\u3042" * (clip_point // 3 + 1)
        clipped, was_clipped = tools._clip_text(text, tools._MAX_COMMENT_BODY_BYTES)
        assert was_clipped is True
        prefix = clipped[: clipped.rindex(" [...")]
        assert len(prefix.encode("utf-8")) <= tools._MAX_COMMENT_BODY_BYTES
        assert len(text.encode("utf-8")) > tools._MAX_COMMENT_BODY_BYTES

    def test_under_limit_text_not_flagged(self):
        text, was_clipped = tools._clip_text("short body", tools._MAX_COMMENT_BODY_BYTES)
        assert text == "short body"
        assert was_clipped is False

    def test_null_body_becomes_empty_string(self):
        comments = [
            {
                "id": 1,
                "user": {"login": "alice"},
                "path": "src/app.py",
                "line": 1,
                "side": "RIGHT",
                "body": None,
                "created_at": "2026-03-25T10:00:00Z",
                "in_reply_to_id": None,
            },
        ]
        with _mock_http(200, comments):
            result = tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42})
            assert result["comments"][0]["body"] == ""
            assert "body_clipped" not in result["comments"][0]

    def test_bodies_bounded_under_output_guard(self):
        # Bound oracle, content-class sweep: 100 records whose bodies
        # are the WORST case per UTF-8 width (2-byte, 3-byte CJK,
        # 4-byte astral; each clipped at the byte limit) must stay
        # under the server's 512KB output guard. The guard truncates
        # the SERIALIZED text, and the handler's format=json wire is
        # the compact ensure_ascii form -- the largest measured
        # serialization -- so that exact form is what the oracle
        # asserts.
        fills = {
            "two_byte": "\u00e9",
            "cjk": "\u3042",
            "astral": "\U0001f600",
        }
        for label, unit in fills.items():
            body = unit * (65000 // len(unit.encode("utf-8")))
            comments = [
                {
                    "id": i,
                    "user": {"login": "alice"},
                    "path": "src/app.py",
                    "line": 1,
                    "side": "RIGHT",
                    "body": body,
                    "created_at": "2026-03-25T10:00:00Z",
                    "in_reply_to_id": None,
                }
                for i in range(100)
            ]
            with _mock_http(200, comments):
                result = tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42, "max_results": 100})
            wire = json.dumps(result, separators=(",", ":"), ensure_ascii=True)
            assert len(wire.encode("utf-8")) < 512 * 1024, label


# --- github_get_pr_review_comments: since filter ---


def _rc(comment_id, created_at):
    return {
        "id": comment_id,
        "user": {"login": "alice"},
        "path": "src/app.py",
        "line": 1,
        "side": "RIGHT",
        "body": f"comment {comment_id}",
        "created_at": created_at,
        "in_reply_to_id": None,
    }


class TestGetPrReviewCommentsSince:
    def test_filters_before_slicing_to_max_results(self):
        # 80 records newer than since plus 20 older, newest first, in
        # ONE 100-record page. The window must be the NEWEST 50 of
        # the matches. NOTE: this test pins the window + truncated
        # marker jointly; the filter-vs-slice ORDER on ids is pinned
        # by test_unsorted_page_keeps_matches_past_raw_cutoff,
        # whose fixture places matches past the raw cutoff -- under
        # complete filter removal this test still passes (its
        # matches form the raw head), the other one does not.
        matches = [_rc(i, f"2026-03-26T{10 + i // 60}:{i % 60:02d}:00Z") for i in range(80)]
        older = [_rc(1000 + i, f"2026-03-25T{10 + i // 60}:{i % 60:02d}:00Z") for i in range(20)]
        page = list(reversed(matches)) + older  # newest first
        with patch.object(handler, "http", return_value=(200, page, {})) as mock_http:
            result = tools.get_pr_review_comments(
                {"repo": "org/repo", "pr_number": 42, "since": "2026-03-26T00:00:00Z"}
            )
            assert mock_http.call_count == 1
            assert result["count"] == 50
            assert result["comments"][0]["id"] == 79  # newest match first
            assert result["comments"][-1]["id"] == 30
            assert result["truncated"] is True
            assert result["scanned_count"] == 100
            assert "truncated_cause" not in result

    def test_all_matches_returned_when_under_window(self):
        with _mock_http(200, [_rc(1, "2026-03-26T10:00:00Z"), _rc(2, "2026-03-25T10:00:00Z")]):
            result = tools.get_pr_review_comments(
                {"repo": "org/repo", "pr_number": 42, "since": "2026-03-26T00:00:00Z"}
            )
            assert result["count"] == 1
            assert result["comments"][0]["id"] == 1
            assert "truncated" not in result

    def test_page_cap_trips_truncated_marker(self):
        # Every page full of matches AND the probe page full too:
        # the walk stops past the cap and says so, not presenting a
        # mid-walk window as complete.
        full_page = [_rc(i, "2026-03-26T10:00:00Z") for i in range(100)]
        pages = [(200, full_page, {})] * (tools._MAX_PAGES + 1)
        with patch.object(handler, "http", side_effect=pages) as mock_http:
            result = tools.get_pr_review_comments(
                {"repo": "org/repo", "pr_number": 42, "since": "2026-03-26T00:00:00Z"}
            )
            assert mock_http.call_count == tools._MAX_PAGES + 1
            assert result["truncated"] is True
            assert result["truncated_cause"] == "page_cap"
            assert result["scanned_count"] == 100 * (tools._MAX_PAGES + 1)

    def test_page_cap_probe_finds_true_end(self):
        # A thread of exactly cap-sized matches ends on a full page:
        # the probe returning an empty page means the walk actually
        # completed -- no page_cap marker, only the window overflow.
        full_page = [_rc(i, "2026-03-26T10:00:00Z") for i in range(100)]
        pages = [(200, full_page, {})] * tools._MAX_PAGES + [(200, [], {})]
        with patch.object(handler, "http", side_effect=pages) as mock_http:
            result = tools.get_pr_review_comments(
                {"repo": "org/repo", "pr_number": 42, "since": "2026-03-26T00:00:00Z"}
            )
            assert mock_http.call_count == tools._MAX_PAGES + 1
            assert "truncated_cause" not in result
            assert result["truncated"] is True  # 1000 matches > window
            assert result["count"] == 50

    def test_page_cap_probe_failure_reports_probe_failed(self):
        # The probe could not tell us anything: completeness stays
        # unknown, which is NOT the same fact as "more data exists" --
        # the caller retries the call instead of narrowing the window.
        # The failed response's quota measurement rides along.
        full_page = [_rc(i, "2026-03-26T10:00:00Z") for i in range(100)]
        pages = [(200, full_page, {})] * tools._MAX_PAGES + [
            (403, {"message": "rate limited"}, {"x-ratelimit-remaining": "3"})
        ]
        with patch.object(handler, "http", side_effect=pages) as mock_http:
            result = tools.get_pr_review_comments(
                {"repo": "org/repo", "pr_number": 42, "since": "2026-03-26T00:00:00Z"}
            )
            assert mock_http.call_count == tools._MAX_PAGES + 1
            assert result["truncated"] is True
            assert result["truncated_cause"] == "probe_failed"
            assert result["_rate_limit_remaining"] == 3

    def test_page_cap_probe_transport_failure_keeps_last_quota(self):
        # A transport failure carries no quota measurement at all;
        # the walk's last page is then the freshest one the call saw,
        # so its measurement must survive instead of being replaced
        # by nothing.
        full_page = [_rc(i, "2026-03-26T10:00:00Z") for i in range(100)]
        pages = [(200, full_page, {"x-ratelimit-remaining": "42"})] * tools._MAX_PAGES + [
            (0, {"error": "request failed"}, {})
        ]
        with patch.object(handler, "http", side_effect=pages) as mock_http:
            result = tools.get_pr_review_comments(
                {"repo": "org/repo", "pr_number": 42, "since": "2026-03-26T00:00:00Z"}
            )
            assert mock_http.call_count == tools._MAX_PAGES + 1
            assert result["truncated"] is True
            assert result["truncated_cause"] == "probe_failed"
            assert result["_rate_limit_remaining"] == 42

    def test_probe_straddling_boundary_counts_as_cap(self):
        # A probe page holding BOTH matches and pre-since records
        # proves matches exist past the cap -- and those probe matches
        # are never collected (the probe is diagnostic, not data).
        # Treating it as a completed walk would label a result with a
        # missing match as "everything seen".
        full_page = [_rc(i, "2026-03-26T10:00:00Z") for i in range(100)]
        probe = [_rc(900, "2026-03-26T09:00:00Z")] + [_rc(1000 + i, "2026-03-25T10:00:00Z") for i in range(99)]
        pages = [(200, full_page, {})] * tools._MAX_PAGES + [(200, probe, {})]
        with patch.object(handler, "http", side_effect=pages) as mock_http:
            result = tools.get_pr_review_comments(
                {"repo": "org/repo", "pr_number": 42, "since": "2026-03-26T00:00:00Z"}
            )
            assert mock_http.call_count == tools._MAX_PAGES + 1
            assert result["truncated"] is True
            assert result["truncated_cause"] == "page_cap"
            assert all(c["id"] != 900 for c in result["comments"])

    def test_mid_loop_failure_fails_whole_call(self):
        page_ok = [_rc(i, "2026-03-26T10:00:00Z") for i in range(100)]
        with patch.object(
            handler,
            "http",
            side_effect=[
                (200, page_ok, {}),
                (0, {"error": {"code": "rate_limited", "message": "domain api.github.com rate limited"}}, {}),
            ],
        ):
            result = tools.get_pr_review_comments(
                {"repo": "org/repo", "pr_number": 42, "since": "2026-03-26T00:00:00Z"}
            )
            # Fail-whole: page 1 is discarded, no silent partial data.
            # The transport failure's detail must surface, not a
            # bare "HTTP 0" -- the walk's spend reporting is useless
            # if the reason is unnamed.
            assert "error" in result
            assert "rate limited" in result["error"]
            assert "comments" not in result

    def test_mid_loop_failure_keeps_rate_limit_info(self):
        # Same contract as the other walks: the failing page's quota
        # signal survives into the error result, so a retrying
        # caller sees what the failed walk already spent.
        page_ok = [_rc(i, "2026-03-26T10:00:00Z") for i in range(100)]
        with patch.object(
            handler,
            "http",
            side_effect=[
                (200, page_ok, {}),
                (403, {"message": "rate limited"}, {"x-ratelimit-remaining": "42"}),
            ],
        ):
            result = tools.get_pr_review_comments(
                {"repo": "org/repo", "pr_number": 42, "since": "2026-03-26T00:00:00Z"}
            )
            assert "error" in result
            assert result["_rate_limit_remaining"] == 42

    def test_since_boundary_stops_pagination_early(self):
        # Newest-first pages turn older inside page 2: no third call.
        page1 = [_rc(i, f"2026-03-26T11:{i:02d}:00Z") for i in range(100)]
        page2 = [_rc(100 + i, f"2026-03-26T10:{i:02d}:00Z") for i in range(99)] + [_rc(999, "2026-03-20T10:00:00Z")]
        with patch.object(
            handler,
            "http",
            side_effect=[(200, page1, {}), (200, page2, {})],
        ) as mock_http:
            result = tools.get_pr_review_comments(
                {"repo": "org/repo", "pr_number": 42, "since": "2026-03-26T00:00:00Z"}
            )
            assert mock_http.call_count == 2
            assert result["count"] == 50
            assert result["truncated"] is True
            assert "truncated_cause" not in result

    def test_no_since_single_page(self):
        with _mock_http(200, REVIEW_COMMENTS) as mock_http:
            result = tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42})
            assert mock_http.call_count == 1
            # The walk's request cost was paid; the count is on every
            # result now, not only the since-filtered ones.
            assert result["scanned_count"] == len(REVIEW_COMMENTS)
            query = mock_http.call_args[1].get("query") or mock_http.call_args[0][2]
            assert query["per_page"] == "50"

    def test_max_results_clamped_at_bottom(self):
        # 0 or negative must not produce an empty window or an
        # end-slice that drops the newest records.
        # The endpoint serves newest-first pages (sort=created,
        # direction=desc), so the fixture is newest-first too.
        page = [_rc(i, f"2026-03-26T10:{i:02d}:00Z") for i in reversed(range(60))]
        for bad in (0, -5):
            with patch.object(
                handler,
                "http",
                side_effect=[(200, page, {}), (200, [], {})],
            ):
                result = tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42, "max_results": bad})
                assert result["count"] == 1, bad
                assert result["comments"][0]["id"] == 59  # the newest record

    def test_full_window_probes_second_page(self):
        # A full window page cannot prove completeness -- 58 records
        # behind a 50-record window look like a complete thread. A
        # non-empty probe means records older than the window exist.
        page = [_rc(i, f"2026-03-26T10:{i:02d}:00Z") for i in range(50)]
        older = [_rc(100 + i, f"2026-03-25T10:{i:02d}:00Z") for i in range(8)]
        with patch.object(
            handler,
            "http",
            side_effect=[(200, page, {}), (200, older, {})],
        ) as mock_http:
            result = tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42})
            assert mock_http.call_count == 2
            assert result["count"] == 50
            assert result["truncated"] is True
            assert "truncated_cause" not in result
            assert result["scanned_count"] == 50 + 8  # window page + probe
            # The probe's records are diagnostic, not data: they sit
            # past the window the caller asked for.
            assert all(c["id"] < 100 for c in result["comments"])

    def test_window_exactly_full_is_not_truncated(self):
        # A thread that ends exactly at the window size: the probe
        # page comes back empty, so the result is complete.
        page = [_rc(i, f"2026-03-26T10:{i:02d}:00Z") for i in range(50)]
        with patch.object(
            handler,
            "http",
            side_effect=[(200, page, {}), (200, [], {})],
        ) as mock_http:
            result = tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42})
            assert mock_http.call_count == 2
            assert result["count"] == 50
            assert "truncated" not in result

    def test_full_window_probe_failure_reports_probe_failed(self):
        # A failed probe proves nothing: completeness stays unknown
        # (its own cause -- retry the call), and the failed
        # response's quota measurement rides along.
        page = [_rc(i, f"2026-03-26T10:{i:02d}:00Z") for i in range(50)]
        with patch.object(
            handler,
            "http",
            side_effect=[(200, page, {}), (403, {"message": "rate limited"}, {"x-ratelimit-remaining": "5"})],
        ):
            result = tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42})
            assert result["count"] == 50
            assert result["truncated"] is True
            assert result["truncated_cause"] == "probe_failed"
            assert result["_rate_limit_remaining"] == 5

    def test_full_window_probe_transport_failure_keeps_last_quota(self):
        # A transport failure carries no quota measurement at all;
        # the window page is then the freshest one the call saw, so
        # its measurement must survive instead of being replaced by
        # nothing.
        page = [_rc(i, f"2026-03-26T10:{i:02d}:00Z") for i in range(50)]
        with patch.object(
            handler,
            "http",
            side_effect=[
                (200, page, {"x-ratelimit-remaining": "42"}),
                (0, {"error": "request failed"}, {}),
            ],
        ):
            result = tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42})
            assert result["count"] == 50
            assert result["truncated"] is True
            assert result["truncated_cause"] == "probe_failed"
            assert result["_rate_limit_remaining"] == 42

    def test_since_walk_probe_of_only_older_records_is_not_a_cap(self):
        # A non-empty probe page with NO matches proves the walk
        # completed: the records past the cap all predate since, so
        # nothing was missed. Only the window overflow remains.
        full_page = [_rc(i, "2026-03-26T10:00:00Z") for i in range(100)]
        older_probe = [_rc(1000 + i, "2026-03-20T10:00:00Z") for i in range(100)]
        pages = [(200, full_page, {})] * tools._MAX_PAGES + [(200, older_probe, {})]
        with patch.object(handler, "http", side_effect=pages) as mock_http:
            result = tools.get_pr_review_comments(
                {"repo": "org/repo", "pr_number": 42, "since": "2026-03-26T00:00:00Z"}
            )
            assert mock_http.call_count == tools._MAX_PAGES + 1
            assert "truncated_cause" not in result
            assert result["truncated"] is True  # 1000 matches > window

    def test_since_walk_continuation_and_probe_queries_carry_the_walk(self):
        # Continuation pages and the cap probe must carry the same
        # walk context as page 1: sort/direction (the boundary stop
        # assumes newest-first pages), per_page, and the page number
        # PAST the cap -- a probe that refetched page 1 would always
        # see matches and always claim page_cap.
        full_page = [_rc(i, "2026-03-26T10:00:00Z") for i in range(100)]
        pages = [(200, full_page, {})] * (tools._MAX_PAGES + 1)
        with patch.object(handler, "http", side_effect=pages) as mock_http:
            tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42, "since": "2026-03-26T00:00:00Z"})
            assert mock_http.call_count == tools._MAX_PAGES + 1
            for call in mock_http.call_args_list:
                query = call[1].get("query") or call[0][2]
                assert query["sort"] == "created"
                assert query["direction"] == "desc"
                assert query["per_page"] == "100"
            page_two = mock_http.call_args_list[1][1].get("query") or mock_http.call_args_list[1][0][2]
            assert page_two["page"] == "2"
            probe = mock_http.call_args_list[-1][1].get("query") or mock_http.call_args_list[-1][0][2]
            assert probe["page"] == str(tools._MAX_PAGES + 1)

    def test_since_walk_probe_refreshes_rate_limit(self):
        # The probe response is the freshest quota measurement the
        # walk saw; its headers must survive into the result.
        full_page = [_rc(i, "2026-03-26T10:00:00Z") for i in range(100)]
        pages = [(200, full_page, {})] * tools._MAX_PAGES + [(200, full_page[:1], {"x-ratelimit-remaining": "42"})]
        with patch.object(handler, "http", side_effect=pages):
            result = tools.get_pr_review_comments(
                {"repo": "org/repo", "pr_number": 42, "since": "2026-03-26T00:00:00Z"}
            )
            assert result["_rate_limit_remaining"] == 42

    def test_full_window_probe_refreshes_rate_limit(self):
        # The no-since overflow probe is the freshest quota
        # measurement that call sees; its headers must survive into
        # the result like the cap probes' do.
        page = [_rc(i, f"2026-03-26T10:{i:02d}:00Z") for i in range(50)]
        older = [_rc(100 + i, f"2026-03-25T10:{i:02d}:00Z") for i in range(8)]
        with patch.object(
            handler,
            "http",
            side_effect=[(200, page, {}), (200, older, {"x-ratelimit-remaining": "42"})],
        ):
            result = tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42})
            assert result["_rate_limit_remaining"] == 42

    def test_naive_since_treated_as_utc(self):
        with _mock_http(200, [_rc(1, "2026-03-26T08:00:00Z"), _rc(2, "2026-03-26T07:00:00Z")]):
            # Date-only since means 2026-03-26T00:00:00+00:00.
            result = tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42, "since": "2026-03-26"})
            assert result["count"] == 2

    def test_z_suffix_since_parses(self):
        # Echoing a created_at from a previous result back as since
        # must work on any supported Python. The boundary itself
        # counts as a match (inclusive).
        with _mock_http(200, [_rc(1, "2026-03-26T10:00:00Z")]):
            result = tools.get_pr_review_comments(
                {"repo": "org/repo", "pr_number": 42, "since": "2026-03-26T10:00:00Z"}
            )
            assert result["count"] == 1

    def test_malformed_since_is_validation_error(self):
        result = tools.get_pr_review_comments({"repo": "org/repo", "pr_number": 42, "since": "not-a-timestamp"})
        assert "error" in result
        assert "ISO-8601" in result["error"]

    def test_unsorted_page_keeps_matches_past_raw_cutoff(self):
        # Matches form a prefix of a properly sorted (newest-first)
        # stream, so filter-then-slice and slice-then-filter coincide
        # there -- but the endpoint can serve unsorted pages with
        # respect to expectations (GitHub silently ignores direction
        # without sort). A page whose raw head predates since must
        # not lose matches sitting past the max_results cutoff in
        # RAW order: filtering must happen before slicing.
        older = [_rc(i, "2026-03-25T10:00:00Z") for i in range(50)]
        matches = [_rc(100 + i, "2026-03-26T10:00:00Z") for i in range(50)]
        page = older + matches  # matches start at raw position 50
        with patch.object(handler, "http", return_value=(200, page, {})):
            result = tools.get_pr_review_comments(
                {"repo": "org/repo", "pr_number": 42, "since": "2026-03-26T00:00:00Z"}
            )
            assert result["count"] == 50
            assert [c["id"] for c in result["comments"]] == list(range(100, 150))

    def test_naive_record_timestamps_normalized_to_utc(self):
        # Records are machine-generated by GitHub and always Z-backed,
        # but a naive record timestamp must not crash the comparison
        # (TypeError) -- it is parsed with the same UTC semantics as
        # `since` itself.
        with patch.object(
            handler,
            "http",
            return_value=(200, [_rc(1, "2026-03-26T10:00:00"), _rc(2, "2026-03-26T08:00:00Z")], {}),
        ):
            result = tools.get_pr_review_comments(
                {"repo": "org/repo", "pr_number": 42, "since": "2026-03-26T09:00:00+00:00"}
            )
            assert result["count"] == 1
            assert result["comments"][0]["id"] == 1

    def test_unparseable_timestamps_are_counted(self):
        # An unparseable record timestamp is excluded by the since
        # filter (and never looks like a walk boundary); the count
        # keeps the exclusion visible -- a changed timestamp contract
        # must surface as skipped_count, not silently shorter results.
        with patch.object(
            handler,
            "http",
            return_value=(200, [_rc(1, "2026-03-26T10:00:00Z"), {**_rc(2, None), "created_at": None}], {}),
        ):
            result = tools.get_pr_review_comments(
                {"repo": "org/repo", "pr_number": 42, "since": "2026-03-26T00:00:00Z"}
            )
            assert result["count"] == 1
            assert result["comments"][0]["id"] == 1
            assert result["skipped_count"] == 1

    def test_naive_since_is_utc_on_pinned_local_tz(self):
        # Naive since means 12:00Z, so the 16:00Z record matches. A
        # local-timezone attachment would make it 17:00Z on an EST
        # host and drop the record -- so pin the host zone for the
        # test (POSIX tzset; restored by hand, monkeypatch only
        # restores the env var).
        old = os.environ.get("TZ")
        try:
            os.environ["TZ"] = "EST5"  # fixed UTC-5, no DST
            time.tzset()
            with patch.object(
                handler,
                "http",
                return_value=(200, [_rc(1, "2026-03-26T16:00:00Z"), _rc(2, "2026-03-26T10:00:00Z")], {}),
            ):
                result = tools.get_pr_review_comments(
                    {"repo": "org/repo", "pr_number": 42, "since": "2026-03-26T12:00:00"}
                )
                assert result["count"] == 1
                assert result["comments"][0]["id"] == 1
        finally:
            if old is None:
                os.environ.pop("TZ", None)
            else:
                os.environ["TZ"] = old
            time.tzset()


# --- github_get_comments ---


class TestGetComments:
    def test_basic(self):
        comments = [
            {
                "id": 1,
                "user": {"login": "alice"},
                "body": "Looks good",
                "created_at": "2026-03-25T10:00:00Z",
                "updated_at": "2026-03-25T10:00:00Z",
                "author_association": "MEMBER",
            },
        ]
        with _mock_http(200, comments):
            result = tools.get_comments({"repo": "org/repo", "issue_number": 10})
            assert result["count"] == 1
            assert result["comments"][0]["user"] == "alice"

    def test_since_forwarded_as_utc(self):
        with _mock_http(200, []) as mock_http:
            result = tools.get_comments({"repo": "org/repo", "issue_number": 10, "since": "2026-03-26T10:00:00Z"})
            assert result["count"] == 0
            query = mock_http.call_args[1].get("query") or mock_http.call_args[0][2]
            assert query["since"] == "2026-03-26T10:00:00Z"

    def test_naive_since_normalized_to_z(self):
        with _mock_http(200, []) as mock_http:
            tools.get_comments({"repo": "org/repo", "issue_number": 10, "since": "2026-03-26T12:00:00"})
            query = mock_http.call_args[1].get("query") or mock_http.call_args[0][2]
            assert query["since"] == "2026-03-26T12:00:00Z"

    def test_since_carried_on_every_walk_page(self):
        # The filter must ride the query on continuation pages and
        # probe pages alike: a page-2 fetch without it would return
        # the thread's OLDEST comments, silently widening the result.
        full_page = [
            {
                "id": i,
                "user": {"login": "alice"},
                "body": "x",
                "created_at": "2026-03-26T10:00:00Z",
                "updated_at": "2026-03-26T10:00:00Z",
                "author_association": "MEMBER",
            }
            for i in range(100)
        ]
        with patch.object(
            handler,
            "http",
            side_effect=[(200, full_page, {}), (200, full_page[:40], {})],
        ) as mock_http:
            tools.get_comments({"repo": "org/repo", "issue_number": 10, "since": "2026-03-26T00:00:00Z"})
            assert mock_http.call_count == 2
            for call in mock_http.call_args_list:
                query = call[1].get("query") or call[0][2]
                assert query["since"] == "2026-03-26T00:00:00Z"

    def test_probe_query_carries_since_and_walk_context(self):
        # A probe rebuilt without the base query would drop since:
        # the endpoint ignores sort/direction, so the probe would
        # return the thread's OLDEST records, see them as non-empty,
        # and set a false page_cap.
        full_page = [
            {
                "id": i,
                "user": {"login": "alice"},
                "body": "x",
                "created_at": "2026-03-26T10:00:00Z",
                "updated_at": "2026-03-26T10:00:00Z",
                "author_association": "MEMBER",
            }
            for i in range(100)
        ]
        pages = [(200, full_page, {})] * (tools._MAX_PAGES + 1)
        with patch.object(handler, "http", side_effect=pages) as mock_http:
            tools.get_comments({"repo": "org/repo", "issue_number": 10, "since": "2026-03-26T00:00:00Z"})
            assert mock_http.call_count == tools._MAX_PAGES + 1
            for call in mock_http.call_args_list:
                query = call[1].get("query") or call[0][2]
                assert query["since"] == "2026-03-26T00:00:00Z"
                assert query["per_page"] == "100"
            probe = mock_http.call_args_list[-1][1].get("query") or mock_http.call_args_list[-1][0][2]
            assert probe["page"] == str(tools._MAX_PAGES + 1)

    def test_max_results_clamped_at_bottom(self):
        # 0 must not return an empty window after a full walk, and a
        # negative must not slice from the end and drop the NEWEST
        # records -- the ones the tool exists to surface.
        full_page = [
            {
                "id": i,
                "user": {"login": "alice"},
                "body": "x",
                "created_at": f"2026-03-26T10:{i:02d}:00Z",
                "updated_at": "2026-03-26T10:00:00Z",
                "author_association": "MEMBER",
            }
            for i in range(100)
        ]
        for bad in (0, -5):
            with patch.object(handler, "http", side_effect=[(200, full_page, {}), (200, [], {})]):
                result = tools.get_comments({"repo": "org/repo", "issue_number": 10, "max_results": bad})
                assert result["count"] == 1, bad
                assert result["comments"][0]["id"] == 99  # the newest record

    def test_issue_comment_bodies_clip_with_flag(self):
        # Same oracle as the reviews tool: the clip call in
        # _issue_comment_record has no other test that would catch
        # its removal.
        comments = [
            {
                "id": 1,
                "user": {"login": "bot"},
                "body": "y" * (tools._MAX_COMMENT_BODY_BYTES + 100),
                "created_at": "2026-03-26T10:00:00Z",
                "updated_at": "2026-03-26T10:00:00Z",
                "author_association": "NONE",
            }
        ]
        with _mock_http(200, comments):
            result = tools.get_comments({"repo": "org/repo", "issue_number": 10})
            body = result["comments"][0]["body"]
            assert body.startswith("y" * tools._MAX_COMMENT_BODY_BYTES)
            assert body.endswith("clipped]")
            assert result["comments"][0]["body_clipped"] is True

    @pytest.mark.parametrize(
        "since,expected",
        [
            ("2026-12-11T10:00:00+02:00", "2026-12-11T08:00:00Z"),
            ("2026-12-11T10:00:00-05:00", "2026-12-11T15:00:00Z"),
        ],
    )
    def test_aware_since_forwards_utc_instant(self, since, expected):
        # The forwarded value must be the UTC INSTANT, not the
        # caller's wall clock relabeled with a Z. Naive-input tests
        # cannot discriminate this: only a non-zero offset can.
        with patch.object(handler, "http", return_value=(200, [], {})) as mock_http:
            result = tools.get_comments({"repo": "org/repo", "issue_number": 10, "since": since})
            assert result["count"] == 0
            query = mock_http.call_args[1].get("query") or mock_http.call_args[0][2]
            assert query["since"] == expected

    def test_subsecond_since_forwarded_exactly(self):
        # Fractional input must round-trip: a strftime-formatted
        # value would truncate to whole seconds and widen the filter.
        with _mock_http(200, []) as mock_http:
            tools.get_comments({"repo": "org/repo", "issue_number": 10, "since": "2026-12-11T10:00:00.123456Z"})
            query = mock_http.call_args[1].get("query") or mock_http.call_args[0][2]
            assert query["since"] == "2026-12-11T10:00:00.123456Z"

    def test_malformed_since_is_validation_error(self):
        result = tools.get_comments({"repo": "org/repo", "issue_number": 10, "since": "yesterday"})
        assert "error" in result
        assert "ISO-8601" in result["error"]

    def test_newest_first_across_pages(self):
        page1 = [
            {
                "id": i,
                "user": {"login": "alice"},
                "body": "old",
                "created_at": "2026-03-25T10:00:00Z",
                "updated_at": "2026-03-25T10:00:00Z",
                "author_association": "MEMBER",
            }
            for i in range(100)
        ]
        page2 = [
            {
                "id": 100 + i,
                "user": {"login": "alice"},
                "body": "new",
                "created_at": "2026-03-26T10:00:00Z",
                "updated_at": "2026-03-26T10:00:00Z",
                "author_association": "MEMBER",
            }
            for i in range(60)
        ]
        with patch.object(
            handler,
            "http",
            side_effect=[(200, page1, {}), (200, page2, {})],
        ) as mock_http:
            result = tools.get_comments({"repo": "org/repo", "issue_number": 10})
            assert mock_http.call_count == 2
            assert result["count"] == 50
            assert result["comments"][0]["id"] == 159  # newest first
            assert result["comments"][-1]["id"] == 110
            # Complete walk, more records than the window (H2): the
            # same overflow marker the review-comments tool carries.
            assert result["truncated"] is True
            assert "truncated_cause" not in result

    def test_page_cap_marks_truncated(self):
        full_page = [
            {
                "id": i,
                "user": {"login": "alice"},
                "body": "x",
                "created_at": "2026-03-25T10:00:00Z",
                "updated_at": "2026-03-25T10:00:00Z",
                "author_association": "MEMBER",
            }
            for i in range(100)
        ]
        pages = [(200, full_page, {})] * (tools._MAX_PAGES + 1)
        with patch.object(handler, "http", side_effect=pages) as mock_http:
            result = tools.get_comments({"repo": "org/repo", "issue_number": 10})
            assert mock_http.call_count == tools._MAX_PAGES + 1
            assert result["truncated"] is True
            assert result["truncated_cause"] == "page_cap"
            assert result["scanned_count"] == 100 * (tools._MAX_PAGES + 1)

    def test_page_cap_probe_finds_true_end(self):
        full_page = [
            {
                "id": i,
                "user": {"login": "alice"},
                "body": "x",
                "created_at": "2026-03-25T10:00:00Z",
                "updated_at": "2026-03-25T10:00:00Z",
                "author_association": "MEMBER",
            }
            for i in range(100)
        ]
        pages = [(200, full_page, {})] * tools._MAX_PAGES + [(200, [], {})]
        with patch.object(handler, "http", side_effect=pages) as mock_http:
            result = tools.get_comments({"repo": "org/repo", "issue_number": 10})
            assert mock_http.call_count == tools._MAX_PAGES + 1
            assert "truncated_cause" not in result
            assert result["truncated"] is True
            assert result["count"] == 50

    def test_mid_loop_failure_fails_whole_call(self):
        full_page = [
            {
                "id": i,
                "user": {"login": "alice"},
                "body": "x",
                "created_at": "2026-03-25T10:00:00Z",
                "updated_at": "2026-03-25T10:00:00Z",
                "author_association": "MEMBER",
            }
            for i in range(100)
        ]
        with patch.object(
            handler,
            "http",
            side_effect=[
                (200, full_page, {}),
                (0, {"error": {"code": "transport_error", "message": "request failed"}}, {}),
            ],
        ):
            result = tools.get_comments({"repo": "org/repo", "issue_number": 10})
            # Fail-whole: the transport failure's detail must
            # surface, not a bare "HTTP 0".
            assert "error" in result
            assert "request failed" in result["error"]
            assert "comments" not in result


# --- github_get_review_details ---


def _ic(comment_id, body, created_at, in_reply_to_id=None, diff_hunk="@@ ctx"):
    return {
        "id": comment_id,
        "user": {"login": "alice"},
        "path": "src/app.py",
        "line": 1,
        "side": "RIGHT",
        "diff_hunk": diff_hunk,
        "body": body,
        "created_at": created_at,
        "in_reply_to_id": in_reply_to_id,
    }


class TestGetReviewComments:
    def test_bodies_returned_in_full(self):
        # The recovery contract: a body past the listing clip limit
        # comes through whole, with no body_clipped flag. The
        # listing tools would have clipped this to 1500 bytes.
        long_body = "y" * (tools._MAX_COMMENT_BODY_BYTES + 500)
        review_comments = [_ic(1, long_body, "2026-03-26T10:00:00Z")]
        with _mock_http(200, review_comments):
            result = tools.get_review_details({"repo": "org/repo", "pr_number": 42, "review_id": 7})
            assert result["count"] == 1
            assert result["comments"][0]["body"] == long_body
            assert "body_clipped" not in result["comments"][0]

    def test_newest_first_window(self):
        # Two chronological pages; the walk reverses and keeps the
        # newest window.
        page1 = [_ic(i, "old", f"2026-03-25T10:{i:02d}:00Z") for i in range(100)]
        page2 = [_ic(100 + i, "new", f"2026-03-26T10:{i:02d}:00Z") for i in range(60)]
        with patch.object(
            handler,
            "http",
            side_effect=[(200, page1, {}), (200, page2, {})],
        ) as mock_http:
            result = tools.get_review_details({"repo": "org/repo", "pr_number": 42, "review_id": 7})
            assert mock_http.call_count == 2
            assert result["count"] == 100  # default window
            assert result["comments"][0]["id"] == 159  # newest first
            assert result["truncated"] is True

    def test_page_cap_takes_precedence_over_byte_budget(self):
        # Both truncation causes at once: the walk hit its cap AND
        # the budget dropped records. The cause reports page_cap --
        # the walk-level condition -- with the byte drops implied;
        # a byte_budget override here would hide the missing
        # newest-window data behind a wrong remedy.
        full_page = [_ic(i, "y" * 120_000, f"2026-03-26T10:{i:02d}:00Z") for i in range(100)]
        pages = [(200, full_page, {})] * (tools._MAX_PAGES + 1)
        with patch.object(handler, "http", side_effect=pages):
            result = tools.get_review_details({"repo": "org/repo", "pr_number": 42, "review_id": 7})
        assert result["truncated"] is True
        assert result["truncated_cause"] == "page_cap"
        assert result["count"] < 10  # the budget kept only a few whole

    def test_budget_counts_only_in_window_drops(self):
        # 100 fat records, window of 3: the budget sees the 3 the
        # caller asked for, not the 97 past the window. dropped_count
        # must describe the request, not the whole listing.
        comments = [_ic(i, "y" * 120_000, f"2026-03-26T10:{i % 60:02d}:00Z") for i in range(100)]
        # Full first page, empty probe page: the walk completes with
        # no page_cap, so the only cause left is the byte budget.
        with patch.object(handler, "http", side_effect=[(200, comments, {}), (200, [], {})]):
            result = tools.get_review_details({"repo": "org/repo", "pr_number": 42, "review_id": 7, "max_results": 3})
        assert result["count"] == 2  # 3 requested, 1 dropped for size
        assert result["dropped_count"] == 1
        assert result["truncated_cause"] == "byte_budget"

    def test_byte_budget_drops_oldest_with_marker(self):
        # A record count cannot bound a full-body response: bodies
        # past the budget are dropped oldest-first and the result
        # says so. Narrowing max_results does NOT reach them (the
        # slice is newest-first, no offset); a specific dropped
        # comment is recovered via github_get_comment_thread.
        comments = [
            _ic(i, "y" * 120_000, f"2026-03-26T10:{i:02d}:00Z") for i in range(5)
        ]  # ascending; ~600KB total, budget fits ~2
        with _mock_http(200, comments) as mock_http:
            result = tools.get_review_details({"repo": "org/repo", "pr_number": 42, "review_id": 7})
            assert mock_http.call_count == 1
            assert result["truncated"] is True
            assert result["truncated_cause"] == "byte_budget"
            assert result["dropped_count"] == 5 - result["count"]
            assert 1 <= result["count"] < 5
            # Newest records kept whole: no clip flags on what shows.
            assert all("body_clipped" not in c for c in result["comments"])
            assert result["comments"][0]["id"] == 4  # newest first

    def test_byte_budget_clips_a_single_oversized_record(self):
        # One record over the whole budget is never dropped -- it is
        # the only answer the caller can get; its body clips, flagged.
        body = "\U0001f600" * 200_000  # 800KB raw UTF-8, ~2.4MB escaped
        with _mock_http(200, [_ic(1, body, "2026-03-26T10:00:00Z")]):
            result = tools.get_review_details({"repo": "org/repo", "pr_number": 42, "review_id": 7})
            assert result["count"] == 1
            record = result["comments"][0]
            assert record["body_clipped"] is True
            assert "[... " in record["body"]
            assert len(record["body"].encode("utf-8")) < tools._MAX_FETCH_RESULT_BYTES
            assert "truncated_cause" not in result

    def test_clip_headroom_is_measured_not_fixed(self):
        # The headroom for fields+marker is computed from the record
        # itself: with hunks and a long attacker-controlled path
        # riding outside the body, a fixed allowance let the clipped
        # record overshoot the budget by ~50KB. The whole result must
        # now fit the budget plus the envelope.
        import json as json_mod

        body = "\U0001f600" * 200_000
        record = _ic(1, body, "2026-03-26T10:00:00Z", diff_hunk="@" * 4096)
        record["path"] = "p" * 4096
        with _mock_http(200, [record]):
            result = tools.get_review_details(
                {"repo": "org/repo", "pr_number": 42, "review_id": 7, "include_hunks": True}
            )
        wire = len(json_mod.dumps(result, separators=(",", ":"), ensure_ascii=True).encode("utf-8"))
        assert result["count"] == 1
        assert result["comments"][0]["body_clipped"] is True
        # Budget plus the fixed envelope (count/scanned_count/flags);
        # the record itself no longer rides past the budget.
        assert wire <= tools._MAX_FETCH_RESULT_BYTES + 2048, wire

    def test_fetch_output_bounded_under_guard(self):
        # Worst case per UTF-8 width: max-size astral bodies (each
        # ~64KB raw, ~786KB escaped) must stay under the server
        # guard -- the same oracle shape the listing tools carry.
        import json as json_mod

        fills = {"cjk": "\u3042", "astral": "\U0001f600"}
        for label, unit in fills.items():
            body = unit * (65_536 // len(unit.encode("utf-8")))
            comments = [_ic(i, body, "2026-03-26T10:00:00Z") for i in range(99)]
            # 99 records: short page, so the walk ends naturally and
            # the only truncation cause is the byte budget.
            with _mock_http(200, comments):
                result = tools.get_review_details(
                    {"repo": "org/repo", "pr_number": 42, "review_id": 7, "max_results": 100}
                )
            wire = json_mod.dumps(result, separators=(",", ":"), ensure_ascii=True)
            assert len(wire.encode("utf-8")) < 512 * 1024, label
            assert result["truncated_cause"] == "byte_budget"

    def test_include_hunks_opt_in(self):
        review_comments = [_ic(1, "b", "2026-03-26T10:00:00Z", diff_hunk="@" * 4096)]
        with _mock_http(200, review_comments):
            no_hunks = tools.get_review_details({"repo": "org/repo", "pr_number": 42, "review_id": 7})
            assert "diff_hunk" not in no_hunks["comments"][0]
            with_hunks = tools.get_review_details(
                {"repo": "org/repo", "pr_number": 42, "review_id": 7, "include_hunks": True}
            )
            hunk = with_hunks["comments"][0]["diff_hunk"]
            assert hunk.endswith(" [... 4096 bytes total, clipped]")
            assert with_hunks["comments"][0]["diff_hunk_clipped"] is True

    def test_walker_probe_failure_reports_probe_failed(self):
        # A failed probe on a fetch walk reports probe_failed like
        # every other walk -- completeness unknown, retry the call,
        # quota measurement retained.
        full_page = [_ic(i, "x", "2026-03-26T10:00:00Z") for i in range(100)]
        pages = [(200, full_page, {})] * tools._MAX_PAGES + [
            (429, {"message": "rate limited"}, {"x-ratelimit-remaining": "9"})
        ]
        with patch.object(handler, "http", side_effect=pages):
            result = tools.get_review_details({"repo": "org/repo", "pr_number": 42, "review_id": 7})
            assert result["truncated"] is True
            assert result["truncated_cause"] == "probe_failed"
            assert result["_rate_limit_remaining"] == 9

    def test_page_cap_marks_truncated(self):
        full_page = [_ic(i, "x", "2026-03-26T10:00:00Z") for i in range(100)]
        pages = [(200, full_page, {})] * (tools._MAX_PAGES + 1)
        with patch.object(handler, "http", side_effect=pages) as mock_http:
            result = tools.get_review_details({"repo": "org/repo", "pr_number": 42, "review_id": 7})
            assert mock_http.call_count == tools._MAX_PAGES + 1
            assert result["truncated"] is True
            assert result["truncated_cause"] == "page_cap"

    def test_error_status(self):
        with _mock_http(404, {"message": "Not Found"}):
            result = tools.get_review_details({"repo": "org/repo", "pr_number": 42, "review_id": 7})
            assert "error" in result


class TestGetReview:
    def test_returns_full_summary_body(self):
        # The listing clips review summary bodies at 1500 bytes; this
        # is the recovery path, so the body comes back whole.
        body = "z" * (tools._MAX_COMMENT_BODY_BYTES + 500)
        review = {
            "id": 7,
            "user": {"login": "bot"},
            "state": "CHANGES_REQUESTED",
            "body": body,
            "submitted_at": "2026-03-26T10:00:00Z",
        }
        with _mock_http(200, review):
            result = tools.get_review({"repo": "org/repo", "pr_number": 42, "review_id": 7})
            assert result["review"]["body"] == body
            assert result["review"]["state"] == "CHANGES_REQUESTED"
            assert "body_clipped" not in result["review"]

    def test_error_status(self):
        with _mock_http(404, {"message": "Not Found"}):
            result = tools.get_review({"repo": "org/repo", "pr_number": 42, "review_id": 7})
            assert "error" in result

    def test_error_path_keeps_rate_limit_info(self):
        # Same convention as every other failure path in the plugin:
        # the request was spent, so the quota measurement rides along.
        with patch.object(
            handler,
            "http",
            return_value=(403, {"message": "rate limited"}, {"x-ratelimit-remaining": "42"}),
        ):
            result = tools.get_review({"repo": "org/repo", "pr_number": 42, "review_id": 7})
            assert "error" in result
            assert result["_rate_limit_remaining"] == 42

    def test_response_bounded_at_both_layers(self):
        # Worst case the API allows: a max-length astral review body.
        # The review object itself bounds the tool: the escaped
        # wire (~786KB) and the raw-rune form (~262KB, what the
        # 512KB output guard measures) both stay under their
        # limits with no byte budget needed.
        import json as json_mod

        review = {
            "id": 7,
            "user": {"login": "bot"},
            "state": "COMMENTED",
            "body": "\U0001f600" * 65_536,
            "submitted_at": "2026-03-26T10:00:00Z",
        }
        with _mock_http(200, review):
            result = tools.get_review({"repo": "org/repo", "pr_number": 42, "review_id": 7})
        escaped = len(json_mod.dumps(result, separators=(",", ":"), ensure_ascii=True).encode("utf-8"))
        raw = len(json_mod.dumps(result, separators=(",", ":"), ensure_ascii=False).encode("utf-8"))
        assert escaped < 800_000  # bounded by the review object alone
        assert raw < 512 * 1024


# --- github_get_comment_thread ---


class TestGetCommentThread:
    def _thread_fixture(self):
        top = _ic(10, "top comment", "2026-03-25T10:00:00Z")
        reply1 = _ic(11, "first reply", "2026-03-25T11:00:00Z", in_reply_to_id=10)
        reply2 = _ic(12, "second reply", "2026-03-25T12:00:00Z", in_reply_to_id=10)
        other = _ic(20, "unrelated comment", "2026-03-25T13:00:00Z")
        return [top, reply1, reply2, other]

    def test_returns_thread_with_full_bodies(self):
        comments = self._thread_fixture()
        long_body = "z" * (tools._MAX_COMMENT_BODY_BYTES + 300)
        comments[1]["body"] = long_body
        with _mock_http(200, comments):
            result = tools.get_comment_thread({"repo": "org/repo", "pr_number": 42, "comment_id": 10})
            assert result["comment"]["id"] == 10
            assert result["comment"]["body"] == "top comment"
            assert result["count"] == 2
            # Replies newest first, unrelated comments excluded.
            assert [r["id"] for r in result["replies"]] == [12, 11]
            assert result["replies"][1]["body"] == long_body
            assert "body_clipped" not in result["replies"][1]
            assert "truncated" not in result

    def test_reply_id_re_roots_to_parent(self):
        # Callers hold reply ids as often as top-level ids; the
        # thread is the same either way.
        with _mock_http(200, self._thread_fixture()):
            result = tools.get_comment_thread({"repo": "org/repo", "pr_number": 42, "comment_id": 11})
            assert result["comment"]["id"] == 10
            assert [r["id"] for r in result["replies"]] == [12, 11]

    def test_missing_comment_is_error(self):
        with _mock_http(200, self._thread_fixture()):
            result = tools.get_comment_thread({"repo": "org/repo", "pr_number": 42, "comment_id": 99})
            assert "error" in result
            assert "comments" not in result

    def test_dangling_parent_named_not_the_reply(self):
        # A reply whose parent is absent was itself fetched; the
        # error must name the missing PARENT, not report the
        # fetched record as absent.
        orphan = _ic(11, "orphaned reply", "2026-03-25T11:00:00Z", in_reply_to_id=10)
        with _mock_http(200, [orphan]):
            result = tools.get_comment_thread({"repo": "org/repo", "pr_number": 42, "comment_id": 11})
            assert "error" in result
            assert "parent (10)" in result["error"]
            assert "11" in result["error"]
            assert "replies" not in result

    def test_error_paths_keep_rate_limit_info(self):
        # Both not-found paths return the walk's quota measurement:
        # the walk already spent the requests whether the thread
        # resolved or not.
        orphan = _ic(11, "orphaned reply", "2026-03-25T11:00:00Z", in_reply_to_id=10)
        for comment_id in (11, 99):
            with patch.object(
                handler,
                "http",
                return_value=(200, [orphan], {"x-ratelimit-remaining": "42"}),
            ):
                result = tools.get_comment_thread({"repo": "org/repo", "pr_number": 42, "comment_id": comment_id})
                assert "error" in result
                assert result["_rate_limit_remaining"] == 42, comment_id

    def test_missing_comment_beyond_page_cap_is_flagged(self):
        # The walk covered only part of the listing; the comment may
        # exist past what was scanned, so the error says so.
        full_page = [_ic(i, "x", "2026-03-26T10:00:00Z") for i in range(100)]
        pages = [(200, full_page, {})] * (tools._MAX_PAGES + 1)
        with patch.object(handler, "http", side_effect=pages):
            result = tools.get_comment_thread({"repo": "org/repo", "pr_number": 42, "comment_id": 999})
            assert "error" in result
            assert result["truncated_cause"] == "page_cap"

    def test_missing_comment_past_failed_probe_is_flagged(self):
        # A failed probe proves nothing: the comment may exist past
        # what was scanned, so the not-found answer must carry the
        # unknown-completeness marker instead of claiming absence --
        # and the walk's last quota measurement survives the failed
        # probe.
        full_page = [_ic(i, "x", "2026-03-26T10:00:00Z") for i in range(100)]
        pages = [(200, full_page, {"x-ratelimit-remaining": "42"})] * tools._MAX_PAGES + [
            (0, {"error": "request failed"}, {})
        ]
        with patch.object(handler, "http", side_effect=pages):
            result = tools.get_comment_thread({"repo": "org/repo", "pr_number": 42, "comment_id": 999})
            assert "error" in result
            assert result["truncated"] is True
            assert result["truncated_cause"] == "probe_failed"
            assert result["_rate_limit_remaining"] == 42

    def test_dangling_parent_past_failed_probe_is_flagged(self):
        # Same unknown on the re-rooting path: the parent may exist
        # past what was scanned, and the error must not report a
        # fetched reply's parent as absent over a listing whose end
        # was never seen.
        full_page = [_ic(1000 + i, "x", "2026-03-26T10:00:00Z") for i in range(100)]
        full_page[0] = dict(full_page[0], id=9999, in_reply_to_id=9998)
        pages = [(200, full_page, {"x-ratelimit-remaining": "42"})] * tools._MAX_PAGES + [
            (0, {"error": "request failed"}, {})
        ]
        with patch.object(handler, "http", side_effect=pages):
            result = tools.get_comment_thread({"repo": "org/repo", "pr_number": 42, "comment_id": 9999})
            assert "error" in result
            assert result["truncated"] is True
            assert result["truncated_cause"] == "probe_failed"
            assert result["_rate_limit_remaining"] == 42

    def test_error_status(self):
        with _mock_http(404, {"message": "Not Found"}):
            result = tools.get_comment_thread({"repo": "org/repo", "pr_number": 42, "comment_id": 10})
            assert "error" in result

    def test_max_results_clamped_at_bottom(self):
        with _mock_http(200, self._thread_fixture()):
            for bad in (0, -5):
                result = tools.get_comment_thread(
                    {"repo": "org/repo", "pr_number": 42, "comment_id": 10, "max_results": bad}
                )
                assert result["count"] == 1, bad
                assert result["replies"][0]["id"] == 12  # the newest reply

    def test_found_comment_under_cap_carries_the_cap_markers(self):
        # The thread was FOUND but the walk hit the cap: replies past
        # the walked window were never collected, and the success
        # path must say so -- silently dropping the markers here
        # would present a possibly-partial thread as complete.
        top = _ic(10, "top", "2026-03-25T10:00:00Z")
        reply = _ic(11, "reply", "2026-03-25T11:00:00Z", in_reply_to_id=10)
        full_page = [top, reply] + [_ic(50 + i, "x", "2026-03-25T12:00:00Z") for i in range(98)]
        pages = [(200, full_page, {})] * (tools._MAX_PAGES + 1)
        with patch.object(handler, "http", side_effect=pages) as mock_http:
            result = tools.get_comment_thread({"repo": "org/repo", "pr_number": 42, "comment_id": 10})
            assert mock_http.call_count == tools._MAX_PAGES + 1
            assert result["comment"]["id"] == 10
            assert result["truncated"] is True
            assert result["truncated_cause"] == "page_cap"
            assert result["scanned_count"] == 100 * (tools._MAX_PAGES + 1)

    def test_include_hunks_surfaces_clipped_hunks(self):
        comments = [
            _ic(10, "top", "2026-03-25T10:00:00Z", diff_hunk="@" * 4096),
            _ic(11, "reply", "2026-03-25T11:00:00Z", in_reply_to_id=10, diff_hunk="@@ ctx"),
        ]
        with _mock_http(200, comments):
            result = tools.get_comment_thread(
                {"repo": "org/repo", "pr_number": 42, "comment_id": 10, "include_hunks": True}
            )
            assert result["comment"]["diff_hunk"].endswith("clipped]")
            assert result["comment"]["diff_hunk_clipped"] is True
            assert result["replies"][0]["diff_hunk"] == "@@ ctx"
            assert "diff_hunk_clipped" not in result["replies"][0]

    def test_requested_comment_never_dropped_by_budget(self):
        # The one record the caller asked for survives the byte
        # budget even when it alone crosses it: clipped and flagged,
        # not dropped. A clipped comment eats the budget, so the
        # replies drop with the byte_budget marker rather than
        # crowding the comment out.
        import json as json_mod

        big_body = "\U0001f600" * 200_000  # ~2.4MB ascii-escaped
        comments = [_ic(10, big_body, "2026-03-25T10:00:00Z")]
        comments += [_ic(100 + i, "reply", f"2026-03-25T1{i}:00:00Z", in_reply_to_id=10) for i in range(3)]
        with _mock_http(200, comments):
            result = tools.get_comment_thread({"repo": "org/repo", "pr_number": 42, "comment_id": 10})
            assert result["comment"]["id"] == 10
            assert result["comment"]["body_clipped"] is True
            assert "[... " in result["comment"]["body"]
            assert result["truncated_cause"] == "byte_budget"
            wire = json_mod.dumps(result, separators=(",", ":"), ensure_ascii=True)
            assert len(wire.encode("utf-8")) < 512 * 1024

    def test_exhausted_budget_drops_all_replies_no_tombstone(self):
        # A huge top comment clips to fit and leaves ~no budget: the
        # replies must be DROPPED with dropped_count and the
        # byte_budget cause -- never emitted as bodies clipped to a
        # bare marker with no result-level truncation.
        comments = [_ic(10, "\U0001f600" * 200_000, "2026-03-25T10:00:00Z")]
        comments += [_ic(100 + i, "reply", f"2026-03-25T1{i}:00:00Z", in_reply_to_id=10) for i in range(3)]
        with _mock_http(200, comments):
            result = tools.get_comment_thread({"repo": "org/repo", "pr_number": 42, "comment_id": 10})
        assert result["comment"]["body_clipped"] is True  # the parent clips, stays
        assert result["count"] == 0
        assert result["dropped_count"] == 3
        assert result["truncated"] is True
        assert result["truncated_cause"] == "byte_budget"
        assert result["replies"] == []  # all dropped, none emitted

    def test_replies_dropped_by_budget_are_marked(self):
        # Replies past the budget drop oldest-first with the marker;
        # the top comment itself is small and rides whole.
        comments = [_ic(10, "top", "2026-03-25T10:00:00Z")]
        comments += [_ic(100 + i, "y" * 150_000, f"2026-03-25T1{i}:00:00Z", in_reply_to_id=10) for i in range(4)]
        with _mock_http(200, comments):
            result = tools.get_comment_thread({"repo": "org/repo", "pr_number": 42, "comment_id": 10})
            assert result["comment"]["body"] == "top"
            assert result["truncated"] is True
            assert result["truncated_cause"] == "byte_budget"
            assert result["count"] < 4
            assert result["replies"][0]["id"] == 103  # newest kept whole
            # And the whole result fits the budget plus the fixed
            # envelope -- the comment's size must come OFF the
            # replies' budget, not ride on top of it.
            import json as json_mod

            wire = len(json_mod.dumps(result, separators=(",", ":"), ensure_ascii=True).encode("utf-8"))
            assert wire <= tools._MAX_FETCH_RESULT_BYTES + 2048, wire


# --- github_get_pr_commits ---


class TestGetPrCommits:
    def test_basic(self):
        commits = [
            {
                "sha": "abc123def456",
                "commit": {"message": "Fix bug", "author": {"name": "Alice", "date": "2026-03-25T10:00:00Z"}},
                "author": {"login": "alice"},
            },
        ]
        with _mock_http(200, commits):
            result = tools.get_pr_commits({"repo": "org/repo", "pr_number": 42})
            assert result["count"] == 1
            assert result["commits"][0]["sha"] == "abc123def456"[:12]
            assert result["commits"][0]["author"] == "alice"

    def test_long_messages_clipped_with_flag(self):
        # Commit messages are unbounded input from untrusted repos;
        # they clip like every other listing field.
        commits = [
            {
                "sha": "a" * 40,
                "commit": {
                    "message": "x" * (tools._MAX_COMMENT_BODY_BYTES + 100),
                    "author": {"name": "Alice", "date": "2026-03-25T10:00:00Z"},
                },
                "author": {"login": "alice"},
            },
        ]
        with _mock_http(200, commits):
            result = tools.get_pr_commits({"repo": "org/repo", "pr_number": 42})
            message = result["commits"][0]["message"]
            assert message.startswith("x" * tools._MAX_COMMENT_BODY_BYTES)
            assert message.endswith("clipped]")
            assert result["commits"][0]["message_clipped"] is True


# --- github_search ---


class TestSearch:
    def test_basic(self):
        with _mock_cache_get(None), _mock_http(200, SEARCH_RESPONSE), _mock_cache_set():
            result = tools.search({"query": "is:issue is:open"})
            assert result["count"] == 2

    def test_empty_query(self):
        result = tools.search({"query": ""})
        assert "error" in result

    def test_pagination(self):
        with _mock_cache_get(None), _mock_http(200, SEARCH_RESPONSE) as mock_http, _mock_cache_set():
            tools.search({"query": "is:pr", "start_at": 50, "max_results": 25})
            query = mock_http.call_args[1].get("query") or mock_http.call_args[0][2]
            assert query["per_page"] == "25"
            assert query["page"] == "3"  # (50 // 25) + 1


# --- Rate limit ---


class TestHttpErrorDetail:
    def test_transport_error_detail_shapes(self):
        # HTTP errors say "message"; transport failures say "error"
        # -- a plain string or the proxy's error envelope. All three
        # shapes must reach the caller, not a bare "HTTP 0".
        assert tools._http_error(429, {"message": "rate limited"}) == {"error": "HTTP 429: rate limited"}
        assert tools._http_error(0, {"error": "connection refused"}) == {"error": "HTTP 0: connection refused"}
        envelope = tools._http_error(
            0, {"error": {"code": "domain_not_allowed", "message": "domain x.com not allowed"}}
        )
        assert envelope == {"error": "HTTP 0: domain x.com not allowed"}


class TestRateLimit:
    def test_warning_added(self):
        with _mock_cache_get(None), _mock_http(200, PR_RESPONSE, {"X-RateLimit-Remaining": "42"}), _mock_cache_set():
            result = tools.get_pr({"repo": "org/repo", "pr_number": 42})
            assert result["_rate_limit_remaining"] == 42

    def test_no_warning_when_high(self):
        with _mock_cache_get(None), _mock_http(200, PR_RESPONSE, {"X-RateLimit-Remaining": "4999"}), _mock_cache_set():
            result = tools.get_pr({"repo": "org/repo", "pr_number": 42})
            assert "_rate_limit_remaining" not in result

    def test_unparseable_value_is_logged_not_swallowed(self):
        # A value int() cannot read must not vanish silently: the
        # quota signal this plugin works hard to propagate would
        # die invisibly on a proxy contract change, exactly in the
        # low-quota case where it matters.
        with patch.object(handler, "log") as mock_log:
            with (
                _mock_cache_get(None),
                _mock_http(200, PR_RESPONSE, {"X-RateLimit-Remaining": "soon"}),
                _mock_cache_set(),
            ):
                result = tools.get_pr({"repo": "org/repo", "pr_number": 42})
            assert "_rate_limit_remaining" not in result
            assert mock_log.called
            assert "soon" in mock_log.call_args[0][0]


# --- github_get_file_contents ---


FILE_RESPONSE = {
    "name": "main.fmf",
    "path": "tests/main.fmf",
    "size": 42,
    "type": "file",
    "sha": "abc123",
    "content": base64.b64encode(b"summary: Test plan\n").decode(),
    "encoding": "base64",
    "html_url": "https://github.com/org/repo/blob/main/tests/main.fmf",
}

DIR_RESPONSE = [
    {"name": "file1.py", "type": "file", "path": "src/file1.py", "size": 100},
    {"name": "file2.py", "type": "file", "path": "src/file2.py", "size": 200},
]


class TestGetFileContents:
    def test_file_decoded(self):
        with _mock_cache_get(None), _mock_http(200, FILE_RESPONSE), _mock_cache_set():
            result = tools.get_file_contents({"repo": "org/repo", "path": "tests/main.fmf"})
        assert result["content"] == "summary: Test plan\n"
        assert result["name"] == "main.fmf"

    def test_directory(self):
        with _mock_cache_get(None), _mock_http(200, DIR_RESPONSE), _mock_cache_set():
            result = tools.get_file_contents({"repo": "org/repo", "path": "src"})
        assert result["type"] == "directory"
        assert result["count"] == 2

    def test_large_file_truncated(self):
        big_content = base64.b64encode(b"x" * 60000).decode()
        resp = {**FILE_RESPONSE, "content": big_content, "size": 60000}
        with _mock_cache_get(None), _mock_http(200, resp), _mock_cache_set():
            result = tools.get_file_contents({"repo": "org/repo", "path": "big.txt"})
        assert "TRUNCATED" in result["content"]

    def test_null_content(self):
        resp = {**FILE_RESPONSE, "content": None, "size": 2000000}
        with _mock_cache_get(None), _mock_http(200, resp), _mock_cache_set():
            result = tools.get_file_contents({"repo": "org/repo", "path": "huge.bin"})
        assert result["content_available"] is False

    def test_binary_content(self):
        binary = base64.b64encode(b"\x00\x01\x02binary").decode()
        resp = {**FILE_RESPONSE, "content": binary, "size": 10}
        with _mock_cache_get(None), _mock_http(200, resp), _mock_cache_set():
            result = tools.get_file_contents({"repo": "org/repo", "path": "data.bin"})
        assert result.get("binary") is True
        assert result["content_available"] is False

    def test_with_ref(self):
        with _mock_cache_get(None), _mock_http(200, FILE_RESPONSE) as mock, _mock_cache_set():
            tools.get_file_contents({"repo": "org/repo", "path": "f.txt", "ref": "feature-branch"})
        call_args = mock.call_args
        assert (
            call_args[1].get("query", {}).get("ref") == "feature-branch"
            or call_args[0][2].get("ref") == "feature-branch"
        )

    def test_missing_path(self):
        import pytest

        with pytest.raises(ValueError, match="path is required"):
            tools.get_file_contents({"repo": "org/repo"})

    def test_path_traversal_rejected(self):
        import pytest

        with pytest.raises(ValueError, match="path traversal"):
            tools.get_file_contents({"repo": "org/repo", "path": "../../etc/passwd"})

    def test_absolute_path_rejected(self):
        import pytest

        with pytest.raises(ValueError, match="absolute path"):
            tools.get_file_contents({"repo": "org/repo", "path": "/etc/passwd"})

    def test_invalid_repo(self):
        import pytest

        with pytest.raises(ValueError, match="invalid repo"):
            tools.get_file_contents({"repo": "bad", "path": "f.txt"})

    def test_http_error(self):
        with _mock_cache_get(None), _mock_http(404, {"message": "Not Found"}):
            result = tools.get_file_contents({"repo": "org/repo", "path": "missing.txt"})
        assert "error" in result

    def test_cache_hit(self):
        cached = {"type": "file", "content": "cached"}
        with _mock_cache_get(cached):
            result = tools.get_file_contents({"repo": "org/repo", "path": "f.txt"})
        assert result == cached


# --- github_search_code ---


class TestSearchCode:
    def test_basic_search(self):
        resp = {
            "total_count": 1,
            "items": [
                {
                    "name": "test.py",
                    "path": "src/test.py",
                    "sha": "a" * 40,
                    "html_url": "url",
                    "repository": {"full_name": "org/repo"},
                }
            ],
        }
        with _mock_cache_get(None), _mock_http(200, resp), _mock_cache_set():
            result = tools.search_code({"query": "def test_login"})
        assert result["total"] == 1
        assert result["items"][0]["repo"] == "org/repo"

    def test_empty_query(self):
        import pytest

        with pytest.raises(ValueError, match="query is required"):
            tools.search_code({"query": ""})

    def test_http_error(self):
        with _mock_cache_get(None), _mock_http(422, {"message": "Validation Failed"}):
            result = tools.search_code({"query": "x"})
        assert "error" in result


# --- github_search_repositories ---


class TestSearchRepositories:
    def test_basic_search(self):
        resp = {
            "total_count": 1,
            "items": [
                {
                    "full_name": "org/tests",
                    "description": "Test repo",
                    "html_url": "url",
                    "language": "Python",
                    "stargazers_count": 5,
                    "forks_count": 1,
                    "updated_at": "2026-01-01",
                    "default_branch": "main",
                    "archived": False,
                }
            ],
        }
        with _mock_cache_get(None), _mock_http(200, resp), _mock_cache_set():
            result = tools.search_repositories({"query": "clevis-tests"})
        assert result["items"][0]["full_name"] == "org/tests"
        assert result["items"][0]["stars"] == 5

    def test_empty_query(self):
        import pytest

        with pytest.raises(ValueError, match="query is required"):
            tools.search_repositories({"query": ""})


# --- github_list_pull_requests ---


class TestListPullRequests:
    def test_basic_list(self):
        resp = [
            {
                "number": 1,
                "title": "PR 1",
                "state": "open",
                "draft": False,
                "user": {"login": "alice"},
                "base": {"ref": "main"},
                "head": {"ref": "fix"},
                "labels": [],
                "created_at": "2026-01-01",
                "updated_at": "2026-01-02",
                "html_url": "url",
            }
        ]
        with _mock_cache_get(None), _mock_http(200, resp), _mock_cache_set():
            result = tools.list_pull_requests({"repo": "org/repo"})
        assert result["count"] == 1
        assert result["pull_requests"][0]["number"] == 1

    def test_state_filter(self):
        with _mock_cache_get(None), _mock_http(200, []) as mock, _mock_cache_set():
            tools.list_pull_requests({"repo": "org/repo", "state": "closed"})
        query = mock.call_args[1].get("query") or mock.call_args[0][2]
        assert query["state"] == "closed"

    def test_invalid_state(self):
        import pytest

        with pytest.raises(ValueError, match="invalid state"):
            tools.list_pull_requests({"repo": "org/repo", "state": "merged"})


# --- github_list_commits ---


class TestListCommits:
    def test_basic_list(self):
        resp = [
            {
                "sha": "a" * 40,
                "commit": {"message": "fix bug", "author": {"name": "Alice", "date": "2026-01-01"}},
                "author": {"login": "alice"},
                "html_url": "url",
            }
        ]
        with _mock_cache_get(None), _mock_http(200, resp), _mock_cache_set():
            result = tools.list_commits({"repo": "org/repo"})
        assert result["count"] == 1
        assert result["commits"][0]["sha"] == "a" * 12
        assert result["commits"][0]["author"] == "alice"
        assert "email" not in str(result)

    def test_with_sha(self):
        with _mock_cache_get(None), _mock_http(200, []) as mock, _mock_cache_set():
            tools.list_commits({"repo": "org/repo", "sha": "feature-branch"})
        query = mock.call_args[1].get("query") or mock.call_args[0][2]
        assert query["sha"] == "feature-branch"

    def test_fallback_to_commit_author_name(self):
        resp = [
            {
                "sha": "b" * 40,
                "commit": {"message": "msg", "author": {"name": "Bob", "date": "2026-01-01"}},
                "author": None,
                "html_url": "url",
            }
        ]
        with _mock_cache_get(None), _mock_http(200, resp), _mock_cache_set():
            result = tools.list_commits({"repo": "org/repo"})
        assert result["commits"][0]["author"] == "Bob"

    def test_long_messages_clipped_with_flag(self):
        # Same clip contract as github_get_pr_commits: commit
        # messages are unbounded input from untrusted repos.
        resp = [
            {
                "sha": "a" * 40,
                "commit": {
                    "message": "x" * (tools._MAX_COMMENT_BODY_BYTES + 100),
                    "author": {"name": "Alice", "date": "2026-01-01"},
                },
                "author": {"login": "alice"},
                "html_url": "url",
            }
        ]
        with _mock_cache_get(None), _mock_http(200, resp), _mock_cache_set():
            result = tools.list_commits({"repo": "org/repo"})
        message = result["commits"][0]["message"]
        assert message.startswith("x" * tools._MAX_COMMENT_BODY_BYTES)
        assert message.endswith("clipped]")
        assert result["commits"][0]["message_clipped"] is True


# --- plugin.yaml / handler parity ---


# AST-derived: a hand-maintained param map can drift silently (a
# handler param nobody adds to the map passes the test forever);
# deriving the expectation from the handlers' own params[...] and
# params.get(...) reads closes that hole on both sides -- an
# undeclared handler param and an unread yaml param both fail.


def _manifest_params():
    manifest_path = os.path.join(os.path.dirname(__file__), "..", "plugin.yaml")
    with open(manifest_path) as f:
        manifest = yaml.safe_load(f)
    return {t["name"]: t["params"] for t in manifest["tools"]}


def _param_reads(func):
    """Enumerate params[...] and params.get(...) reads of a handler.

    Merge policy: any .get read makes the key optional (default from
    the .get literal, if any); a Subscript-only read is required. A
    guarded params["x"] behind params.get("x") is not None therefore
    stays optional-no-default.
    """
    tree = ast.parse(inspect.getsource(func))
    optional = {}  # key -> literal default (None when .get has no fallback)
    required = set()
    for node in ast.walk(tree):
        if (
            isinstance(node, ast.Call)
            and isinstance(node.func, ast.Attribute)
            and node.func.attr == "get"
            and isinstance(node.func.value, ast.Name)
            and node.func.value.id == "params"
            and node.args
            and isinstance(node.args[0], ast.Constant)
        ):
            key = node.args[0].value
            if key not in optional:
                optional[key] = None
            if len(node.args) > 1 and isinstance(node.args[1], ast.Constant):
                optional[key] = node.args[1].value
        elif (
            isinstance(node, ast.Subscript)
            and isinstance(node.value, ast.Name)
            and node.value.id == "params"
            and isinstance(node.slice, ast.Constant)
        ):
            required.add(node.slice.value)
    return {key: {"optional": key in optional, "default": optional.get(key)} for key in optional.keys() | required}


class TestDocumentedConstants:
    def test_documented_values_hold(self):
        # plugin.yaml, context.md, and docstrings state these numbers
        # as the contract (the 1000-record walk cap, the 1500-byte
        # body clip, the 1KB hunk clip, the ~350KB fetch budget).
        # Tests that USE the constants as both fixture and
        # expectation cannot catch a silent change; these can. Uses
        # the module-level imports: function-level ones bind
        # whichever plugin shadowed them under a repo-wide run.
        assert tools._MAX_PAGES == 10  # the 1000-record cap
        assert tools._MAX_COMMENT_BODY_BYTES == 1500
        assert tools._MAX_DIFF_HUNK_BYTES == 1024
        assert tools._MAX_PATCH_BYTES == 10 * 1024
        assert tools._MAX_FETCH_RESULT_BYTES == 350 * 1024
        assert handler._MAX_RESULT_BYTES == 512 * 1024


class TestPluginYamlParity:
    HANDLERS = {
        "github_get_pr_reviews": tools.get_pr_reviews,
        "github_get_pr_review_comments": tools.get_pr_review_comments,
        "github_get_review_details": tools.get_review_details,
        "github_get_review": tools.get_review,
        "github_get_comment_thread": tools.get_comment_thread,
        "github_get_comments": tools.get_comments,
    }

    def test_declared_params_match_handler_reads(self):
        manifest = _manifest_params()
        for tool_name, func in self.HANDLERS.items():
            reads = _param_reads(func)
            declared = manifest[tool_name]
            assert set(declared) == set(reads), tool_name
            for param, info in reads.items():
                assert declared[param].get("required", False) == (not info["optional"]), (
                    f"{tool_name}.{param} required flag vs handler"
                )
                if info["optional"] and info["default"] is not None:
                    assert declared[param].get("default") == info["default"], (
                        f"{tool_name}.{param} declared default does not match handler"
                    )
                elif info["optional"] and info["default"] is None:
                    # The core never applies plugin.yaml defaults --
                    # it validates against the schema only -- so a
                    # declared default with no handler fallback is
                    # dead configuration that lies to the caller.
                    assert "default" not in declared[param], (
                        f"{tool_name}.{param} declares a default but the handler "
                        "supplies no fallback; the core never applies yaml defaults"
                    )

    def test_every_manifest_tool_dispatches(self, monkeypatch):
        # A typo in the TOOLS map (or in a plugin.yaml tool name)
        # passes the whole suite while every runtime call errors
        # Unknown tool -- tests call handlers directly and never
        # cross the dispatch seam. Go through the SAME merge main()
        # uses so the merge itself is under test, not just the two
        # name sets. merged_tools() imports by bare name, which under
        # a repo-wide run resolves to whichever plugin was collected
        # last -- bind this plugin's modules first, the same
        # evict-and-rebind the root conftest does at collection time.
        monkeypatch.setitem(sys.modules, "tools", tools)
        monkeypatch.setitem(sys.modules, "tools_write", tools_write)
        manifest = _manifest_params()
        dispatchable = set(handler.merged_tools())
        declared = set(manifest)
        assert declared == dispatchable, f"manifest/dispatch mismatch: {declared ^ dispatchable}"
