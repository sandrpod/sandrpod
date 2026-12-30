"""SandrPod sandbox backend — deepagents BaseSandbox 实现。

设计与 deepagents.backends.sandbox.BaseSandbox 默认行为的差异
================================================================

BaseSandbox 默认通过 ``execute()`` 跑 ``python3 -c "..."`` 脚本来实现
``ls / read / write / edit / grep / glob``——这套在 Linux/macOS 沙箱上
凑合能跑，但在 Windows 沙箱上有三个并发问题：

  1. ``python3`` 通常不在 Windows PATH（Windows 装 Python 后是
     ``python.exe`` 或 ``py -3``），脚本一执行就 ``not recognized``。
  2. 脚本被嵌进 shell 字符串再丢给 toolbox ``execute()``；toolbox 在
     Windows 端走 PowerShell，引号、``$``、反引号、heredoc 语义跟 bash
     完全不同，Python 源码会被 PowerShell 二次解释错乱。
  3. 脚本里 ``open("/memories/foo")`` 在 Windows Python 里被解释为
     「当前盘符根目录下的 memories」（``C:\\memories\\foo``），跟 toolbox
     ``resolveSafePath`` 把 ``/memories`` join 到 work_dir 的语义完全
     不一致。

本实现把 **所有** 文件操作映射到 toolbox 原生 HTTP 端点（``/files`` /
``/files/info`` / ``/files/folder`` / ``/files/upload`` / ``/files/download``
/ ``/files/search`` / ``/files/find``），全部在服务端走 ``resolveSafePath``
+ permission gate。SDK 客户端只做请求/响应转换，不再依赖任何沙箱端的
脚本运行能力。

路径校验放宽：接受 POSIX 绝对路径（``/foo``）和 Windows 盘符路径
（``C:\\foo`` / ``D:/bar``）两种形式，仅拒纯相对路径。真正的安全决策回归
toolbox 服务端的 ``resolveAndAuthorize`` + permission_mode（off/prompt/
strict）。

异步方法同理：BaseSandbox 自 0.6.12 起自带 ``als / aread / awrite / aedit /
agrep / aglob``，它们经 ``aexecute()`` 跑脚本，会绕过这里的同步覆盖。本类把
它们指回 BackendProtocol 的默认实现（线程里调用同步方法），见类体末尾。
"""

from __future__ import annotations

import base64
import json
import logging
import ntpath
import os
import posixpath
import urllib.parse
import re
import time

from typing import Any

import httpx

try:
    from deepagents.backends.protocol import (
        BackendProtocol,
        DeleteResult,
        EditResult,
        ExecuteResponse,
        FileData,
        FileDownloadResponse,
        FileInfo,
        FileUploadResponse,
        GlobResult,
        GrepMatch,
        GrepResult,
        LsResult,
        ReadResult,
        WriteResult,
    )
    from deepagents.backends.sandbox import (
        MAX_BINARY_BYTES,
        MAX_OUTPUT_BYTES,
        TRUNCATION_MSG,
        BaseSandbox,
    )
    from deepagents.backends.utils import (
        InvalidGlobPatternError,
        compile_grep_include_glob,
        normalize_read_bounds,
    )

except ImportError as exc:
    raise ImportError(
        "langchain-sandrpod requires deepagents 0.7.49 or newer.\n"
        "Install with:  pip install 'deepagents>=0.7.49,<0.8.0'"
    ) from exc

logger = logging.getLogger(__name__)


# 合法路径：POSIX 绝对（``/foo``）或 Windows 盘符（``C:\\foo`` / ``D:/bar``）。
# 不接受纯相对路径——保留 SDK 协议「明确的绝对路径」原意。
_VALID_PATH = re.compile(r"^([a-zA-Z]:|/)")

# The toolbox stops a content search here. One that predates `detail=true` does
# not say so, and a result of exactly this size is the only hint.
_LEGACY_FIND_CAP = 5000

# Bounds for the client-side glob walk used against an older toolbox. The time
# budget stays under deepagents' own 30 s limit on a glob call.
_WALK_TIME_BUDGET = 20.0
_WALK_MAX_MATCHES = 10000
_WALK_PRUNE_AT_ROOT = frozenset({"/proc", "/sys", "/dev"})


def _is_valid_path(path: str) -> bool:
    return bool(_VALID_PATH.match(path))


def _is_windows_style(path: str) -> bool:
    """检测路径是否是 Windows 风格（盘符前缀或含反斜杠）。"""
    return bool(re.match(r"^[a-zA-Z]:", path)) or "\\" in path


def _split_dir_basename(path: str) -> tuple[str, str]:
    """跨平台路径切分。

    Windows 风格走 ``ntpath``（``C:\\foo\\bar.txt`` → ``C:\\foo``, ``bar.txt``），
    POSIX 风格走 ``posixpath``（``/foo/bar.txt`` → ``/foo``, ``bar.txt``）。
    避免 ``posixpath.dirname("C:\\foo\\bar.txt")`` 返回空串、整串当文件名
    的历史 bug。
    """
    if _is_windows_style(path):
        return ntpath.split(path)
    return posixpath.split(path)


def _try_replace(
    text: str, old: str, new: str, replace_all: bool,
) -> tuple[str, int]:
    """字符串替换，尝试 as-is → CRLF 归一两轮，保留原文件行尾风格。

    与 BaseSandbox 的 _EDIT_COMMAND_TEMPLATE 语义对齐：read() 一般给 LLM 的
    是 LF 文本，但磁盘可能是 CRLF；按 as-is 找不到时再用 CRLF 变体重试，
    替换字符串也跟着 CRLF 化，避免把混合行尾写出去。

    Returns:
        (new_text, occurrences) — occurrences 为 0 表示没找到。
    """
    count = text.count(old)
    if count > 0:
        replaced = text.replace(old, new) if replace_all else text.replace(old, new, 1)
        return replaced, count

    # old 是 LF 风格、文件是 CRLF 风格的情形
    if "\n" in old and "\r\n" not in old:
        crlf_old = old.replace("\n", "\r\n")
        crlf_new = new.replace("\n", "\r\n")
        count = text.count(crlf_old)
        if count > 0:
            replaced = (
                text.replace(crlf_old, crlf_new)
                if replace_all
                else text.replace(crlf_old, crlf_new, 1)
            )
            return replaced, count

    return text, 0


