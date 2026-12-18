"""Unit tests for tools_write.py — mock HTTP protocol calls."""

from unittest.mock import patch

import handler
import pytest
import tools_write


@pytest.fixture(autouse=True)
def _mock_invalidate():
    """Mock invalidate_cache for all tests — it uses protocol I/O."""
    with patch.object(handler, "invalidate_cache") as mock:
        yield mock


def _mock_http(status, body):
    return patch.object(handler, "http", return_value=(status, body, {}))


# --- jira_create_issue ---


class TestCreateIssue:
    def test_dry_run(self):
        result = tools_write.create_issue(
            {
                "project": "PROJ",
                "issue_type": "Bug",
                "summary": "Test bug",
                "dry_run": True,
            }
        )
        assert result["dry_run"] is True
        assert result["fields"]["project"] == {"key": "PROJ"}
        assert result["fields"]["issuetype"] == {"name": "Bug"}

    def test_dry_run_with_all_fields(self):
        result = tools_write.create_issue(
            {
                "project": "PROJ",
                "issue_type": "Story",
                "summary": "Test",
                "description": "Desc",
                "assignee": "jdoe",
                "priority": "High",
                "labels": ["bug", "urgent"],
                "components": ["Web", "API"],
                "dry_run": True,
            }
        )
        assert result["fields"]["labels"] == ["bug", "urgent"]
        assert result["fields"]["components"] == [{"name": "Web"}, {"name": "API"}]
        assert result["fields"]["priority"] == {"name": "High"}

    def test_create_success(self):
        resp = {"key": "PROJ-123", "id": "10001", "self": "https://jira/issue/10001"}
        with _mock_http(201, resp):
            result = tools_write.create_issue(
                {
                    "project": "PROJ",
                    "issue_type": "Bug",
                    "summary": "Test",
                    "dry_run": False,
                }
            )
            assert result["key"] == "PROJ-123"

    def test_create_error(self):
        with _mock_http(400, {"errors": {"summary": "required"}}):
            result = tools_write.create_issue(
                {
                    "project": "PROJ",
                    "issue_type": "Bug",
                    "summary": "",
                    "dry_run": False,
                }
            )
            assert "error" in result
            assert result["status"] == 400

    def test_parent_dry_run(self):
        result = tools_write.create_issue(
            {
                "project": "PROJ",
                "issue_type": "Sub-task",
                "summary": "Child issue",
                "parent": "PROJ-100",
                "dry_run": True,
            }
        )
        assert result["fields"]["parent"] == {"key": "PROJ-100"}

    def test_parent_create_success(self):
        resp = {"key": "PROJ-124", "id": "10002", "self": "https://jira/issue/10002"}
        with _mock_http(201, resp) as mock_http:
            result = tools_write.create_issue(
                {
                    "project": "PROJ",
                    "issue_type": "Sub-task",
                    "summary": "Child",
                    "parent": "PROJ-100",
                    "dry_run": False,
                }
            )
            assert result["key"] == "PROJ-124"
            call_body = mock_http.call_args[1].get("body") or mock_http.call_args[0][3]
            assert call_body["fields"]["parent"] == {"key": "PROJ-100"}

    def test_parent_empty_string_ignored(self):
        result = tools_write.create_issue(
            {
                "project": "PROJ",
                "issue_type": "Task",
                "summary": "Test",
                "parent": "",
                "dry_run": True,
            }
        )
        assert "parent" not in result["fields"]

    def test_parent_whitespace_only_raises(self):
        with pytest.raises(ValueError):
            tools_write.create_issue(
                {
                    "project": "PROJ",
                    "issue_type": "Sub-task",
                    "summary": "Child",
                    "parent": "  ",
                    "dry_run": True,
                }
            )

    def test_parent_invalid_key_raises(self):
        with pytest.raises(ValueError):
            tools_write.create_issue(
                {
                    "project": "PROJ",
                    "issue_type": "Sub-task",
                    "summary": "Child",
                    "parent": "invalid",
                    "dry_run": True,
                }
            )

    def test_parent_case_normalization(self):
        result = tools_write.create_issue(
            {
                "project": "PROJ",
                "issue_type": "Sub-task",
                "summary": "Child",
                "parent": "proj-100",
                "dry_run": True,
            }
        )
        assert result["fields"]["parent"] == {"key": "PROJ-100"}

    def test_cloud_description_uses_adf(self):
        with patch.object(handler, "is_cloud", True):
            result = tools_write.create_issue(
                {
                    "project": "PROJ",
                    "issue_type": "Bug",
                    "summary": "Test",
                    "description": "Hello",
                    "dry_run": True,
                }
            )
            desc = result["fields"]["description"]
            assert desc["type"] == "doc"
            assert desc["version"] == 1


