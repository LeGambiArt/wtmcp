#!/usr/bin/env python3
"""GitHub plugin handler.

Persistent handler with init/shutdown lifecycle. All HTTP calls go
through the core proxy (no HTTP libraries needed). Auth is handled
by the core. Cache is provided by the core cache service.

Zero dependencies beyond Python stdlib.
"""

import json
import sys

_next_id = 0
_current_call_id = None

# Plugin state set during init.
config = {}
username = ""

# GitHub API headers injected on every request.
_API_HEADERS = {
    "Accept": "application/vnd.github+json",
    "X-GitHub-Api-Version": "2022-11-28",
}

# Refuse to emit a stdout line larger than this, at the bound the
# server's output guard enforces (max_output_size, 512KB by
# default). The guard truncates oversized output silently,
# mid-record, dropping the tail -- so a result too large for it is
# refused loudly here instead: the caller gets a structured error
# naming the size and the remedy, not a mangled half-answer. The
# envelope is measured in raw UTF-8 -- the form _send writes and
# the closest proxy for the guard's re-serialized form. Measuring
# the ensure-ascii escape instead would refuse valid non-ASCII
# results: a 65K-emoji body is ~262KB raw, ~786KB escaped. The bound also sits far
# below the transport cap (max_message_size, 10MB by default): a
# bigger line kills the core's reader loop, and the still-alive
# plugin then blocks on its undrained pipe -- every subsequent call
# times out until a reload, which read-only deployments cannot even
# do. The core's caps are operator-configurable; a deployment
# raising max_output_size above this bound widens the silent band
# back. The plugin's own per-tool bounds (byte budget, clips) stay
# the first line of defense.
_MAX_RESULT_BYTES: int = 512 * 1024


def _send(msg):
    """Write a JSON message to stdout (core reads it).

    Raw UTF-8, not ensure-ascii escapes: the escaped form inflates
    non-ASCII up to 3x, and every size check in this module must
    measure the same bytes this writes.
    """
    print(json.dumps(msg, separators=(",", ":"), ensure_ascii=False), flush=True)


def _tool_result_payload(msg_id, tool, result):
    """Build the tool_result envelope, refusing oversized results.

    An oversized line does not merely lose data -- it kills the
    transport (see _MAX_RESULT_BYTES). Refusing converts that into
    a loud, structured error naming the size and the remedy, and
    the transport survives to serve the next call.
    """
    payload = {"id": msg_id, "type": "tool_result", "result": result}
    # Measured in raw UTF-8, the form _send writes and the closest
    # proxy for the core guard's re-serialized form: measuring the
    # ensure-ascii escape instead would refuse valid non-ASCII
    # results (a 65K-emoji body is ~262KB raw, ~786KB escaped).
    size = len(json.dumps(payload, separators=(",", ":"), ensure_ascii=False).encode("utf-8"))
    if size <= _MAX_RESULT_BYTES:
        return payload
    log(f"result for {tool} serializes to {size} bytes, refusing to send")
    return {
        "id": msg_id,
        "type": "tool_result",
        "error": {
            "code": "result_too_large",
            "message": (
                f"result for {tool} serializes to {size} bytes "
                f"(limit {_MAX_RESULT_BYTES}); narrow the request "
                "and retry"
            ),
        },
    }


def _gen_id(prefix="svc"):
    global _next_id
    _next_id += 1
    return f"{prefix}-{_next_id}"


def _recv():
    """Read a JSON message from stdin (core writes it)."""
    line = sys.stdin.readline()
    if not line:
        sys.exit(0)
    return json.loads(line.strip())


def http(method, path, query=None, body=None, headers=None):
    """Make an HTTP request via the core proxy.

    Returns (status, body, headers). Status 0 means transport error.
    GitHub API headers are automatically injected.
    """
    merged_headers = dict(_API_HEADERS)
    if headers:
        merged_headers.update(headers)

    msg = {
        "id": _gen_id("http"),
        "type": "http_request",
        "method": method,
        "path": path,
        "headers": merged_headers,
    }
    if _current_call_id:
        msg["parent_id"] = _current_call_id
    if query:
        msg["query"] = query
    if body is not None:
        msg["body"] = body
    _send(msg)
    resp = _recv()
    status = resp.get("status", 0)
    if status == 0:
        return 0, {"error": resp.get("error", "request failed")}, {}
    return status, resp.get("body", {}), resp.get("headers", {})