class SandrPodSandbox(BaseSandbox):
    """SandrPod sandbox backend for deepagents / LangChain agents.

    Subclasses :class:`deepagents.backends.sandbox.BaseSandbox` and **overrides
    every** high-level file operation (``ls / read / write / edit / grep /
    glob``). Rather than the parent's ``python3 -c "..."`` implementations,
    these go to the toolbox's native HTTP endpoints, so behaviour is identical
    on Linux, macOS and Windows sandboxes.

    All traffic goes through the SandrPod API Server's tunnel proxy; the
    container IP is never needed.

    Example::

        from langchain_sandrpod import SandrPodSandbox
        from deepagents import create_deep_agent

        sb = SandrPodSandbox(sandbox_name="agent-sb",
                             api_url="http://localhost:8080",
                             api_token="...")
        agent = create_deep_agent(model=model, backend=sb)
    """

    # 每次 execute() 调用后额外留给 HTTP 层的缓冲时间（秒）
    _HTTP_BUFFER_SECS = 15
    # 文件类操作的固定 HTTP 超时
    _FILE_HTTP_TIMEOUT = 120.0

    def __init__(
        self,
        *,
        sandbox_name: str,
        api_url: str | None = None,
        api_token: str | None = None,
        mcp_token: str | None = None,
        default_timeout: int = 30 * 60,
        _http: httpx.Client | None = None,
    ) -> None:
        """
        Args:
            sandbox_name:    Sandbox 名称（在 API Server 中唯一）。
            api_url:         API Server 地址，默认读取 ``SANDRPOD_API_URL``
                             环境变量，再回退到 ``http://localhost:8080``。
            api_token:       平台 token（X-Sandrpod-Token），默认读取
                             ``SANDRPOD_API_TOKEN`` 环境变量。
            mcp_token:       个人 MCP token（agent bridge 共享密钥），仅在 /mcp
                             调用时作 ``Authorization: Bearer`` 透传给 agent 校验，
                             默认读取 ``SANDRPOD_MCP_TOKEN`` 环境变量。
            default_timeout: execute() 未指定 timeout 时的默认超时（秒）。
            _http:           供测试注入的 httpx.Client 实例。
        """
        self._sandbox_name = sandbox_name
        self._base_url = (
            api_url or os.environ.get("SANDRPOD_API_URL") or "http://localhost:8080"
        ).rstrip("/")
        self._api_token = api_token or os.environ.get("SANDRPOD_API_TOKEN")
        self._mcp_token = mcp_token or os.environ.get("SANDRPOD_MCP_TOKEN")
        self._default_timeout = default_timeout
        self._owns_http = _http is None
        self._http = _http or self._build_http_client()

    def close(self) -> None:
        """Close the HTTP client if this sandbox created it.

        A sandbox created by :class:`SandrPodClient` shares the client's pool;
        closing it here would break every other sandbox from that client.
        """
        if self._owns_http:
            self._http.close()

    def __enter__(self) -> "SandrPodSandbox":
        return self

    def __exit__(self, *exc: object) -> None:
        self.close()

    # ------------------------------------------------------------------ #
    # Internal helpers                                                     #
    # ------------------------------------------------------------------ #

    def _build_http_client(self) -> httpx.Client:
        # 优先 X-Sandrpod-Token,让 Authorization 留给 MCP 资源层(agent
        # --mcp-token)。同时保留 Authorization 是为了兼容老服务端(还
        # 没合入 X-Sandrpod-Token 支持的版本)——服务端 authMiddleware 优先
        # 看 X-Sandrpod-Token,fallback 到 Authorization。
        # 见 docs/MCP_AUTH_HEADER_CONFLICT_FIX.md。
        headers: dict[str, str] = {}
        if self._api_token:
            headers["X-Sandrpod-Token"] = self._api_token
            headers["Authorization"] = f"Bearer {self._api_token}"
        # timeout=None: 由调用方在每个请求上动态设置
        return httpx.Client(base_url=self._base_url, headers=headers, timeout=None)

    # ------------------------------------------------------------------ #
    # MCP transport bridge — see docs/MCP_BRIDGE.md                       #
    # ------------------------------------------------------------------ #

    def mcp_url(self) -> str:
        """Return the URL of the sandbox's MCP transport bridge endpoint.

        The bridge runs inside every sandbox's toolbox (poder container or a
        bare ``sandrpod-agent``) and aggregates the stdio/remote MCP servers
        defined in the sandbox's ``mcp.json`` into a single Streamable-HTTP MCP
        endpoint. Manage that server set with :meth:`mcp_add` / :meth:`mcp_rm` /
        :meth:`mcp_ls` / :meth:`mcp_tools`. Hand this URL to any MCP-compatible
        client (e.g. ``langchain-mcp-adapters``).

        Example::

            from langchain_mcp_adapters.client import MultiServerMCPClient

            sb = SandrPodSandbox(sandbox_name="my-laptop")
            client = MultiServerMCPClient({
                "personal": {"url": sb.mcp_url(), "transport": "streamable_http"},
            })
            tools = await client.get_tools()
        """
        return f"{self._base_url}/api/v1/sandboxes/{self._q_name()}/mcp"

    def mcp_manifest_url(self) -> str:
        """URL of the bridge's introspection endpoint.

        ``GET`` returns a JSON payload listing every loaded MCP server with
        its state and tool count. Useful for health checks before opening
        an MCP session, or for surfacing "what tools are available" in a UI.
        """
        return f"{self._base_url}/api/v1/sandboxes/{self._q_name()}/mcp/manifest"

    _DEFAULT_MCP_CONFIG = "/workspace/.sandrpod/mcp.json"

    def mcp_manifest(self) -> dict:
        """Live MCP manifest: aggregated servers, each one's state and tool_count, and config_path.

        ``GET /mcp/manifest``, valid for both poder and agent sandboxes. When
        the agent guards ``/mcp`` with ``--mcp-token``, that token is sent as
        ``Authorization: Bearer`` — the server authenticates with
        X-Sandrpod-Token and passes this header through untouched.
        """
        headers = {}
        if self._mcp_token:
            headers["Authorization"] = f"Bearer {self._mcp_token}"
        resp = self._http.get(
            f"/api/v1/sandboxes/{self._q_name()}/mcp/manifest",
            headers=headers,
            timeout=self._FILE_HTTP_TIMEOUT,
        )
        resp.raise_for_status()
        return resp.json()

    def mcp_tools(self) -> list[dict]:
        """List the live aggregated MCP servers, with state, tool_count and last_error."""
        return self.mcp_manifest().get("servers", [])

    def _mcp_config_path(self, override: str | None = None) -> str:
        """mcp.json 路径：override > manifest.config_path > 按 substrate 猜默认。

        优先用 bridge 自报的绝对路径(精确)。旧 bridge 不报时按 substrate 回退：
        poder(容器)沙箱用 /workspace/.sandrpod/mcp.json,direct agent(本机)
        用 ~/.sandrpod/mcp.json(agent 的 DefaultConfigPath)。
        """
        if override:
            return override
        try:
            path = self.mcp_manifest().get("config_path")
            if path:
                return path
        except Exception:  # noqa: BLE001 — best-effort discovery, fall back below
            pass
        try:
            resp = self._http.get(
                f"/api/v1/sandboxes/{self._q_name()}",
                timeout=self._FILE_HTTP_TIMEOUT,
            )
            if resp.is_success and str(resp.json().get("proxy_url", "")).startswith("direct://"):
                return os.path.expanduser("~/.sandrpod/mcp.json")
        except Exception:  # noqa: BLE001 — best-effort; fall back to the poder default
            pass
        return self._DEFAULT_MCP_CONFIG

    def _read_mcp_config(self, config_path: str) -> dict:
        resp = self._http.get(
            self._toolbox_url("files/download"),
            params={"path": config_path},
            timeout=self._FILE_HTTP_TIMEOUT,
        )
        if resp.status_code == 404:
            return {"mcpServers": {}}
        if not resp.is_success:
            # An auth failure, a tunnel error or a 5xx is NOT an empty config:
            # mcp_add() writes the merged result back, so treating it as empty
            # would wipe every server the user had configured.
            resp.raise_for_status()
        text = resp.text.strip()
        if not text:
            return {"mcpServers": {}}
        cfg = json.loads(text)
        if not isinstance(cfg.get("mcpServers"), dict):
            cfg = {**cfg, "mcpServers": {}}
        return cfg

    def _write_mcp_config(self, config_path: str, cfg: dict) -> None:
        dir_path, filename = _split_dir_basename(config_path)
        if dir_path:
            # Upload treats an existing directory as "place the file here" and
            # a missing one as "write the file at this exact path": without
            # this the JSON became a regular file named ".sandrpod", and the
            # directory could never be created afterwards.
            err = self._mkdir_p(dir_path)
            if err:
                raise RuntimeError(f"cannot create {dir_path}: {err}")
        resp = self._http.post(
            self._toolbox_url("files/upload"),
            params={"path": dir_path},
            files={"file": (filename, json.dumps(cfg, indent=2).encode(), "application/octet-stream")},
            timeout=self._FILE_HTTP_TIMEOUT,
        )
        resp.raise_for_status()

    def mcp_ls(self, *, config_path: str | None = None) -> dict:
        """The MCP servers configured in the sandbox (reads mcp.json). Returns ``{name: server_config}``."""
        path = self._mcp_config_path(config_path)
        return self._read_mcp_config(path).get("mcpServers", {})

    def mcp_add(
        self,
        name: str,
        *,
        command: str | None = None,
        args: list[str] | None = None,
        url: str | None = None,
        env: dict[str, str] | None = None,
        headers: dict[str, str] | None = None,
        transport: str | None = None,
        config_path: str | None = None,
    ) -> None:
        """Add an MCP server to the sandbox's native bridge (edits mcp.json; the bridge hot-reloads).

        stdio ::

            sb.mcp_add("exa", command="npx", args=["-y", "exa-mcp-server"],
                       env={"EXA_API_KEY": "…"})

        remote ::

            sb.mcp_add("gh", url="https://api.githubcopilot.com/mcp/",
                       headers={"Authorization": "Bearer …"})
        """
        entry: dict = {}
        if url:
            entry["url"] = url
            if transport:
                entry["type"] = transport
            if headers:
                entry["headers"] = dict(headers)
        elif command:
            entry["command"] = command
            if args:
                entry["args"] = list(args)
        else:
            raise ValueError("mcp_add: 需要 command (stdio) 或 url (remote)")
        if env:
            entry["env"] = dict(env)
        path = self._mcp_config_path(config_path)
        cfg = self._read_mcp_config(path)
        servers = {**cfg.get("mcpServers", {}), name: entry}
        self._write_mcp_config(path, {**cfg, "mcpServers": servers})

    def mcp_rm(self, name: str, *, config_path: str | None = None) -> bool:
        """Remove an MCP server. Returns whether it existed and was removed."""
        path = self._mcp_config_path(config_path)
        cfg = self._read_mcp_config(path)
        if name not in cfg.get("mcpServers", {}):
            return False
        servers = {k: v for k, v in cfg["mcpServers"].items() if k != name}
        self._write_mcp_config(path, {**cfg, "mcpServers": servers})
        return True

    def _q_name(self) -> str:
        """The sandbox name escaped for one URL path segment."""
        return urllib.parse.quote(self._sandbox_name, safe="")

    def _toolbox_url(self, sub_path: str) -> str:
        """构造通过 API Server 代理到 Toolbox 的 URL。

        例：sub_path="files/download" →
            "/api/v1/sandboxes/{name}/toolbox/files/download"
        """
        return f"/api/v1/sandboxes/{self._q_name()}/toolbox/{sub_path.lstrip('/')}"

    # ------------------------------------------------------------------ #
    # BaseSandbox interface — identity & execute                           #
    # ------------------------------------------------------------------ #

    @property
    def id(self) -> str:
        """The sandbox name, used as the unique identifier."""
        return self._sandbox_name

    def execute(
        self,
        command: str,
        *,
        timeout: int | None = None,
    ) -> ExecuteResponse:
        """Run a shell command in the sandbox, blocking until it finishes.

        Each command runs in its own bash / PowerShell process, so there is no
        persistent shell state. To keep a working directory or environment
        variable across steps, chain the commands with ``&&`` (POSIX) or ``;``
        (PowerShell), or run a script that carries the state itself.

        Args:
            command: The shell command.
            timeout: Seconds to wait. ``None`` uses the default_timeout given
                at construction.
        """
        effective_timeout = timeout if timeout is not None else self._default_timeout

        try:
            resp = self._http.post(
                "/api/v1/sandboxes/execute",
                params={"sandbox": self._sandbox_name},
                json={
                    "language": "bash",
                    "code": command,
                    "timeout": effective_timeout,
                },
                # HTTP 层超时应略大于执行超时，给网络/解析留余量
                timeout=effective_timeout + self._HTTP_BUFFER_SECS,
            )
        except httpx.TimeoutException:
            return ExecuteResponse(
                output=f"Command timed out after {effective_timeout} seconds",
                exit_code=124,
            )
        except httpx.RequestError as exc:
            return ExecuteResponse(
                output=f"Request error: {exc}",
                exit_code=1,
            )

        if not resp.is_success:
            return ExecuteResponse(
                output=f"Proxy error {resp.status_code}: {resp.text[:400]}",
                exit_code=1,
            )

        data = resp.json()
        stdout: str = data.get("stdout") or ""
        stderr: str = data.get("stderr") or ""
        exit_code: int | None = data.get("exit_code")

        # The protocol asks for combined output. stderr is marked so the model
        # can tell a warning from the command's result, and dropping it on
        # success would hide deprecation notices and partial failures.
        output = stdout
        if stderr.strip():
            if stdout or exit_code != 0:
                output = stdout + f"\n<stderr>{stderr.strip()}</stderr>"
            else:
                output = stderr

        return ExecuteResponse(output=output, exit_code=exit_code)

    # ------------------------------------------------------------------ #
    # File transfer — download_files / upload_files                       #
    # ------------------------------------------------------------------ #

    def download_files(
        self,
        paths: list[str],
    ) -> list[FileDownloadResponse]:
        """Download files from the sandbox.

        Paths must be POSIX-absolute (``/foo``) or Windows
        drive-qualified. Whether the read is permitted is decided by
        the sandbox's permission gate.

        Args:
            paths: Absolute file paths inside the sandbox.
        """
        results: list[FileDownloadResponse] = []
        for path in paths:
            if not _is_valid_path(path):
                results.append(
                    FileDownloadResponse(path=path, content=None, error="invalid_path")
                )
                continue

            try:
                resp = self._http.get(
                    self._toolbox_url("files/download"),
                    params={"path": path},
                    timeout=self._FILE_HTTP_TIMEOUT,
                )
            except httpx.RequestError:
                results.append(
                    FileDownloadResponse(
                        path=path, content=None, error="permission_denied"
                    )
                )
                continue

            results.append(self._parse_download_response(path, resp))
        return results

    @staticmethod
    def _parse_download_response(
        path: str, resp: httpx.Response,
    ) -> FileDownloadResponse:
        if resp.status_code == 404 or (
            not resp.is_success and "no such file" in resp.text.lower()
        ):
            return FileDownloadResponse(
                path=path, content=None, error="file_not_found",
            )
        if not resp.is_success and "is a directory" in resp.text.lower():
            return FileDownloadResponse(
                path=path, content=None, error="is_directory",
            )
        if resp.is_success:
            return FileDownloadResponse(
                path=path, content=resp.content, error=None,
            )
        return FileDownloadResponse(
            path=path, content=None, error="permission_denied",
        )

    def upload_files(
        self,
        files: list[tuple[str, bytes]],
    ) -> list[FileUploadResponse]:
        """Upload files to the sandbox.

        Each file is POSTed as its own multipart request to
        ``/files/upload`` and overwrites any existing file.
        :func:`_split_dir_basename` splits dir/basename in a cross-platform
        way, avoiding the bug where ``posixpath`` treats an entire Windows
        path as the basename.

        Args:
            files: ``[(absolute path, contents), …]``.
        """
        return [
            FileUploadResponse(
                path=path,
                error=(
                    "invalid_path"
                    if not _is_valid_path(path) or not _split_dir_basename(path)[1]
                    else "permission_denied"
                    if self._put_file(path, content) is not None
                    else None
                ),
            )
            for path, content in files
        ]

    def _put_file(self, path: str, content: bytes) -> str | None:
        """Create or replace one file, creating missing parents.

        Returns:
            An error description, or ``None`` on success.
        """
        dir_path, filename = _split_dir_basename(path)
        # The protocol makes upload responsible for the parent path: a caller
        # writing into a directory that does not exist yet is normal, and the
        # toolbox would take the missing directory for the file's own name.
        if dir_path:
            mkdir_err = self._mkdir_p(dir_path)
            if mkdir_err is not None:
                return f"cannot create parent directory '{dir_path}': {mkdir_err}"
        try:
            resp = self._http.post(
                self._toolbox_url("files/upload"),
                params={"path": dir_path},
                files={"file": (filename, content, "application/octet-stream")},
                timeout=self._FILE_HTTP_TIMEOUT,
            )
        except httpx.RequestError as exc:
            return f"request error: {exc}"
        if resp.is_success:
            return None
        return f"server returned {resp.status_code}: {resp.text[:200]}"

    # ------------------------------------------------------------------ #
    # High-level file operations — ls / read / write / edit / grep / glob #
    # ------------------------------------------------------------------ #

    def ls(self, path: str) -> LsResult:
        """List a directory via the toolbox's ``GET /files``.

        Response shape: ``{"path": "...", "files": [{"name", "path", "is_dir", "size"}]}``.
        """
        if not _is_valid_path(path):
            return LsResult(error=f"Invalid path: {path}")
        return self._list_dir(path)

    def _list_dir(self, path: str) -> LsResult:
        """List a directory; an empty path is the sandbox's work_dir."""
        try:
            resp = self._http.get(
                self._toolbox_url("files"),
                params={"path": path},
                timeout=self._FILE_HTTP_TIMEOUT,
            )
        except httpx.RequestError as exc:
            return LsResult(error=f"Request error: {exc}")

        if not resp.is_success:
            return LsResult(
                error=f"Server error {resp.status_code}: {resp.text[:200]}"
            )

        try:
            data = resp.json() or {}
        except ValueError as exc:
            return LsResult(error=f"Invalid response: {exc}")

        entries: list[FileInfo] = []
        for item in (data.get("files") or []):
            entry: FileInfo = {"path": item.get("path", "")}
            if "is_dir" in item:
                entry["is_dir"] = item["is_dir"]
            if "size" in item:
                entry["size"] = item["size"]
            entries.append(entry)
        return LsResult(entries=entries)

    def read(
        self,
        file_path: str,
        offset: int = 0,
        limit: int = 2000,
    ) -> ReadResult:
        """Read a file: ``GET /files/download`` for the whole file, then slice lines client-side.

        On paging: the toolbox has no native offset/limit endpoint, so the
        whole file is fetched and sliced here. The cost is one full transfer
        on first access; for the usual LLM editing case — code and documents
        of tens to hundreds of KB — that is acceptable.

        The window metadata (``total_lines``, ``next_offset``…) is what tells
        the model there is more to read, so every text page carries it. Line
        endings are normalised to LF and the page has no trailing newline, as
        in BaseSandbox.

        Binary files (those that fail UTF-8 decoding) come back base64-encoded
        and unpaged.
        """
        if not _is_valid_path(file_path):
            return ReadResult(error=f"Invalid path: {file_path}")

        try:
            resp = self._http.get(
                self._toolbox_url("files/download"),
                params={"path": file_path},
                timeout=self._FILE_HTTP_TIMEOUT,
            )
        except httpx.RequestError as exc:
            return ReadResult(error=f"File '{file_path}': request error: {exc}")

        if resp.status_code == 404 or (
            not resp.is_success and "no such file" in resp.text.lower()
        ):
            return ReadResult(error=f"File '{file_path}': not found")
        if not resp.is_success:
            return ReadResult(
                error=f"File '{file_path}': server error {resp.status_code}: "
                f"{resp.text[:200]}"
            )

        raw = resp.content

        # 二进制文件：base64 不分页（与 BaseSandbox.read 行为一致）
        try:
            text = raw.decode("utf-8")
        except UnicodeDecodeError:
            if len(raw) > MAX_BINARY_BYTES:
                # Same cap and message as BaseSandbox: base64 of a large binary
                # is both useless to a model and enough to blow a transport.
                return ReadResult(
                    error=f"File '{file_path}': Binary file exceeds maximum "
                    f"preview size of {MAX_BINARY_BYTES} bytes"
                )
            return ReadResult(
                file_data=FileData(
                    content=base64.b64encode(raw).decode("ascii"),
                    encoding="base64",
                )
            )

        if not text:
            return ReadResult(file_data=FileData(content="", encoding="utf-8"))

        lines = text.replace("\r\n", "\n").replace("\r", "\n").split("\n")
        if lines[-1] == "":
            lines.pop()
        total = len(lines)
        # Unlimited is expressed by limit=None; an explicit 0 means zero lines.
        offset, limit = normalize_read_bounds(offset, total if limit is None else limit)
        if limit == 0:
            return ReadResult(
                file_data=FileData(content="", encoding="utf-8"),
                no_lines_requested=True,
            )
        if offset >= total:
            return ReadResult(
                error=f"File '{file_path}': Line offset {offset} exceeds file "
                f"length ({total} lines)"
            )

        page = lines[offset : offset + limit]
        content = "\n".join(page)
        returned = len(page)

        # 单次输出上限保护
        encoded = content.encode("utf-8")
        cap = MAX_OUTPUT_BYTES - len(TRUNCATION_MSG.encode("utf-8"))
        if len(encoded) > cap:
            shown = encoded[:cap].decode("utf-8", errors="ignore")
            # Resume after the last line shown whole, so none is skipped. When
            # even the first does not fit, advance by one to keep progressing.
            returned = shown.count("\n") or 1
            content = shown + TRUNCATION_MSG

        end = offset + returned
        return ReadResult(
            file_data=FileData(content=content, encoding="utf-8"),
            total_lines=total,
            start_line=offset + 1,
            end_line=end,
            next_offset=end if end < total else None,
        )

    def write(
        self,
        file_path: str,
        content: str,
    ) -> WriteResult:
        """Write a file, creating it or replacing it entirely.

        deepagents 0.7 made this the contract, and tells the model so in the
        ``write_file`` description. (Before 0.7 an existing path was an error,
        and langchain-tests 1.2.0 still checks for that.) Missing parent
        directories are created.
        """
        if not _is_valid_path(file_path) or not _split_dir_basename(file_path)[1]:
            return WriteResult(error=f"Invalid path: {file_path}")
        err = self._put_file(file_path, content.encode("utf-8"))
        if err is not None:
            return WriteResult(error=f"Failed to write file '{file_path}': {err}")
        return WriteResult(path=file_path)

    def _file_exists(self, file_path: str) -> bool:
        """通过 ``GET /files/info`` 判断目标是否存在。

        Only 404 means "absent". A permission error or a broken tunnel used to
        return False as well, and ``delete()`` then reported "File not found"
        for a file that may well exist. Those errors propagate.
        """
        resp = self._http.get(
            self._toolbox_url("files/info"),
            params={"path": file_path},
            timeout=self._FILE_HTTP_TIMEOUT,
        )
        if resp.status_code == 404:
            return False
        resp.raise_for_status()
        return True

    def _mkdir_p(self, dir_path: str) -> str | None:
        """通过 ``POST /files/folder`` 创建目录树（幂等）。

        Returns:
            错误描述（失败）或 ``None``（成功）。
        """
        try:
            resp = self._http.post(
                self._toolbox_url("files/folder"),
                params={"path": dir_path},
                timeout=self._FILE_HTTP_TIMEOUT,
            )
        except httpx.RequestError as exc:
            return f"request error: {exc}"
        if resp.is_success:
            return None
        return f"server returned {resp.status_code}: {resp.text[:200]}"

    def delete(self, file_path: str) -> DeleteResult:
        """Delete a file or directory natively, via the toolbox's ``DELETE /files/delete``.

        Overrides :class:`BaseSandbox`, which shells out to
        ``execute("rm -rf …")``. Going through the file API means the request
        passes the sandbox's *file* permission gate rather than its command
        gate, and no shell is spawned. Directories are removed recursively.

        Contract-aligned with deepagents: a missing path returns a not-found
        error. The sandbox's ``/files/delete`` uses ``os.RemoveAll``, which is
        idempotent and does not fail on a missing path, so existence is
        checked first with ``GET /files/info`` to match the contract. A broken
        symlink is a known edge-case difference.
        """
        if not _is_valid_path(file_path):
            return DeleteResult(error=f"Invalid path: {file_path}")
        try:
            exists = self._file_exists(file_path)
        except httpx.HTTPError as exc:
            return DeleteResult(error=f"Failed to check '{file_path}': {exc}")
        if not exists:
            return DeleteResult(error=f"File not found: '{file_path}'")
        try:
            resp = self._http.delete(
                self._toolbox_url("files/delete"),
                params={"path": file_path},
                timeout=self._FILE_HTTP_TIMEOUT,
            )
        except httpx.RequestError as exc:
            return DeleteResult(
                error=f"Failed to delete '{file_path}': request error: {exc}"
            )
        if resp.is_success:
            return DeleteResult(path=file_path)
        return DeleteResult(
            error=f"Failed to delete '{file_path}': "
            f"server returned {resp.status_code}: {resp.text[:200]}"
        )

    def edit(
        self,
        file_path: str,
        old_string: str,
        new_string: str,
        replace_all: bool = False,  # noqa: FBT001, FBT002
    ) -> EditResult:
        """Edit a file: download, replace the string client-side, upload the result.

        Semantics match BaseSandbox.edit:
          - with replace_all=False, more than one match is an error
          - zero matches reports "String not found"
          - two passes, as-is then CRLF-normalised, preserving the file's own
            line endings

        Note: BaseSandbox uses ``_edit_via_upload``, uploading the old and new
        strings as temp files so a server-side script can replace in place and
        the source never leaves the sandbox. This implementation takes the
        simpler download/upload round trip — the bytes traverse the API server
        proxy either way, so there is no additional exposure, and it decouples
        the behaviour from the platform entirely.
        """
        if not _is_valid_path(file_path):
            return EditResult(error=f"Invalid path: {file_path}")

        # 1. download 当前内容
        dls = self.download_files([file_path])
        if not dls:
            return EditResult(error="Download returned no response")
        dl = dls[0]
        if dl.error == "file_not_found":
            return EditResult(error=f"Error: File '{file_path}' not found")
        if dl.error:
            return EditResult(
                error=f"Error reading file '{file_path}': {dl.error}"
            )
        if dl.content is None:
            return EditResult(error=f"Error: empty content for '{file_path}'")

        # 2. 解码（必须是 UTF-8 文本；二进制不支持 edit）
        try:
            text = dl.content.decode("utf-8")
        except UnicodeDecodeError:
            return EditResult(
                error=f"Error: File '{file_path}' is not a text file"
            )

        # 3. 字符串替换 + 行尾兼容
        new_text, count = _try_replace(text, old_string, new_string, replace_all)
        if count == 0:
            return EditResult(
                error=f"Error: String not found in file: '{old_string}'"
            )
        if not replace_all and count > 1:
            return EditResult(
                error=f"Error: String '{old_string}' appears multiple times "
                f"in '{file_path}'. Use replace_all=True to replace all occurrences."
            )

        # 4. upload 覆盖（不走 write() 的存在性 preflight，因为本来就要覆盖）
        ups = self.upload_files([(file_path, new_text.encode("utf-8"))])
        if not ups:
            return EditResult(error="Upload returned no response")
        u = ups[0]
        if u.error:
            return EditResult(
                error=f"Error writing edited file '{file_path}': {u.error}"
            )

        return EditResult(path=file_path, occurrences=count)

    def grep(
        self,
        pattern: str,
        path: str | None = None,
        glob: str | None = None,
        *,
        max_count: int | None = None,
        ignore_case: bool = False,
    ) -> GrepResult:
        """Search a directory for lines containing pattern, via the toolbox's ``GET /files/find``.

        Args:
            pattern:     A literal substring — not a regular expression.
            path:        Search root; defaults to the sandbox's work_dir.
            glob:        Optional file filter. ``*.py`` matches basenames at any
                         depth, ``src/**/*.py`` paths relative to the root.
            max_count:   Total cap on matches. Hitting it, or the toolbox's own
                         cap, sets ``truncated``.
            ignore_case: Match case-insensitively.

        Directories named in ``grep_exclude_dirs`` (``.git`` by default) are
        skipped below the root.
        """
        params: dict[str, Any] = {
            "path": path if path is not None else ".",
            "pattern": pattern,
            "detail": "true",
            "exclude_dir": list(self.grep_exclude_dirs),
        }
        if glob:
            params["glob"] = glob
        if ignore_case:
            params["ignore_case"] = "true"
        if max_count is not None:
            params["max_count"] = max(max_count, 1)

        try:
            resp = self._http.get(
                self._toolbox_url("files/find"),
                params=params,
                timeout=self._FILE_HTTP_TIMEOUT,
            )
        except httpx.RequestError as exc:
            return GrepResult(error=f"Request error: {exc}")

        if not resp.is_success:
            return GrepResult(
                error=f"Server error {resp.status_code}: {resp.text[:200]}"
            )

        try:
            data = resp.json()
        except ValueError as exc:
            return GrepResult(error=f"Invalid response: {exc}")

        if isinstance(data, dict):
            items, truncated = data.get("matches") or [], bool(data.get("truncated"))
        else:
            # A toolbox older than `detail` answers with a bare array and has
            # ignored every filter above.
            if ignore_case:
                return GrepResult(
                    error="Case-insensitive search needs a newer toolbox than "
                    "this sandbox runs. Search again with ignore_case=false."
                )
            items = data or []
            truncated = len(items) >= _LEGACY_FIND_CAP
            try:
                items, partial = self._filter_legacy_matches(items, path, glob)
            except InvalidGlobPatternError as exc:
                return GrepResult(error=str(exc))
            truncated = truncated or partial

        if max_count is not None and len(items) > max_count:
            items, truncated = items[: max(max_count, 0)], True
        matches: list[GrepMatch] = [
            {
                "path": item.get("file", ""),
                "line": int(item.get("line", 0)),
                "text": item.get("content", ""),
            }
            for item in items
        ]
        return GrepResult(matches=matches, truncated=truncated)

    def _filter_legacy_matches(
        self, items: list[dict[str, Any]], path: str | None, glob: str | None
    ) -> tuple[list[dict[str, Any]], bool]:
        """Apply the glob and directory exclusions an older toolbox ignored.

        Returns:
            The surviving matches, and whether the filter itself was incomplete.
        """
        root = (path or "").replace("\\", "/")
        excluded = set(self.grep_exclude_dirs)

        def included_dir(file: str) -> bool:
            dirs = file.replace("\\", "/").removeprefix(root).split("/")[:-1]
            return excluded.isdisjoint(dirs)

        items = [i for i in items if included_dir(i.get("file", ""))]
        if not glob or not items:
            return items, False
        if "/" not in glob:
            matches = compile_grep_include_glob(glob)
            return [
                i for i in items if matches(_split_dir_basename(i.get("file", ""))[1])
            ], False
        # A path glob is relative to the root as the toolbox resolved it, which
        # the matches alone do not reveal; the walk reports the same paths.
        listed = self.glob(glob, path)
        if listed.error:
            raise InvalidGlobPatternError(listed.error)
        files = {m["path"] for m in listed.matches or []}
        return [i for i in items if i.get("file") in files], listed.truncated

    def glob(self, pattern: str, path: str | None = None) -> GlobResult:
        """Find files by glob, via the toolbox's ``GET /files/search``.

        Follows the deepagents contract: ``*.py`` matches at any depth,
        ``src/**/*.py`` matches relative to the root, only regular files are
        returned, and an incomplete result says so in ``truncated``.

        Args:
            pattern: The glob.
            path:    Search root; defaults to the sandbox's work_dir.
        """
        try:
            resp = self._http.get(
                self._toolbox_url("files/search"),
                params={"path": path or "", "pattern": pattern, "recursive": "true"},
                timeout=self._FILE_HTTP_TIMEOUT,
            )
        except httpx.RequestError as exc:
            return GlobResult(error=f"Request error: {exc}")

        if not resp.is_success:
            return GlobResult(
                error=f"Server error {resp.status_code}: {resp.text[:200]}"
            )

        try:
            data = resp.json() or {}
        except ValueError as exc:
            return GlobResult(error=f"Invalid response: {exc}")

        if not data.get("recursive"):
            # An older toolbox ignored `recursive` and matched one level only,
            # which would read as "no such file". Walk the tree instead.
            return self._glob_by_walking(pattern, path or "")
        return GlobResult(
            matches=[{"path": fp, "is_dir": False} for fp in data.get("files") or []],
            truncated=bool(data.get("truncated")),
            truncation_reason=data.get("truncation_reason"),
        )

    def _glob_by_walking(self, pattern: str, root: str) -> GlobResult:
        """Glob for a toolbox without recursive search, one listing per directory."""
        try:
            matches = compile_grep_include_glob(pattern)
        except InvalidGlobPatternError as exc:
            return GlobResult(error=str(exc))

        deadline = time.monotonic() + _WALK_TIME_BUDGET
        found: list[FileInfo] = []
        unreadable = False
        pending = [(root, "")]
        while pending:
            directory, prefix = pending.pop()
            if time.monotonic() > deadline or len(found) >= _WALK_MAX_MATCHES:
                return GlobResult(
                    matches=found, truncated=True, truncation_reason="budget"
                )
            listing = self._list_dir(directory)
            if listing.error:
                if not prefix:
                    return GlobResult(error=listing.error)
                unreadable = True
                continue
            for entry in listing.entries or []:
                full = entry["path"]
                rel = prefix + _split_dir_basename(full)[1]
                if entry.get("is_dir"):
                    if full not in _WALK_PRUNE_AT_ROOT:
                        pending.append((full, rel + "/"))
                elif matches(rel):
                    found.append({"path": full, "is_dir": False})
        found.sort(key=lambda info: info["path"])
        return GlobResult(
            matches=found,
            truncated=unreadable,
            truncation_reason="unreadable" if unreadable else None,
        )

    # BaseSandbox overrides these six to run scripts through aexecute(), which
    # would bypass every method above whenever the agent runs async (ainvoke,
    # LangGraph server): no file permission gate, and a python3 the sandbox may
    # not have. The protocol's own versions call the sync methods in a thread.
    als = BackendProtocol.als
    aread = BackendProtocol.aread
    awrite = BackendProtocol.awrite
    aedit = BackendProtocol.aedit
    agrep = BackendProtocol.agrep
    aglob = BackendProtocol.aglob

    # ------------------------------------------------------------------
    # Egress policy
    # ------------------------------------------------------------------
    #
    # deepagents has no notion of egress: `SandboxBackendProtocol` is files plus
    # a shell, and `SandboxProvider.get_or_create(**kwargs)` explicitly rejects
    # unknown keywords, so nothing upstream will ever call these. They exist for
    # the two humans in the loop — the operator who shapes the deployment, and
    # the agent author who wants a single run to be narrower than the
    # deployment's default. An agent cannot widen what it was given: the server
    # validates, and the policy belongs to the sandbox record.

    def get_egress(self) -> dict[str, Any]:
        """The sandbox's egress policy (``None`` when unconfigured)."""
        resp = self._http.get(
            f"/api/v1/sandboxes/{self._q_name()}/egress",
            timeout=self._FILE_HTTP_TIMEOUT,
        )
        resp.raise_for_status()
        return resp.json().get("policy")

    def set_egress(self, policy: dict[str, Any]) -> dict[str, Any]:
        """Replace the egress policy. Applies to the next connection.

        `{}` is a policy that allows nothing; use :meth:`clear_egress` to go
        back to "unconfigured".
        """
        resp = self._http.put(
            f"/api/v1/sandboxes/{self._q_name()}/egress",
            json=policy,
            timeout=self._FILE_HTTP_TIMEOUT,
        )
        resp.raise_for_status()
        return resp.json().get("policy")

    def clear_egress(self) -> None:
        """Remove the policy (not the same as setting an empty one)."""
        resp = self._http.delete(
            f"/api/v1/sandboxes/{self._q_name()}/egress",
            timeout=self._FILE_HTTP_TIMEOUT,
        )
        resp.raise_for_status()

    # ------------------------------------------------------------------
    # Per-sandbox resource stats (toolbox /metrics)
    # ------------------------------------------------------------------
    def metrics(self) -> dict:
        """Live CPU, memory and disk usage for this sandbox.

        Returns {cpu_count, cpu_used_pct, mem_total, mem_used, disk_total, disk_used}.
        """
        resp = self._http.get(self._toolbox_url("metrics"), timeout=self._FILE_HTTP_TIMEOUT)
        resp.raise_for_status()
        return resp.json() or {}

    # ------------------------------------------------------------------
    # Stateful code interpreter (toolbox /code-interpreter/*)
    # ------------------------------------------------------------------
    def run_code(
        self,
        code: str,
        *,
        context: str | None = None,
        timeout: int | None = None,
    ) -> dict:
        """Run code in a **stateful** kernel; variables persist across calls in the same context.

        Returns ``{"stdout", "stderr", "text", "error"}``. Unlike
        :meth:`execute`, which starts a fresh process every time and keeps no
        state, run_code uses a persistent Python kernel in the Jupyter sense:
        set ``x = 1`` in one call and ``x + 1`` sees it in the next.
        """
        eff = timeout if timeout is not None else self._default_timeout
        body: dict = {"code": code}
        if context:
            body["context_id"] = context
        resp = self._http.post(
            self._toolbox_url("code-interpreter/execute"),
            json=body,
            timeout=eff + self._HTTP_BUFFER_SECS,
        )
        resp.raise_for_status()
        return resp.json() or {}

    def create_code_context(self, *, language: str = "python", cwd: str = "") -> dict:
        """Create a new stateful context with its own namespace. Returns {id, language, cwd}."""
        resp = self._http.post(
            self._toolbox_url("code-interpreter/contexts"),
            json={"language": language, "cwd": cwd},
            timeout=self._FILE_HTTP_TIMEOUT,
        )
        resp.raise_for_status()
        return resp.json() or {}

    def list_code_contexts(self) -> list[dict]:
        """List every stateful context."""
        resp = self._http.get(
            self._toolbox_url("code-interpreter/contexts"),
            timeout=self._FILE_HTTP_TIMEOUT,
        )
        resp.raise_for_status()
        return resp.json() or []

    def restart_code_context(self, context_id: str) -> None:
        """Restart a context's kernel, clearing its namespace but keeping the id."""
        resp = self._http.post(
            self._toolbox_url(f"code-interpreter/contexts/{context_id}/restart"),
            timeout=self._FILE_HTTP_TIMEOUT,
        )
        resp.raise_for_status()

    def remove_code_context(self, context_id: str) -> None:
        """Destroy a context and its kernel."""
        resp = self._http.delete(
            self._toolbox_url(f"code-interpreter/contexts/{context_id}"),
            timeout=self._FILE_HTTP_TIMEOUT,
        )
        resp.raise_for_status()

    # ------------------------------------------------------------------
    # Directory watch (toolbox /watch/*)
    # ------------------------------------------------------------------
    def watch_dir(self, path: str, *, recursive: bool = False) -> "WatchHandle":
        """Watch a directory. Returns a handle: ``get_new_events()`` polls for new events, ``stop()`` ends it.

        Also usable as a context manager: ``with sb.watch_dir("/x") as w: …``.
        """
        resp = self._http.post(
            self._toolbox_url("watch/create"),
            json={"path": path, "recursive": recursive},
            timeout=self._FILE_HTTP_TIMEOUT,
        )
        resp.raise_for_status()
        watcher_id = (resp.json() or {}).get("watcher_id", "")
        return WatchHandle(self, watcher_id)