# --- jira_add_comment / jira_edit_comment ---


class TestComments:
    def test_add_comment_dry_run(self):
        result = tools_write.add_comment({"issue_key": "PROJ-1", "comment": "Nice work!", "dry_run": True})
        assert result["dry_run"] is True
        assert result["comment_preview"] == "Nice work!"
        assert result["internal"] is False

    def test_add_internal_comment_dry_run(self):
        with patch.object(handler, "http") as mock_http:
            result = tools_write.add_comment({"issue_key": "PROJ-1", "comment": "Internal note", "internal": True})
        assert result["internal"] is True
        mock_http.assert_not_called()

    def test_add_comment_success(self):
        with _mock_http(201, {"id": "100"}):
            result = tools_write.add_comment({"issue_key": "PROJ-1", "comment": "Done", "dry_run": False})
            assert result["success"] is True
            assert result["id"] == "100"
            assert result["internal"] is False

    @pytest.mark.parametrize("cloud", [False, True])
    def test_add_internal_comment_uses_service_management_api(self, cloud):
        with patch.object(handler, "is_cloud", cloud), _mock_http(201, {"id": "101", "public": False}) as mock_http:
            result = tools_write.add_comment(
                {"issue_key": "PROJ-1", "comment": "Internal note", "internal": True, "dry_run": False}
            )
        mock_http.assert_called_once_with(
            "POST", "/rest/servicedeskapi/request/PROJ-1/comment", body={"body": "Internal note", "public": False}
        )
        assert result == {"success": True, "id": "101", "issue_key": "PROJ-1", "internal": True}

    def test_add_internal_comment_never_falls_back_to_public_on_error(self):
        with _mock_http(404, {"errorMessages": ["Customer request not found"]}) as mock_http:
            result = tools_write.add_comment(
                {"issue_key": "PROJ-1", "comment": "Internal note", "internal": True, "dry_run": False}
            )
        mock_http.assert_called_once()
        assert result["error"] == "HTTP 404"

    @pytest.mark.parametrize("body", [{"id": "101", "public": True}, {"id": "101"}, "unexpected response"])
    def test_add_internal_comment_requires_private_confirmation(self, body):
        with _mock_http(201, body):
            result = tools_write.add_comment(
                {"issue_key": "PROJ-1", "comment": "Internal note", "internal": True, "dry_run": False}
            )
        assert "did not confirm" in result["error"]
        expected_id = body.get("id") if isinstance(body, dict) else None
        assert result["id"] == expected_id

    def test_edit_comment_dry_run(self):
        result = tools_write.edit_comment(
            {
                "issue_key": "PROJ-1",
                "comment_id": "100",
                "comment": "Updated",
                "dry_run": True,
            }
        )
        assert result["dry_run"] is True
        assert result["comment_id"] == "100"

    def test_edit_comment_invalid_id(self):
        import pytest

        with pytest.raises(ValueError, match="Invalid comment_id"):
            tools_write.edit_comment({"issue_key": "PROJ-1", "comment_id": "abc", "comment": "X"})


# --- jira_transition_issue ---


class TestTransitionIssue:
    def test_dry_run(self):
        result = tools_write.transition_issue({"issue_key": "PROJ-1", "transition_id": 5, "dry_run": True})
        assert result["dry_run"] is True
        assert result["transition_id"] == 5

    def test_dry_run_with_resolution(self):
        result = tools_write.transition_issue(
            {
                "issue_key": "PROJ-1",
                "transition_id": 5,
                "resolution": "Done",
                "dry_run": True,
            }
        )
        assert result["resolution"] == "Done"

    def test_transition_success(self):
        with _mock_http(204, {}):
            result = tools_write.transition_issue({"issue_key": "PROJ-1", "transition_id": 5, "dry_run": False})
            assert result["success"] is True


# --- jira_assign_issue ---


class TestAssignIssue:
    def test_dry_run(self):
        result = tools_write.assign_issue({"issue_key": "PROJ-1", "assignee": "jdoe", "dry_run": True})
        assert result["dry_run"] is True
        assert result["assignee"] == "jdoe"

    def test_assign_cloud(self):
        with patch.object(handler, "is_cloud", True), _mock_http(204, {}) as mock_http:
            tools_write.assign_issue({"issue_key": "PROJ-1", "assignee": "abc123", "dry_run": False})
            call_body = mock_http.call_args[1].get("body") or mock_http.call_args[0][3]
            assert call_body == {"accountId": "abc123"}

    def test_assign_server(self):
        with patch.object(handler, "is_cloud", False), _mock_http(204, {}) as mock_http:
            tools_write.assign_issue({"issue_key": "PROJ-1", "assignee": "jdoe", "dry_run": False})
            call_body = mock_http.call_args[1].get("body") or mock_http.call_args[0][3]
            assert call_body == {"name": "jdoe"}


