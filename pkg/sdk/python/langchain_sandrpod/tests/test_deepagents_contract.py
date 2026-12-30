"""The parts of the deepagents 0.7 backend contract that a mock can check.

``tests/test_conformance.py`` runs langchain's own suite against a live sandbox;
these pin the behaviours it does not cover, including toolboxes older than the
SDK.
"""

from __future__ import annotations

import inspect

import httpx
import pytest
import respx
from deepagents.backends.sandbox import MAX_OUTPUT_BYTES, TRUNCATION_MSG, BaseSandbox

from langchain_sandrpod.sandbox import SandrPodSandbox

BASE_URL = "http://localhost:18080"
API = f"{BASE_URL}/api/v1/sandboxes"
TB = f"{API}/test-sb/toolbox"


@pytest.fixture
def sb() -> SandrPodSandbox:
    return SandrPodSandbox(sandbox_name="test-sb", api_url=BASE_URL)


# ─── async ────────────────────────────────────────────────────────────────


def test_no_file_operation_falls_back_to_base_sandbox():
    """BaseSandbox's file operations run python3 scripts through the shell.

    It gained async ones in deepagents 0.6.12, and they silently took over from
    our sync overrides. A new one upstream must fail here, not in production.
    """
    # Wrappers around execute() itself, which is where they belong.
    allowed = {"aexecute", "execute_with_offload", "aexecute_with_offload"}
    inherited = {
        name
        for name, _ in inspect.getmembers(BaseSandbox, callable)
        if not name.startswith("_")
        and name in vars(BaseSandbox)
        and getattr(SandrPodSandbox, name) is getattr(BaseSandbox, name)
    }
    assert inherited <= allowed


@respx.mock
async def test_async_file_operations_use_the_file_api(sb):
    shell = respx.post(f"{API}/execute").mock(return_value=httpx.Response(500))
    respx.get(f"{TB}/files").mock(return_value=httpx.Response(200, json={"files": []}))
    respx.get(f"{TB}/files/info").mock(return_value=httpx.Response(200, json={}))
    respx.get(f"{TB}/files/download").mock(
        return_value=httpx.Response(200, content=b"a\n")
    )
    respx.post(f"{TB}/files/folder").mock(return_value=httpx.Response(200))
    respx.post(f"{TB}/files/upload").mock(return_value=httpx.Response(200))
    respx.delete(f"{TB}/files/delete").mock(return_value=httpx.Response(200))
    respx.get(f"{TB}/files/find").mock(
        return_value=httpx.Response(200, json={"matches": [], "truncated": False})
    )
    respx.get(f"{TB}/files/search").mock(
        return_value=httpx.Response(200, json={"files": [], "recursive": True})
    )

    results = [
        await sb.als("/w"),
        await sb.aread("/w/f"),
        await sb.awrite("/w/f", "x"),
        await sb.aedit("/w/f", "a", "b"),
        await sb.adelete("/w/f"),
        await sb.agrep("x", "/w", max_count=1, ignore_case=True),
        await sb.aglob("*", "/w"),
    ]

    assert [r.error for r in results] == [None] * 7
    assert not shell.called


# ─── execute ──────────────────────────────────────────────────────────────


@respx.mock
def test_execute_keeps_stderr_of_a_successful_command(sb):
    respx.post(f"{API}/execute").mock(
        return_value=httpx.Response(
            200, json={"exit_code": 0, "stdout": "done\n", "stderr": "deprecated flag"}
        )
    )
    output = sb.execute("tool").output
    assert "done" in output and "deprecated flag" in output


# ─── write ────────────────────────────────────────────────────────────────


@respx.mock
def test_write_overwrites_without_checking_for_the_file(sb):
    """0.7 made write "create or replace", and tells the model so."""
    info = respx.get(f"{TB}/files/info").mock(return_value=httpx.Response(200))
    folder = respx.post(f"{TB}/files/folder").mock(return_value=httpx.Response(200))
    upload = respx.post(f"{TB}/files/upload").mock(return_value=httpx.Response(200))
    r = sb.write("/w/f.txt", "hello")
    assert r.error is None and r.path == "/w/f.txt"
    assert folder.called and upload.called and not info.called


@respx.mock
def test_write_says_why_it_failed(sb):
    respx.post(f"{TB}/files/folder").mock(return_value=httpx.Response(200))
    respx.post(f"{TB}/files/upload").mock(
        return_value=httpx.Response(403, text="access denied: hardlock")
    )
    r = sb.write("/w/f.txt", "hello")
    assert r.path is None and "hardlock" in r.error


# ─── read ─────────────────────────────────────────────────────────────────


def _serve(content: bytes) -> None:
    respx.get(f"{TB}/files/download").mock(
        return_value=httpx.Response(200, content=content)
    )


@respx.mock
def test_read_reports_its_window(sb):
    _serve(b"1\r\n2\r\n3\r\n4\r\n")
    r = sb.read("/w/f.txt", offset=1, limit=2)
    assert r.file_data["content"] == "2\n3"
    assert (r.total_lines, r.start_line, r.end_line, r.next_offset) == (4, 2, 3, 3)

    last = sb.read("/w/f.txt", offset=2, limit=10)
    assert (last.end_line, last.next_offset) == (4, None)


@respx.mock
def test_read_handles_degenerate_windows(sb):
    _serve(b"1\n2\n")
    assert sb.read("/w/f.txt", offset=-5, limit=1).start_line == 1
    for limit in (0, -1):
        r = sb.read("/w/f.txt", limit=limit)
        assert r.no_lines_requested and r.file_data["content"] == ""
    assert "exceeds file length (2 lines)" in sb.read("/w/f.txt", offset=2).error