class WatchHandle:
    """A polling handle for a directory watcher.

    ``get_new_events()`` returns the filesystem events accumulated since the
    last call; ``stop()`` ends the watch. Supports the context-manager
    protocol, stopping automatically on exit.
    """

    def __init__(self, sandbox: "SandrPodSandbox", watcher_id: str) -> None:
        self._sandbox = sandbox
        self._watcher_id = watcher_id
        self._closed = False

    def get_new_events(self) -> list[dict]:
        """The events accumulated since the last call, as ``[{"name", "type"}]``."""
        if self._closed:
            return []
        resp = self._sandbox._http.get(
            self._sandbox._toolbox_url("watch/events"),
            params={"id": self._watcher_id},
            timeout=self._sandbox._FILE_HTTP_TIMEOUT,
        )
        resp.raise_for_status()
        return (resp.json() or {}).get("events", []) or []

    def stop(self) -> None:
        """Stop the watcher. Idempotent."""
        if self._closed:
            return
        self._closed = True
        try:
            self._sandbox._http.post(
                self._sandbox._toolbox_url("watch/remove"),
                json={"watcher_id": self._watcher_id},
                timeout=self._sandbox._FILE_HTTP_TIMEOUT,
            )
        except Exception:
            pass

    def __enter__(self) -> "WatchHandle":
        return self

    def __exit__(self, *exc: object) -> None:
        self.stop()