def cache_get(key):
    """Get a value from the core cache. Returns value or None."""
    msg = {"id": _gen_id("cache"), "type": "cache_get", "key": key}
    if _current_call_id:
        msg["parent_id"] = _current_call_id
    _send(msg)
    resp = _recv()
    if resp.get("hit"):
        return resp["value"]
    return None


def cache_set(key, value, ttl=None):
    """Set a value in the core cache."""
    msg = {
        "id": _gen_id("cache"),
        "type": "cache_set",
        "key": key,
        "value": value,
    }
    if _current_call_id:
        msg["parent_id"] = _current_call_id
    if ttl is not None:
        msg["ttl"] = ttl
    _send(msg)
    _recv()  # consume ack


def cache_flush():
    """Flush all entries in this plugin's cache namespace."""
    msg = {"id": _gen_id("cache"), "type": "cache_flush"}
    if _current_call_id:
        msg["parent_id"] = _current_call_id
    _send(msg)
    _recv()  # consume ack


def invalidate_cache():
    """Flush plugin cache after a write operation (best-effort)."""
    try:
        cache_flush()
    except Exception as e:
        log(f"cache invalidation failed (best-effort): {e}")


def _discover_username():
    """Get the authenticated user's login name from /user."""
    status, body, _ = http("GET", "/user")
    if status < 200 or status >= 300 or not isinstance(body, dict):
        return ""
    return body.get("login", "")


def _init(msg):
    """Handle init message: store config, discover username."""
    global config, username
    config = msg.get("config", {})
    username = _discover_username()
    if not username:
        log(
            "WARNING: failed to discover username from /user — "
            "search queries requiring username will not work. "
            "Check that GITHUB_TOKEN is valid."
        )
    log(f"init: username={username}, url={config.get('github_url', '?')}")


def log(message):
    """Write a log message to stderr (captured by core)."""
    print(f"github: {message}", file=sys.stderr)


def merged_tools():
    """All dispatchable tools: the read tools plus the write tools.

    Extracted from main() so the manifest/dispatch parity test can
    hold the MERGE itself to account, not just the two name sets
    separately -- dropping the update() here breaks every write
    tool at runtime while both sets still look intact.
    """
    from tools import TOOLS
    from tools_write import WRITE_TOOLS

    TOOLS.update(WRITE_TOOLS)
    return TOOLS


def main():
    tools_map = merged_tools()

    log("handler starting")
    global _current_call_id

    while True:
        msg = _recv()
        msg_id = msg.get("id")
        msg_type = msg.get("type")

        if msg_type == "init":
            _current_call_id = msg_id
            try:
                _init(msg)
                _send({"id": msg_id, "type": "init_ok"})
            finally:
                _current_call_id = None
            continue

        if msg_type == "shutdown":
            log("shutting down")
            _send({"id": msg_id, "type": "shutdown_ok"})
            break

        if msg_type == "tool_call":
            tool = msg.get("tool")
            handler_fn = tools_map.get(tool)
            if not handler_fn:
                _send(
                    {
                        "id": msg_id,
                        "type": "tool_result",
                        "error": {
                            "code": "unknown_tool",
                            "message": f"Unknown: {tool}",
                        },
                    }
                )
                continue

            _current_call_id = msg_id
            try:
                result = handler_fn(msg.get("params", {}))
                _send(_tool_result_payload(msg_id, tool, result))
            except Exception as e:
                log(f"error in {tool}: {e}")
                _send(
                    {
                        "id": msg_id,
                        "type": "tool_result",
                        "error": {"code": "handler_error", "message": str(e)},
                    }
                )
            finally:
                _current_call_id = None
            continue

        log(f"unknown message type: {msg_type}")


if __name__ == "__main__":
    sys.modules["handler"] = sys.modules[__name__]
    main()