@respx.mock
def test_paging_past_the_output_cap_skips_no_line(sb):
    lines = [f"{i:05d}" + "x" * 995 for i in range(1200)]
    _serve("\n".join(lines).encode())
    seen, offset = [], 0
    while offset is not None:
        r = sb.read("/w/f.txt", offset=offset, limit=2000)
        content = r.file_data["content"]
        assert len(content.encode()) <= MAX_OUTPUT_BYTES
        whole = content.removesuffix(TRUNCATION_MSG).split("\n")
        seen += whole[: r.end_line - r.start_line + 1]
        offset = r.next_offset
    assert seen == lines


@respx.mock
def test_a_line_longer_than_the_cap_still_makes_progress(sb):
    _serve(b"x" * (MAX_OUTPUT_BYTES + 1) + b"\nnext\n")
    assert sb.read("/w/f.txt").next_offset == 1


# ─── grep / glob against a current toolbox ────────────────────────────────


@respx.mock
def test_grep_delegates_filters_and_reports_truncation(sb):
    route = respx.get(f"{TB}/files/find").mock(
        return_value=httpx.Response(
            200,
            json={
                "matches": [{"file": "/w/src/a.py", "line": 1, "content": "Hit"}],
                "truncated": True,
            },
        )
    )
    r = sb.grep("hit", "/w", "src/**/*.py", max_count=1, ignore_case=True)
    assert r.error is None and r.truncated
    assert r.matches == [{"path": "/w/src/a.py", "line": 1, "text": "Hit"}]
    q = route.calls.last.request.url.params
    assert q["glob"] == "src/**/*.py"
    assert q["ignore_case"] == "true"
    assert q["max_count"] == "1"
    assert q.get_list("exclude_dir") == [".git"]


@respx.mock
def test_glob_passes_on_an_incomplete_result(sb):
    respx.get(f"{TB}/files/search").mock(
        return_value=httpx.Response(
            200,
            json={
                "files": ["/w/a.py"],
                "recursive": True,
                "truncated": True,
                "truncation_reason": "unreadable",
            },
        )
    )
    r = sb.glob("*.py")
    assert r.matches == [{"path": "/w/a.py", "is_dir": False}]
    assert (r.truncated, r.truncation_reason) == (True, "unreadable")


# ─── grep / glob against a toolbox that predates the new parameters ───────


def _old_toolbox(tree: dict[str, list[tuple[str, bool]]]) -> None:
    def listing(request):
        path = request.url.params["path"] or "/w"
        if path not in tree:
            return httpx.Response(500, text="permission denied")
        return httpx.Response(
            200,
            json={
                "files": [
                    {"name": n, "path": f"{path}/{n}", "is_dir": d, "size": 1}
                    for n, d in tree[path]
                ]
            },
        )

    respx.get(f"{TB}/files").mock(side_effect=listing)
    respx.get(f"{TB}/files/search").mock(
        return_value=httpx.Response(200, json={"files": ["/w/top.py"]})
    )


TREE = {
    "/w": [("top.py", False), ("src", True), (".git", True)],
    "/w/src": [("deep.py", False), ("n.txt", False)],
    "/w/.git": [("hook.py", False)],
}


@respx.mock
def test_glob_walks_the_tree_for_an_old_toolbox(sb):
    _old_toolbox(TREE)
    assert [m["path"] for m in sb.glob("src/**/*.py", "/w").matches] == [
        "/w/src/deep.py"
    ]
    assert [m["path"] for m in sb.glob("**/*.py").matches] == [
        "/w/src/deep.py",
        "/w/top.py",
    ]


@respx.mock
def test_glob_walk_reports_an_unreadable_directory(sb):
    _old_toolbox({"/w": [("a.py", False), ("locked", True)]})
    r = sb.glob("*.py", "/w")
    assert [m["path"] for m in r.matches] == ["/w/a.py"]
    assert (r.truncated, r.truncation_reason) == (True, "unreadable")


@respx.mock
def test_grep_filters_locally_for_an_old_toolbox(sb):
    _old_toolbox(TREE)
    respx.get(f"{TB}/files/find").mock(
        return_value=httpx.Response(
            200,
            json=[
                {"file": f, "line": 1, "content": "hit"}
                for f in (
                    "/w/.git/hook.py",
                    "/w/src/deep.py",
                    "/w/src/n.txt",
                    "/w/top.py",
                )
            ],
        )
    )

    def paths(**kwargs):
        r = sb.grep("hit", "/w", **kwargs)
        assert r.error is None
        return [m["path"] for m in r.matches], r.truncated

    assert paths() == (["/w/src/deep.py", "/w/src/n.txt", "/w/top.py"], False)
    assert paths(glob="*.py") == (["/w/src/deep.py", "/w/top.py"], False)
    assert paths(glob="src/**/*.py") == (["/w/src/deep.py"], False)
    assert paths(max_count=2) == (["/w/src/deep.py", "/w/src/n.txt"], True)


@respx.mock
def test_grep_refuses_ignore_case_an_old_toolbox_would_drop(sb):
    respx.get(f"{TB}/files/find").mock(return_value=httpx.Response(200, text="null"))
    r = sb.grep("hit", "/w", ignore_case=True)
    assert r.matches is None and "ignore_case" in r.error


@respx.mock
def test_bad_glob_is_an_error_not_an_empty_result(sb):
    _old_toolbox(TREE)
    assert sb.glob("../*.py", "/w").error
