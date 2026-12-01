"""Regression tests for the langchain-sandrpod review."""

from __future__ import annotations

import httpx
import pytest
import respx

from langchain_sandrpod.client import SandrPodClient
from langchain_sandrpod.sandbox import SandrPodSandbox

BASE_URL = "http://localhost:18080"
SB = "test-sb"
TOOLBOX = f"{BASE_URL}/api/v1/sandboxes/{SB}/toolbox"


def _sandbox(**kwargs) -> SandrPodSandbox:
    return SandrPodSandbox(sandbox_name=SB, api_url=BASE_URL, **kwargs)


# ─── P0-1: the parent directory exists before the file is written ──────────


@respx.mock
def test_mcp_add_creates_the_parent_directory_first():
    order: list[str] = []

    def folder(request):
        order.append("folder")
        return httpx.Response(200, json={"path": "/workspace/.sandrpod"})

    def upload(request):
        order.append("upload")
        return httpx.Response(200, json={"success": True})

    folder_route = respx.post(f"{TOOLBOX}/files/folder").mock(side_effect=folder)
    respx.post(f"{TOOLBOX}/files/upload").mock(side_effect=upload)
    respx.get(f"{TOOLBOX}/files/download").mock(
        return_value=httpx.Response(404, text="not found")
    )

    sb = _sandbox()
    sb.mcp_add("exa", command="npx -y exa-mcp-server", config_path="/workspace/.sandrpod/mcp.json")

    assert order == ["folder", "upload"], order
    assert folder_route.calls[0].request.url.params["path"] == "/workspace/.sandrpod"


# ─── P0-2: a failed read must not become an empty config ──────────────────


@respx.mock
def test_mcp_add_raises_when_the_config_cannot_be_read():
    respx.get(f"{TOOLBOX}/files/download").mock(
        return_value=httpx.Response(502, text="tunnel down")
    )
    sb = _sandbox()
    with pytest.raises(httpx.HTTPStatusError):
        sb.mcp_add("x", command="bin", config_path="/workspace/.sandrpod/mcp.json")


# ─── P0-3: the platform credential survives an MCP call ───────────────────


@respx.mock
def test_client_sends_the_platform_token_in_x_sandrpod_token():
    route = respx.get(f"{BASE_URL}/api/v1/sandboxes").mock(
        return_value=httpx.Response(200, json={"sandboxes": []})
    )
    client = SandrPodClient(api_url=BASE_URL, api_token="platform-tok")
    client.list_sandboxes()
    headers = route.calls.last.request.headers
    assert headers["X-Sandrpod-Token"] == "platform-tok"
    client.close()


@respx.mock
def test_mcp_manifest_keeps_platform_auth_with_an_mcp_token():
    route = respx.get(f"{BASE_URL}/api/v1/sandboxes/{SB}/mcp/manifest").mock(
        return_value=httpx.Response(200, json={"servers": []})
    )
    sb = _sandbox(api_token="platform-tok", mcp_token="mcp-tok")
    sb.mcp_manifest()
    headers = route.calls.last.request.headers
    assert headers["Authorization"] == "Bearer mcp-tok"
    assert headers["X-Sandrpod-Token"] == "platform-tok"
    sb.close()


# ─── P1: routing ids, timeouts, existence checks, windows globs ───────────


@respx.mock
def test_create_sandbox_uses_the_routing_id():
    respx.post(f"{BASE_URL}/api/v1/sandboxes").mock(
        return_value=httpx.Response(
            201,
            json={"sandbox": {"name": "my-label", "routing_id": "sb-abc123", "state": "RUNNING"}},
        )
    )
    client = SandrPodClient(api_url=BASE_URL)
    sb = client.create_sandbox("my-label")
    assert sb.id == "sb-abc123"
    client.close()


class _RecordingClient:
    """Stands in for httpx.Client, recording call kwargs."""

    def __init__(self):
        self.calls = []

    def get(self, url, **kwargs):
        self.calls.append(("GET", url, kwargs))
        return httpx.Response(200, json={"policy": None}, request=httpx.Request("GET", url))

    def put(self, url, **kwargs):
        self.calls.append(("PUT", url, kwargs))
        return httpx.Response(200, json={"policy": {}}, request=httpx.Request("PUT", url))

    def delete(self, url, **kwargs):
        self.calls.append(("DELETE", url, kwargs))
        return httpx.Response(200, json={}, request=httpx.Request("DELETE", url))


def test_egress_calls_carry_a_timeout():
    http = _RecordingClient()
    sb = _sandbox(_http=http)
    sb.get_egress()
    sb.set_egress({})
    sb.clear_egress()
    for method, _, kwargs in http.calls:
        assert kwargs.get("timeout") is not None, f"{method} would hang forever"


@respx.mock
def test_delete_reports_a_lookup_failure_instead_of_file_not_found():
    respx.get(f"{TOOLBOX}/files/info").mock(
        return_value=httpx.Response(403, text="denied")
    )
    sb = _sandbox()
    result = sb.delete("/work/a.txt")
    assert result.error is not None
    assert "File not found" not in result.error


@respx.mock
def test_grep_applies_the_glob_to_windows_basenames():
    respx.get(f"{TOOLBOX}/files/find").mock(
        return_value=httpx.Response(
            200,
            json=[{"file": r"C:\work\a.py", "line": 3, "content": "hit"}],
        )
    )
    sb = _sandbox()
    result = sb.grep("hit", path=r"C:\work", glob="*.py")
    assert result.error is None
    assert len(result.matches) == 1


def test_sandbox_does_not_close_a_client_it_does_not_own():
    class _Closable(_RecordingClient):
        def __init__(self):
            super().__init__()
            self.closed = False

        def close(self):
            self.closed = True
            raise AssertionError("a shared client must not be closed by the sandbox")

    shared = _Closable()
    sb = _sandbox(_http=shared)
    sb.close()  # must be a no-op