# --- jira_set_priority ---


class TestSetPriority:
    def test_dry_run(self):
        result = tools_write.set_priority({"issue_key": "PROJ-1", "priority": "High", "dry_run": True})
        assert result["dry_run"] is True
        assert result["priority"] == "High"

    def test_success(self):
        with _mock_http(204, {}):
            result = tools_write.set_priority({"issue_key": "PROJ-1", "priority": "High", "dry_run": False})
            assert result["success"] is True


# --- jira_set_labels / add_labels / remove_labels ---


class TestLabels:
    def test_set_labels_dry_run(self):
        result = tools_write.set_labels({"issue_key": "PROJ-1", "labels": ["a", "b"], "dry_run": True})
        assert result["labels"] == ["a", "b"]

    def test_add_labels_dry_run(self):
        result = tools_write.add_labels({"issue_key": "PROJ-1", "labels": ["new"], "dry_run": True})
        assert result["labels_to_add"] == ["new"]

    def test_add_labels_uses_update_operation(self):
        with _mock_http(204, {}) as mock_http:
            tools_write.add_labels({"issue_key": "PROJ-1", "labels": ["a", "b"], "dry_run": False})
            call_body = mock_http.call_args[1].get("body") or mock_http.call_args[0][3]
            assert call_body == {"update": {"labels": [{"add": "a"}, {"add": "b"}]}}

    def test_remove_labels_uses_update_operation(self):
        with _mock_http(204, {}) as mock_http:
            tools_write.remove_labels({"issue_key": "PROJ-1", "labels": ["old"], "dry_run": False})
            call_body = mock_http.call_args[1].get("body") or mock_http.call_args[0][3]
            assert call_body == {"update": {"labels": [{"remove": "old"}]}}


# --- jira_set_text_field ---


class TestSetTextField:
    def test_dry_run(self):
        result = tools_write.set_text_field(
            {
                "issue_key": "PROJ-1",
                "field_name": "summary",
                "value": "New title",
                "dry_run": True,
            }
        )
        assert result["value_preview"] == "New title"

    def test_cloud_description_uses_adf(self):
        with patch.object(handler, "is_cloud", True), _mock_http(204, {}) as mock_http:
            tools_write.set_text_field(
                {
                    "issue_key": "PROJ-1",
                    "field_name": "description",
                    "value": "Hello",
                    "dry_run": False,
                }
            )
            call_body = mock_http.call_args[1].get("body") or mock_http.call_args[0][3]
            assert call_body["fields"]["description"]["type"] == "doc"

    def test_fixversions_string_to_name_array(self):
        with _mock_http(204, {}) as mock_http:
            tools_write.set_text_field(
                {"issue_key": "PROJ-1", "field_name": "fixVersions", "value": "Acme v2.7", "dry_run": False}
            )
            call_body = mock_http.call_args[1].get("body") or mock_http.call_args[0][3]
            assert call_body["fields"]["fixVersions"] == [{"name": "Acme v2.7"}]

    def test_versions_string_to_name_array(self):
        with _mock_http(204, {}) as mock_http:
            tools_write.set_text_field(
                {"issue_key": "PROJ-1", "field_name": "versions", "value": "Acme v2.7", "dry_run": False}
            )
            call_body = mock_http.call_args[1].get("body") or mock_http.call_args[0][3]
            assert call_body["fields"]["versions"] == [{"name": "Acme v2.7"}]

    def test_fixversions_empty_string_sends_empty_list(self):
        with _mock_http(204, {}) as mock_http:
            tools_write.set_text_field(
                {"issue_key": "PROJ-1", "field_name": "fixVersions", "value": "", "dry_run": False}
            )
            call_body = mock_http.call_args[1].get("body") or mock_http.call_args[0][3]
            assert call_body["fields"]["fixVersions"] == []

    def test_fixversions_list_passthrough(self):
        with _mock_http(204, {}) as mock_http:
            tools_write.set_text_field(
                {"issue_key": "PROJ-1", "field_name": "fixVersions", "value": [{"name": "Acme v2.7"}], "dry_run": False}
            )
            call_body = mock_http.call_args[1].get("body") or mock_http.call_args[0][3]
            assert call_body["fields"]["fixVersions"] == [{"name": "Acme v2.7"}]

    def test_fixversions_dry_run_shows_converted(self):
        result = tools_write.set_text_field(
            {"issue_key": "PROJ-1", "field_name": "fixVersions", "value": "Acme v2.7", "dry_run": True}
        )
        assert "name" in result["value_preview"]

    def test_affectsversions_string_to_name_array(self):
        with _mock_http(204, {}) as mock_http:
            tools_write.set_text_field(
                {"issue_key": "PROJ-1", "field_name": "affectsVersions", "value": "1.0", "dry_run": False}
            )
            call_body = mock_http.call_args[1].get("body") or mock_http.call_args[0][3]
            assert call_body["fields"]["affectsVersions"] == [{"name": "1.0"}]

    def test_fixversions_list_of_strings_normalized(self):
        with _mock_http(204, {}) as mock_http:
            tools_write.set_text_field(
                {"issue_key": "PROJ-1", "field_name": "fixVersions", "value": ["v1", "v2"], "dry_run": False}
            )
            call_body = mock_http.call_args[1].get("body") or mock_http.call_args[0][3]
            assert call_body["fields"]["fixVersions"] == [{"name": "v1"}, {"name": "v2"}]

    def test_components_string_normalized(self):
        with _mock_http(204, {}) as mock_http:
            tools_write.set_text_field(
                {"issue_key": "PROJ-1", "field_name": "components", "value": "Web", "dry_run": False}
            )
            call_body = mock_http.call_args[1].get("body") or mock_http.call_args[0][3]
            assert call_body["fields"]["components"] == [{"name": "Web"}]

    def test_components_empty_string_sends_empty_list(self):
        with _mock_http(204, {}) as mock_http:
            tools_write.set_text_field(
                {"issue_key": "PROJ-1", "field_name": "components", "value": "", "dry_run": False}
            )
            call_body = mock_http.call_args[1].get("body") or mock_http.call_args[0][3]
            assert call_body["fields"]["components"] == []

    def test_plain_string_field_unchanged(self):
        with _mock_http(204, {}) as mock_http:
            tools_write.set_text_field(
                {"issue_key": "PROJ-1", "field_name": "summary", "value": "New title", "dry_run": False}
            )
            call_body = mock_http.call_args[1].get("body") or mock_http.call_args[0][3]
            assert call_body["fields"]["summary"] == "New title"


