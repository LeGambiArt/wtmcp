"""Unit tests for GitHub plugin tools."""

import ast
import base64
import inspect
import json
import os
from unittest.mock import patch

import handler
import tools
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
        with _mock_http(200, files):
            result = tools.get_pr_files({"repo": "org/repo", "pr_number": 42})
            assert result["count"] == 1
            assert result["files"][0]["filename"] == "main.go"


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


class TestRateLimit:
    def test_warning_added(self):
        with _mock_cache_get(None), _mock_http(200, PR_RESPONSE, {"X-RateLimit-Remaining": "42"}), _mock_cache_set():
            result = tools.get_pr({"repo": "org/repo", "pr_number": 42})
            assert result["_rate_limit_remaining"] == 42

    def test_no_warning_when_high(self):
        with _mock_cache_get(None), _mock_http(200, PR_RESPONSE, {"X-RateLimit-Remaining": "4999"}), _mock_cache_set():
            result = tools.get_pr({"repo": "org/repo", "pr_number": 42})
            assert "_rate_limit_remaining" not in result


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


class TestPluginYamlParity:
    HANDLERS = {
        "github_get_pr_reviews": tools.get_pr_reviews,
        "github_get_pr_review_comments": tools.get_pr_review_comments,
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
