"""Regression tests for the SDK review: timeouts, stream transport, mcp config."""

from __future__ import annotations

import requests

from sandrpod_cli.client import CLIClient, _seg
from sandrpod_cli.main import _load_mcp_config


class _Resp:
    status_code = 200

    def __init__(self, payload):
        self._payload = payload

    def json(self):
        return self._payload


def test_seg_escapes_reserved_characters():
    assert _seg("a/b") == "a%2Fb"
    assert _seg("a b") == "a%20b"
    assert _seg("a?b#c") == "a%3Fb%23c"


def test_execute_http_timeout_outlives_the_command(monkeypatch):
    # With both deadlines equal, the client aborted just as the server answered
    # 124 and lost the output the command did produce.
    client = CLIClient(api_url="http://127.0.0.1:8080")
    seen = {}

    def fake_request(method, path, timeout=None, **kwargs):
        seen["timeout"] = timeout
        return _Resp({"exit_code": 0})

    monkeypatch.setattr(client, "_request", fake_request)
    client.execute_code("s1", "bash", "true", timeout=60)
    assert seen["timeout"] > 60


class _StreamResp:
    status_code = 200

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def iter_lines(self, decode_unicode=False):
        return iter(["event: stdout", "data: hi", "", "event: exit", "data: 0", ""])


class _PostSession:
    def __init__(self):
        self.calls = []

    def post(self, url, **kwargs):
        self.calls.append((url, kwargs))
        return _StreamResp()


def test_stream_execute_posts_the_code_in_a_body():
    # The GET form put the script in the query string: 414 for a large script,
    # and the code in every proxy access log.
    client = CLIClient(api_url="http://127.0.0.1:8080")
    session = _PostSession()
    client.session = session

    events = list(client.stream_execute("s1", "bash", "echo " + "x" * 10_000, timeout=30))
    assert any(ev["event"] == "exit" for ev in events)
    url, kwargs = session.calls[0]
    assert url.endswith("/api/v1/sandboxes/stream")
    assert kwargs["json"]["code"].startswith("echo x")
    assert "code" not in kwargs.get("params", {})
    assert kwargs["timeout"] > 30


class _FileClient:
    def __init__(self, status):
        self.status = status

    def read_file(self, name, path):
        resp = requests.Response()
        resp.status_code = self.status
        raise requests.HTTPError(f"HTTP {self.status}", response=resp)


def test_load_mcp_config_404_is_an_empty_config():
    assert _load_mcp_config(_FileClient(404), "s", "/p") == {"mcpServers": {}}


def test_load_mcp_config_other_errors_are_not_empty():
    # Treating a 502/timeout/auth failure as "empty" made `mcp add` overwrite
    # mcp.json with only the new server.
    for status in (401, 403, 502):
        try:
            _load_mcp_config(_FileClient(status), "s", "/p")
        except requests.HTTPError:
            continue
        raise AssertionError(f"HTTP {status} was treated as an empty config")


class _UploadSession:
    def __init__(self):
        self.calls = []

    def post(self, url, **kwargs):
        self.calls.append((url, kwargs))
        return _Resp({"success": True, "path": "/a/b.txt"})


def test_upload_file_uses_the_exact_destination():
    # /files/upload creates the parent directory and treats a non-directory path
    # as the destination file: this is what makes "/" and a bare filename work.
    client = CLIClient(api_url="http://127.0.0.1:8080")
    session = _UploadSession()
    client.session = session
    client.upload_file("s1", "b.txt", b"hi")
    url, _ = session.calls[0]
    assert "files/upload?path=b.txt" in url
    assert "bulk-upload" not in url


def test_resolve_refs_resolves_before_starting(monkeypatch):
    client = CLIClient(api_url="http://127.0.0.1:8080", resolve_refs=True)
    calls = []

    def fake_send(method, path, timeout=None, **kwargs):
        calls.append(path)
        if path.endswith("/start"):
            return _Resp({})
        return _Resp({"routing_id": "sb-1", "name": "my box"})

    monkeypatch.setattr(client, "_send", fake_send)
    client.start_sandbox("my box")
    assert calls[0] == "/api/v1/sandboxes/my%20box"
    assert calls[-1] == "/api/v1/sandboxes/sb-1/start"