# --- jira_set_custom_field ---


class TestSetCustomField:
    def test_dry_run(self):
        result = tools_write.set_custom_field(
            {
                "issue_key": "PROJ-1",
                "field_id": "customfield_123",
                "value": "hello",
                "dry_run": True,
            }
        )
        assert result["dry_run"] is True
        assert result["field_id"] == "customfield_123"

    def test_auto_number(self):
        result = tools_write.set_custom_field(
            {
                "issue_key": "PROJ-1",
                "field_id": "customfield_10001",
                "value": 42,
                "dry_run": True,
            }
        )
        assert result["field_type"] == "number"

    def test_select_type(self):
        responses = [
            (204, {}, {}),  # PUT
            (200, {"fields": {"customfield_10001": {"value": "Option A"}}}, {}),  # GET verify
        ]
        with patch.object(handler, "http", side_effect=responses) as mock_http:
            tools_write.set_custom_field(
                {
                    "issue_key": "PROJ-1",
                    "field_id": "customfield_10001",
                    "value": "Option A",
                    "field_type": "select",
                    "dry_run": False,
                }
            )
            # First call is the PUT
            put_body = mock_http.call_args_list[0][1].get("body") or mock_http.call_args_list[0][0][3]
            assert put_body["fields"]["customfield_10001"] == {"value": "Option A"}

    def test_version_type(self):
        responses = [
            (204, {}, {}),
            (200, {"fields": {"customfield_10002": [{"name": "rhel-10.2"}]}}, {}),
        ]
        with patch.object(handler, "http", side_effect=responses) as mock_http:
            result = tools_write.set_custom_field(
                {
                    "issue_key": "PROJ-1",
                    "field_id": "customfield_10002",
                    "value": "rhel-10.2",
                    "field_type": "version",
                    "dry_run": False,
                }
            )
            put_body = mock_http.call_args_list[0][1].get("body") or mock_http.call_args_list[0][0][3]
            assert put_body["fields"]["customfield_10002"] == [{"name": "rhel-10.2"}]
            assert result["success"] is True

    def test_version_type_multiple(self):
        responses = [
            (204, {}, {}),
            (200, {"fields": {"customfield_10003": [{"name": "9.8"}, {"name": "10.2"}]}}, {}),
        ]
        with patch.object(handler, "http", side_effect=responses) as mock_http:
            tools_write.set_custom_field(
                {
                    "issue_key": "PROJ-1",
                    "field_id": "customfield_10003",
                    "value": ["9.8", "10.2"],
                    "field_type": "version",
                    "dry_run": False,
                }
            )
            put_body = mock_http.call_args_list[0][1].get("body") or mock_http.call_args_list[0][0][3]
            assert put_body["fields"]["customfield_10003"] == [{"name": "9.8"}, {"name": "10.2"}]

    def test_multi_user_type(self):
        responses = [
            (204, {}, {}),  # PUT
            (200, {"fields": {"customfield_10317": [{"accountId": "70121:abc"}]}}, {}),  # GET verify
        ]
        with patch.object(handler, "is_cloud", True), patch.object(handler, "http", side_effect=responses) as mock_http:
            result = tools_write.set_custom_field(
                {
                    "issue_key": "PROJ-1",
                    "field_id": "customfield_10317",
                    "value": "70121:abc",
                    "field_type": "multi-user",
                    "dry_run": False,
                }
            )
            put_body = mock_http.call_args_list[0][1].get("body") or mock_http.call_args_list[0][0][3]
            assert put_body["fields"]["customfield_10317"] == [{"accountId": "70121:abc"}]
            assert result["success"] is True

    def test_multi_user_type_multiple(self):
        responses = [
            (204, {}, {}),
            (
                200,
                {"fields": {"customfield_10317": [{"accountId": "70121:abc"}, {"accountId": "70121:def"}]}},
                {},
            ),
        ]
        with patch.object(handler, "is_cloud", True), patch.object(handler, "http", side_effect=responses) as mock_http:
            tools_write.set_custom_field(
                {
                    "issue_key": "PROJ-1",
                    "field_id": "customfield_10317",
                    "value": "70121:abc, 70121:def",
                    "field_type": "multi-user",
                    "dry_run": False,
                }
            )
            put_body = mock_http.call_args_list[0][1].get("body") or mock_http.call_args_list[0][0][3]
            assert put_body["fields"]["customfield_10317"] == [
                {"accountId": "70121:abc"},
                {"accountId": "70121:def"},
            ]

    def test_verify_warns_on_unchanged(self):
        responses = [
            (204, {}, {}),  # PUT succeeds
            (200, {"fields": {"customfield_10001": None}}, {}),  # GET shows field unchanged
        ]
        with patch.object(handler, "http", side_effect=responses):
            result = tools_write.set_custom_field(
                {
                    "issue_key": "PROJ-1",
                    "field_id": "customfield_10001",
                    "value": "bad-value",
                    "field_type": "multi-select",
                    "dry_run": False,
                }
            )
            assert "warning" in result

    def test_rejects_builtin_field(self):
        import pytest

        with pytest.raises(ValueError, match="must start with 'customfield_'"):
            tools_write.set_custom_field(
                {
                    "issue_key": "PROJ-1",
                    "field_id": "summary",
                    "value": "overwritten",
                }
            )


