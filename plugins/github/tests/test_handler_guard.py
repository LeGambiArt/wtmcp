"""Unit tests for the GitHub plugin handler's transport guard."""

import sys
import types

import handler
import tools
import tools_write


class TestToolResultPayload:
    def test_small_result_passes_through(self):
        payload = handler._tool_result_payload("call-1", "github_get_pr_reviews", {"count": 1})
        assert payload["type"] == "tool_result"
        assert payload["id"] == "call-1"
        assert payload["result"] == {"count": 1}
        assert "error" not in payload

    def test_oversized_result_refused_with_structured_error(self):
        # An oversized stdout line kills the core transport's reader
        # loop and turns the plugin into a zombie that blocks on its
        # undrained pipe; refusing keeps the transport alive.
        old_limit = handler._MAX_RESULT_BYTES
        try:
            handler._MAX_RESULT_BYTES = 1024
            huge = {"comments": [{"id": 1, "body": "x" * 4096}]}
            payload = handler._tool_result_payload("call-1", "github_get_review_details", huge)
        finally:
            handler._MAX_RESULT_BYTES = old_limit
        assert "result" not in payload
        assert payload["error"]["code"] == "result_too_large"
        assert "github_get_review_details" in payload["error"]["message"]
        # The remedy must not name params the failing tool lacks --
        # get_review_details has max_results, but the wording is
        # shared by every tool, so it stays tool-agnostic.
        assert "narrow the request and retry" in payload["error"]["message"]
        # The refusal names the exact size it measured and the limit
        # it measured against -- computed here, not echoed, so the
        # assertion cannot pass on incidental words.
        import json as json_mod

        expected_size = len(
            json_mod.dumps(
                {"id": "call-1", "type": "tool_result", "result": huge},
                separators=(",", ":"),
                ensure_ascii=False,
            ).encode("utf-8")
        )
        assert str(expected_size) in payload["error"]["message"]
        assert "1024" in payload["error"]["message"]

    def test_refusal_envelope_matches_the_call(self):
        # The core matches responses by message id gated on type
        # tool_result: an envelope missing the id or carrying a
        # different type is never matched, and the pending call
        # times out -- the exact hang the guard exists to prevent,
        # resurrected on the refusal path.
        old_limit = handler._MAX_RESULT_BYTES
        try:
            handler._MAX_RESULT_BYTES = 128
            payload = handler._tool_result_payload("call-7", "github_get_pr_reviews", {"big": "x" * 512})
        finally:
            handler._MAX_RESULT_BYTES = old_limit
        assert payload["id"] == "call-7"
        assert payload["type"] == "tool_result"

    def test_send_writes_the_measured_payload(self, capsys):
        # The size check and the wire must not diverge: _send
        # serializes the payload it was given, so pinning the emitted
        # line holds the check and the send to the same bytes.
        import json as json_mod

        payload = handler._tool_result_payload("call-9", "github_get_comments", {"count": 0})
        handler._send(payload)
        out = capsys.readouterr().out
        assert out == json_mod.dumps(payload, separators=(",", ":"), ensure_ascii=False) + "\n"

    def test_merged_tools_covers_read_and_write(self, monkeypatch):
        # handler.main() merges the write tools into the read map at
        # startup; dropping that merge breaks every write tool at
        # runtime while both name sets still look intact. The merge
        # is a function now precisely so this can pin it. Bind this
        # plugin's modules first: merged_tools() imports by bare
        # name, which under a repo-wide run resolves to whichever
        # plugin was collected last.
        monkeypatch.setitem(sys.modules, "tools", tools)
        monkeypatch.setitem(sys.modules, "tools_write", tools_write)
        merged = handler.merged_tools()
        assert "github_get_pr_reviews" in merged  # read tool
        assert "github_reply_to_review_comment" in merged  # write tool
        assert "github_get_comment_thread" in merged
        from tools_write import WRITE_TOOLS

        assert set(WRITE_TOOLS) <= set(merged)

    def test_non_ascii_results_are_not_false_refused(self):
        # The refusal measures raw UTF-8: a max-length astral body is
        # ~262KB raw (~786KB escaped). The escaped measurement
        # refused it; the raw one must pass it -- these results are
        # valid at every downstream consumer.
        body = "\U0001f600" * 65_536
        payload = handler._tool_result_payload("call-1", "github_get_review", {"review": {"body": body}})
        assert "error" not in payload
        assert payload["result"]["review"]["body"] == body

    def test_limit_boundary_is_inclusive(self):
        old_limit = handler._MAX_RESULT_BYTES
        try:
            # A payload exactly at the limit goes through; the
            # serialized envelope is bigger than the bare limit, so
            # shrink the limit to match a measured envelope size.
            probe = handler._tool_result_payload("c", "t", {"b": ""})
            import json

            exact = len(json.dumps(probe, separators=(",", ":"), ensure_ascii=False).encode("utf-8"))
            handler._MAX_RESULT_BYTES = exact
            assert handler._tool_result_payload("c", "t", {"b": ""})["result"] == {"b": ""}
            handler._MAX_RESULT_BYTES = exact - 1
            assert "error" in handler._tool_result_payload("c", "t", {"b": ""})
        finally:
            handler._MAX_RESULT_BYTES = old_limit


class TestDispatchSeam:
    def test_main_refuses_oversized_results(self, monkeypatch, capsys):
        # The guard's only production caller is main()'s
        # _send(_tool_result_payload(...)) call. No other test
        # crosses that seam: reverting main() to a bare _send
        # passes the whole suite while reintroducing the
        # zombie-transport hang. Drive main() itself with a tool
        # call whose result exceeds the limit and read the refusal
        # off stdout.
        import io
        import json as json_mod

        old_limit = handler._MAX_RESULT_BYTES
        handler._MAX_RESULT_BYTES = 1024
        try:
            monkeypatch.setitem(sys.modules, "tools", tools)
            monkeypatch.setitem(sys.modules, "tools_write", tools_write)

            def big_result(params):
                return {"big": "x" * 8192}

            fake_tools = types.ModuleType("tools")
            monkeypatch.setitem(sys.modules, "tools", fake_tools)
            fake_tools.TOOLS = {"fake_big_tool": big_result}  # ty: ignore[missing-attribute]
            fake_tools.WRITE_TOOLS = {}  # ty: ignore[missing-attribute]

            def fake_merged():
                merged = dict(fake_tools.TOOLS)
                merged.update(fake_tools.WRITE_TOOLS)
                return merged

            monkeypatch.setattr(handler, "merged_tools", fake_merged)

            tool_call = {"id": "call-9", "type": "tool_call", "tool": "fake_big_tool", "params": {}}
            shutdown = {"id": "call-10", "type": "shutdown"}
            fake_stdin = io.StringIO(json_mod.dumps(tool_call) + "\n" + json_mod.dumps(shutdown) + "\n")
            monkeypatch.setattr(sys, "stdin", fake_stdin)
            handler.main()
        finally:
            handler._MAX_RESULT_BYTES = old_limit
        out = capsys.readouterr().out.splitlines()
        assert len(out) == 2  # refusal + shutdown ack: the loop survived
        refusal = json_mod.loads(out[0])
        assert refusal["id"] == "call-9"
        assert refusal["type"] == "tool_result"
        assert refusal["error"]["code"] == "result_too_large"
        ack = json_mod.loads(out[1])
        assert ack["type"] == "shutdown_ok"