# --- create_issue custom_fields validation ---


class TestCreateIssueCustomFields:
    def test_dry_run(self):
        result = tools_write.create_issue(
            {
                "project": "PROJ",
                "issue_type": "Task",
                "summary": "Test",
                "custom_fields": [
                    {"field_id": "customfield_10001", "value": "hello"},
                    {"field_id": "customfield_10002", "value": 42, "field_type": "number"},
                ],
                "dry_run": True,
            }
        )
        assert result["fields"]["customfield_10001"] == "hello"
        assert result["fields"]["customfield_10002"] == 42.0

    def test_missing_field_id(self):
        import pytest

        with pytest.raises(ValueError, match="missing required key 'field_id'"):
            tools_write.create_issue(
                {
                    "project": "PROJ",
                    "issue_type": "Task",
                    "summary": "Test",
                    "custom_fields": [{"value": "hello"}],
                    "dry_run": True,
                }
            )

    def test_missing_value(self):
        import pytest

        with pytest.raises(ValueError, match="missing required key 'value'"):
            tools_write.create_issue(
                {
                    "project": "PROJ",
                    "issue_type": "Task",
                    "summary": "Test",
                    "custom_fields": [{"field_id": "customfield_10001"}],
                    "dry_run": True,
                }
            )

    def test_not_a_dict(self):
        import pytest

        with pytest.raises(ValueError, match="expected an object"):
            tools_write.create_issue(
                {
                    "project": "PROJ",
                    "issue_type": "Task",
                    "summary": "Test",
                    "custom_fields": ["not a dict"],
                    "dry_run": True,
                }
            )

    def test_invalid_prefix(self):
        import pytest

        with pytest.raises(ValueError, match="must start with 'customfield_'"):
            tools_write.create_issue(
                {
                    "project": "PROJ",
                    "issue_type": "Task",
                    "summary": "Test",
                    "custom_fields": [{"field_id": "summary", "value": "bad"}],
                    "dry_run": True,
                }
            )

    def test_select_type(self):
        result = tools_write.create_issue(
            {
                "project": "PROJ",
                "issue_type": "Task",
                "summary": "Test",
                "custom_fields": [
                    {"field_id": "customfield_10001", "value": "Option A", "field_type": "select"},
                ],
                "dry_run": True,
            }
        )
        assert result["fields"]["customfield_10001"] == {"value": "Option A"}

    def test_empty_list(self):
        result = tools_write.create_issue(
            {
                "project": "PROJ",
                "issue_type": "Task",
                "summary": "Test",
                "custom_fields": [],
                "dry_run": True,
            }
        )
        assert "customfield_" not in str(result["fields"])


# --- jira_set_story_points ---


class TestSetStoryPoints:
    def test_dry_run(self):
        result = tools_write.set_story_points({"issue_key": "PROJ-1", "points": 5, "dry_run": True})
        assert result["story_points"] == 5


# --- jira_set_components ---


class TestSetComponents:
    def test_dry_run(self):
        result = tools_write.set_components({"issue_key": "PROJ-1", "components": ["Web"], "dry_run": True})
        assert result["components"] == [{"name": "Web"}]

    def test_success(self):
        with _mock_http(204, {}):
            result = tools_write.set_components({"issue_key": "PROJ-1", "components": ["Web"], "dry_run": False})
            assert result["success"] is True


# --- jira_add_issue_link / jira_delete_issue_link ---


class TestIssueLinks:
    def test_add_link_dry_run(self):
        result = tools_write.add_issue_link(
            {
                "link_type": "Blocks",
                "inward_issue_key": "PROJ-1",
                "outward_issue_key": "PROJ-2",
                "dry_run": True,
            }
        )
        assert result["payload"]["type"] == {"name": "Blocks"}

    def test_delete_link_dry_run(self):
        result = tools_write.delete_issue_link({"link_id": "12345"})
        assert result["dry_run"] is True
        assert result["link_id"] == "12345"

    def test_delete_link_success(self):
        with _mock_http(204, {}):
            result = tools_write.delete_issue_link({"link_id": "12345", "dry_run": False})
            assert result["success"] is True


# --- jira_issue_worklog ---


class TestIssueWorklog:
    def test_dry_run(self):
        result = tools_write.issue_worklog(
            {
                "issue_key": "PROJ-1",
                "time_spent": "2h 30m",
                "dry_run": True,
            }
        )
        assert result["time_spent"] == "2h 30m"

    def test_success(self):
        with _mock_http(201, {"id": "w1"}):
            result = tools_write.issue_worklog({"issue_key": "PROJ-1", "time_spent": "1h", "dry_run": False})
            assert result["success"] is True

    def test_worklog_comment_uses_adf_on_cloud(self):
        """Cloud mode: worklog comment is converted to ADF."""
        with patch.object(handler, "is_cloud", True), _mock_http(201, {"id": "w1"}) as mock_http:
            tools_write.issue_worklog(
                {
                    "issue_key": "PROJ-1",
                    "time_spent": "2h",
                    "comment": "Fixed the bug",
                    "dry_run": False,
                }
            )
            call_body = mock_http.call_args[1].get("body") or mock_http.call_args[0][3]
            # Verify comment is ADF
            assert call_body["comment"]["type"] == "doc"
            assert call_body["comment"]["version"] == 1

    def test_worklog_comment_plain_text_on_server(self):
        """Server mode: worklog comment is plain text."""
        with patch.object(handler, "is_cloud", False), _mock_http(201, {"id": "w1"}) as mock_http:
            tools_write.issue_worklog(
                {
                    "issue_key": "PROJ-1",
                    "time_spent": "2h",
                    "comment": "Fixed the bug",
                    "dry_run": False,
                }
            )
            call_body = mock_http.call_args[1].get("body") or mock_http.call_args[0][3]
            # Verify comment is plain string
            assert call_body["comment"] == "Fixed the bug"


# --- jira_add_issues_to_sprint / jira_add_issues_to_backlog ---


class TestSprintOps:
    def test_add_to_sprint_dry_run(self):
        result = tools_write.add_issues_to_sprint(
            {
                "sprint_id": 42,
                "issue_keys": "PROJ-1,PROJ-2",
                "dry_run": True,
            }
        )
        assert result["sprint_id"] == 42
        assert result["issue_keys"] == ["PROJ-1", "PROJ-2"]

    def test_add_to_backlog_dry_run(self):
        result = tools_write.add_issues_to_backlog({"issue_keys": "PROJ-1,PROJ-2", "dry_run": True})
        assert result["issue_keys"] == ["PROJ-1", "PROJ-2"]

    def test_add_to_sprint_success(self):
        with _mock_http(204, {}):
            result = tools_write.add_issues_to_sprint(
                {
                    "sprint_id": 42,
                    "issue_keys": "PROJ-1",
                    "dry_run": False,
                }
            )
            assert result["success"] is True


# --- jira_set_parent / jira_clear_parent ---


class TestSetParent:
    def test_dry_run(self):
        result = tools_write.set_parent(
            {
                "parent_key": "PROJ-100",
                "issue_keys": "PROJ-101,PROJ-102",
                "dry_run": True,
            }
        )
        assert result["dry_run"] is True
        assert result["parent_key"] == "PROJ-100"
        assert result["issue_keys"] == ["PROJ-101", "PROJ-102"]

    def test_dry_run_list_input(self):
        result = tools_write.set_parent(
            {
                "parent_key": "PROJ-100",
                "issue_keys": ["PROJ-101"],
                "dry_run": True,
            }
        )
        assert result["issue_keys"] == ["PROJ-101"]

    def test_empty_issue_keys_raises(self):
        import pytest

        with pytest.raises(ValueError, match="at least one issue key"):
            tools_write.set_parent({"parent_key": "PROJ-100", "issue_keys": [], "dry_run": True})

    def test_success_via_rest_api(self):
        with _mock_http(204, {}) as mock_http:
            result = tools_write.set_parent(
                {
                    "parent_key": "PROJ-100",
                    "issue_keys": "PROJ-101",
                    "dry_run": False,
                }
            )
            assert result["success"] is True
            assert result["parent_key"] == "PROJ-100"
            call_args = mock_http.call_args
            assert "/rest/api/2/issue/PROJ-101" in call_args[0][1]
            call_body = call_args[1].get("body") or call_args[0][2]
            assert call_body == {"fields": {"parent": {"key": "PROJ-100"}}}

    def test_fallback_to_agile_api(self):
        responses = [
            (400, {"errors": {"parent": "not on screen"}}, {}),
            (204, {}, {}),
        ]
        with patch.object(handler, "http", side_effect=responses) as mock_http:
            result = tools_write.set_parent(
                {
                    "parent_key": "PROJ-100",
                    "issue_keys": "PROJ-101",
                    "dry_run": False,
                }
            )
            assert result["success"] is True
            agile_call = mock_http.call_args_list[1]
            assert "/rest/agile/1.0/epic/PROJ-100/issue" in agile_call[0][1]

    def test_multiple_issues_partial_fallback(self):
        responses = [
            (204, {}, {}),
            (400, {"errors": {"parent": "not on screen"}}, {}),
            (204, {}, {}),
        ]
        with patch.object(handler, "http", side_effect=responses) as mock_http:
            result = tools_write.set_parent(
                {
                    "parent_key": "PROJ-100",
                    "issue_keys": "PROJ-101,PROJ-102",
                    "dry_run": False,
                }
            )
            assert result["success"] is True
            assert mock_http.call_count == 3
            agile_call = mock_http.call_args_list[2]
            agile_body = agile_call[1].get("body") or agile_call[0][2]
            assert agile_body == {"issues": ["PROJ-102"]}

    def test_agile_fallback_error(self):
        responses = [
            (400, {}, {}),
            (500, {"errorMessages": ["Server error"]}, {}),
        ]
        with patch.object(handler, "http", side_effect=responses):
            result = tools_write.set_parent(
                {
                    "parent_key": "PROJ-100",
                    "issue_keys": "PROJ-101",
                    "dry_run": False,
                }
            )
            assert "error" in result


class TestClearParent:
    def test_dry_run(self):
        result = tools_write.clear_parent(
            {
                "issue_keys": "PROJ-101,PROJ-102",
                "dry_run": True,
            }
        )
        assert result["dry_run"] is True
        assert result["issue_keys"] == ["PROJ-101", "PROJ-102"]

    def test_empty_issue_keys_raises(self):
        import pytest

        with pytest.raises(ValueError, match="at least one issue key"):
            tools_write.clear_parent({"issue_keys": [], "dry_run": True})

    def test_success_via_rest_api(self):
        with _mock_http(204, {}) as mock_http:
            result = tools_write.clear_parent(
                {
                    "issue_keys": "PROJ-101",
                    "dry_run": False,
                }
            )
            assert result["success"] is True
            call_body = mock_http.call_args[1].get("body") or mock_http.call_args[0][2]
            assert call_body == {"fields": {"parent": {"key": None}}}

    def test_fallback_to_agile_none_epic(self):
        responses = [
            (400, {}, {}),
            (204, {}, {}),
        ]
        with patch.object(handler, "http", side_effect=responses) as mock_http:
            result = tools_write.clear_parent(
                {
                    "issue_keys": "PROJ-101",
                    "dry_run": False,
                }
            )
            assert result["success"] is True
            agile_call = mock_http.call_args_list[1]
            assert "/rest/agile/1.0/epic/none/issue" in agile_call[0][1]


# --- jira_set_issue_type ---


class TestSetIssueType:
    def test_dry_run(self):
        result = tools_write.set_issue_type({"issue_key": "PROJ-1", "issue_type": "Bug", "dry_run": True})
        assert result["dry_run"] is True
        assert result["action"] == "jira_set_issue_type"
        assert result["issue_key"] == "PROJ-1"
        assert result["issue_type"] == "Bug"

    def test_success(self):
        with _mock_http(204, {}):
            result = tools_write.set_issue_type({"issue_key": "PROJ-1", "issue_type": "Story", "dry_run": False})
            assert result["success"] is True
            assert result["issue_type"] == "Story"

    def test_sends_correct_payload(self):
        with _mock_http(204, {}) as mock_http:
            tools_write.set_issue_type({"issue_key": "PROJ-1", "issue_type": "Epic", "dry_run": False})
            call_body = mock_http.call_args[1].get("body") or mock_http.call_args[0][3]
            assert call_body == {"fields": {"issuetype": {"name": "Epic"}}}

    def test_http_error(self):
        with _mock_http(400, {"errorMessages": ["Cannot change type"]}):
            result = tools_write.set_issue_type({"issue_key": "PROJ-1", "issue_type": "Epic", "dry_run": False})
            assert "error" in result

    def test_invalid_key_raises(self):
        with pytest.raises(ValueError, match="Invalid issue key"):
            tools_write.set_issue_type({"issue_key": "bad", "issue_type": "Bug"})

    def test_empty_issue_type_raises(self):
        with pytest.raises(ValueError, match="issue_type is required"):
            tools_write.set_issue_type({"issue_key": "PROJ-1", "issue_type": ""})

    def test_whitespace_issue_type_raises(self):
        with pytest.raises(ValueError, match="issue_type is required"):
            tools_write.set_issue_type({"issue_key": "PROJ-1", "issue_type": "   "})


# --- Cache invalidation ---


class TestCacheInvalidation:
    """Verify write tools call invalidate_cache on success."""

    def test_transition_invalidates(self, _mock_invalidate):
        with _mock_http(204, {}):
            tools_write.transition_issue({"issue_key": "PROJ-1", "transition_id": 5, "dry_run": False})
            _mock_invalidate.assert_called_once_with("PROJ-1")

    def test_dry_run_does_not_invalidate(self, _mock_invalidate):
        tools_write.transition_issue({"issue_key": "PROJ-1", "transition_id": 5, "dry_run": True})
        _mock_invalidate.assert_not_called()

    def test_error_does_not_invalidate(self, _mock_invalidate):
        with _mock_http(500, {"error": "fail"}):
            tools_write.transition_issue({"issue_key": "PROJ-1", "transition_id": 5, "dry_run": False})
            _mock_invalidate.assert_not_called()

    def test_create_issue_invalidates(self, _mock_invalidate):
        resp = {"key": "PROJ-123", "id": "10001", "self": "https://jira/10001"}
        with _mock_http(201, resp):
            tools_write.create_issue({"project": "PROJ", "issue_type": "Bug", "summary": "T", "dry_run": False})
            _mock_invalidate.assert_called_once_with()

    def test_add_issue_link_invalidates_both_keys(self, _mock_invalidate):
        with _mock_http(201, {}):
            tools_write.add_issue_link(
                {"link_type": "Blocks", "inward_issue_key": "PROJ-1", "outward_issue_key": "PROJ-2", "dry_run": False}
            )
            _mock_invalidate.assert_called_once_with("PROJ-1", "PROJ-2")

    def test_delete_issue_link_invalidates(self, _mock_invalidate):
        with _mock_http(204, {}):
            tools_write.delete_issue_link({"link_id": "123", "dry_run": False})
            _mock_invalidate.assert_called_once_with()

    def test_sprint_invalidates_all_keys(self, _mock_invalidate):
        with _mock_http(204, {}):
            tools_write.add_issues_to_sprint({"sprint_id": 42, "issue_keys": "PROJ-1,PROJ-2", "dry_run": False})
            _mock_invalidate.assert_called_once_with("PROJ-1", "PROJ-2")
