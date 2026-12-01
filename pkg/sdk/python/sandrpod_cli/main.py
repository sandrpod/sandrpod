# Copyright 2026 SandrPod Contributors
# CLI Main

import click
import requests
import sys
import os
import json
import shlex
import yaml
from pathlib import Path
from .client import CLIClient

# 配置文件路径
CONFIG_DIR = Path.home() / ".sandrpod-cli"
CONFIG_FILE = CONFIG_DIR / "config.yaml"

# 默认配置
DEFAULT_API_URL = "http://localhost:8080"


def load_egress_policy(source):
    """Read an egress policy from a file, "-" (stdin), or a JSON string.

    Returning None means "no policy configured", which is different from an
    empty object: `{}` is a policy that allows nothing (and, for a container
    sandbox, walls it off), while None leaves the sandbox unconfigured.
    """
    if source is None:
        return None
    try:
        if source == "-":
            raw = sys.stdin.read()
        elif os.path.exists(source):
            with open(source, "r", encoding="utf-8") as fh:
                raw = fh.read()
        else:
            raw = source  # allow inline JSON on the command line
        policy = json.loads(raw)
    except Exception as e:
        click.echo(f"Error: cannot read egress policy from {source}: {e}", err=True)
        sys.exit(1)
    if not isinstance(policy, dict):
        click.echo("Error: an egress policy is a JSON object (allowed_domains, …)", err=True)
        sys.exit(1)
    return policy


def merge_egress(base, allow_domains, deny_domains):
    """Fold --allow-domain/--deny-domain into a policy (or build one).

    The flags are sugar for the common case; a file still wins for anything
    richer (per-domain reasons, strict_allowlist), and the two compose: the
    flags are unioned into whatever the file said, keeping the file's order so
    a generated policy stays readable.
    """
    if not allow_domains and not deny_domains:
        return base
    policy = dict(base or {})
    for key, extra in (("allowed_domains", allow_domains), ("denied_domains", deny_domains)):
        if not extra:
            continue
        current = list(policy.get(key) or [])
        for entry in extra:
            if entry not in current:
                current.append(entry)
        policy[key] = current
    return policy


def load_config():
    """加载配置文件"""
    if CONFIG_FILE.exists():
        try:
            return yaml.safe_load(CONFIG_FILE.read_text()) or {}
        except Exception as e:
            click.echo(f"Warning: Failed to load config: {e}", err=True)
            return {}
    return {}


def save_config(config):
    """保存配置文件（含 API token，目录 0700、文件 0600）"""
    CONFIG_DIR.mkdir(parents=True, exist_ok=True, mode=0o700)
    try:
        os.chmod(CONFIG_DIR, 0o700)
    except OSError:
        pass
    fd = os.open(CONFIG_FILE, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as fh:
        fh.write(yaml.dump(config, default_flow_style=False))
    try:
        os.chmod(CONFIG_FILE, 0o600)
    except OSError:
        pass
    click.echo(f"Config saved to {CONFIG_FILE}")


def get_configured_api_url():
    """获取配置的 API URL，优先级：CLI参数 > 环境变量 > 配置文件"""
    # 1. 检查环境变量
    env_url = os.environ.get("SANDRPOD_API_URL")
    if env_url:
        return env_url

    # 2. 检查配置文件
    config = load_config()
    if config.get("api_url"):
        return config["api_url"]

    # 3. 返回默认值
    return DEFAULT_API_URL


def get_configured_token():
    """获取 API token，优先级：CLI参数 > 环境变量 > 配置文件"""
    env_token = os.environ.get("SANDRPOD_API_TOKEN")
    if env_token:
        return env_token
    config = load_config()
    return config.get("api_token")


def get_configured_mcp_token():
    """获取个人 MCP token（agent bridge 的共享密钥），优先级：环境变量 > 配置文件。

    仅用于 /mcp 相关调用（mcp tools/url），当员工机 agent 以 --mcp-token 启动、
    对 /mcp 面加了共享密钥时需要。它作为 Authorization: Bearer 透传给 agent 校验，
    与平台 token（X-Sandrpod-Token）互不冲突。
    """
    env_token = os.environ.get("SANDRPOD_MCP_TOKEN")
    if env_token:
        return env_token
    config = load_config()
    return config.get("mcp_token")


def save_config_api_url(url):
    """保存 API URL 到配置文件"""
    config = load_config()
    config["api_url"] = url
    save_config(config)


def save_config_token(token):
    """保存 token 到配置文件"""
    config = load_config()
    config["api_token"] = token
    save_config(config)


@click.group()
@click.version_option(package_name="sandrpod-cli", prog_name="sandrpod-cli")
@click.option("--api-url", default=None, help="API URL (overrides config)")
@click.option("--timeout", default=30, help="Request timeout")
@click.option("--mcp-token", default=None, help="Personal MCP token (shared secret for the agent bridge; or set SANDRPOD_MCP_TOKEN)")
@click.pass_context
def cli(ctx, api_url, timeout, mcp_token):
    """SandrPod CLI - Sandbox Management"""
    ctx.ensure_object(dict)
    # 如果没有传入 --api-url，使用配置的 URL
    if api_url is None:
        api_url = get_configured_api_url()
    token = get_configured_token()
    if mcp_token is None:
        mcp_token = get_configured_mcp_token()
    # Display names are workspace-scoped labels; the routing id is the global
    # key. Send the routing id on every operational request — the server still
    # accepts a display name for compatibility, but a client that mixes both
    # hits the toolbox sub-path ambiguity.
    ctx.obj["client"] = CLIClient(api_url=api_url, timeout=timeout, token=token,
                                  mcp_token=mcp_token, resolve_refs=True)


# ========== Config Commands ==========

@cli.group()
def config():
    """Manage CLI configuration (~/.sandrpod-cli/config.yaml)"""
    pass


@config.command(name="view")
def config_view():
    """Show current configuration"""
    url = get_configured_api_url()
    token = get_configured_token()
    click.echo(f"API URL : {url}")
    if token:
        masked = token[:4] + "****" + token[-4:] if len(token) > 8 else "****"
        click.echo(f"Token   : {masked} (set)")
    else:
        click.echo("Token   : (not set)")
    click.echo(f"Config  : {CONFIG_FILE}")


@config.command(name="set-url")
@click.argument("url")
def config_set_url(url):
    """Set the API server URL"""
    save_config_api_url(url)
    click.echo(f"API URL set to: {url}")


@config.command(name="set-token")
@click.argument("token")
def config_set_token(token):
    """Set the API token"""
    save_config_token(token)
    masked = token[:4] + "****" + token[-4:] if len(token) > 8 else "****"
    click.echo(f"Token set: {masked}")


@config.command(name="unset-token")
def config_unset_token():
    """Remove the saved API token"""
    cfg = load_config()
    cfg.pop("api_token", None)
    save_config(cfg)
    click.echo("Token removed")


# ========== Sandbox Commands ==========

@cli.command(name="list")
@click.pass_context
def list_sandboxes(ctx):
    """List all sandboxes"""
    client = ctx.obj["client"]
    try:
        sandboxes = client.list_sandboxes()
        if not sandboxes:
            click.echo("No sandboxes found")
            return
        # Two names on purpose: the display name is the workspace-scoped label a
        # human recognises; the routing id is the immutable key operations use.
        click.echo(f"{'Name':<20} {'Routing ID':<22} {'State':<12} {'Provider':<10} {'Region':<12} {'Arch':<8} {'OS Version'}")
        click.echo("-" * 107)
        for sb in sandboxes:
            arch = sb.get("arch", "-")
            os_ver = sb.get("os_version", "-")
            display = sb.get("name") or "-"
            rid = sb.get("routing_id") or "-"
            click.echo(
                f"{display:<20} {rid:<22} {sb.get('state', 'N/A'):<12} "
                f"{sb.get('provider_type', 'N/A'):<10} {sb.get('region', 'N/A'):<12} "
                f"{arch:<8} {os_ver}"
            )
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@cli.command()
@click.argument("name")
@click.option("--region", default="local", help="Region")
@click.option("--provider", "--provider-type", "provider_type", default="local",
              help="Provider type: local, aws, aliyun, azure, gcp")
@click.option("--instance-type", default="", help="Instance type (optional)")
@click.option("--image", default="", help="Container image ID (optional, uses Poder default if omitted)")
@click.option("--poder", default=None, help="Target a specific Poder ID (bypasses the scheduler)")
@click.option("--ttl", default=0, help="Idle TTL in seconds; sandbox is auto-reaped after this much inactivity (0 = server default)")
@click.option("--cpu", default=0.0, help="CPU cores limit for the sandbox container (local/docker poders; 0 = unlimited)")
@click.option("--memory", default=0, help="Memory limit in MiB for the sandbox container (local/docker poders; 0 = unlimited)")
@click.option("--runtime", default="", type=click.Choice(["", "runc", "gvisor"]),
              help="Container runtime: runc (default) or gvisor (runsc; requires a capable worker)")
@click.option("--no-wait", is_flag=True, help="Return immediately with the job id instead of waiting for RUNNING")
@click.option("--egress-policy", metavar="FILE", default=None,
              help="Egress allow-list JSON (path, or - for stdin). Schema: allowed_domains, "
                   "denied_domains, denied_domain_reasons, strict_allowlist")
@click.option("--allow-domain", "allow_domains", multiple=True, metavar="HOST[:PORT]",
              help="Allow a destination (repeatable); merged into --egress-policy if both are given")
@click.option("--deny-domain", "deny_domains", multiple=True, metavar="HOST[:PORT]",
              help="Refuse a destination (repeatable)")
@click.option("--wait-timeout", default=900, help="Seconds to wait for the sandbox to reach RUNNING (default 900)")
@click.pass_context
def create(ctx, name, region, provider_type, instance_type, image, poder, ttl, cpu, memory,
           runtime, no_wait, wait_timeout, egress_policy, allow_domains, deny_domains):
    """Create a sandbox (waits for it to reach RUNNING; cloud provisioning can take minutes)"""
    import time as _time
    client = ctx.obj["client"]
    network = merge_egress(load_egress_policy(egress_policy), allow_domains, deny_domains)
    try:
        # --poder: create directly on a specific Poder (fast, returns a sandbox
        # record, not a scheduler job).
        if poder:
            sb = client.create_sandbox_on_poder(
                poder, name, region, provider_type, instance_type, image,
                network=network, runtime=runtime
            )
            click.echo(f"Sandbox:    {sb.get('name', name)}")
            if sb.get("routing_id"):
                click.echo(f"Routing ID: {sb.get('routing_id')}")
            click.echo(f"State:      {sb.get('state', 'N/A')}")
            click.echo(f"Poder ID:   {sb.get('poder_id', poder)}")
            click.echo(f"IP:         {sb.get('ip', 'N/A')}")
            return
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)

    # Scheduler path: ask for async creation (new servers return a job
    # immediately; old servers ignore the flag and block synchronously — if the
    # connection drops mid-way we just fall through to polling).
    job_id = None
    created = {}
    routing_id = name
    try:
        resp = client.create_sandbox(name, region, provider_type, instance_type, image,
                                     async_=True, ttl_seconds=ttl, cpu_cores=cpu,
                                     memory_mb=memory, network=network, runtime=runtime)
        job_id = resp.get("job_id")
        created = resp.get("sandbox", {}) or {}
        routing_id = created.get("routing_id") or name
        click.echo(f"Sandbox:    {created.get('name', name)}")
        click.echo(f"Routing ID: {routing_id}")
        click.echo(f"Job ID:     {job_id or 'N/A'}")
        click.echo(f"Status:     {resp.get('status', 'N/A')}")
    except requests.HTTPError as e:
        status = e.response.status_code if e.response is not None else 0
        if status == 409:
            click.echo(f"Error: sandbox '{name}' already exists in this workspace (HTTP 409).", err=True)
            sys.exit(1)
        if 400 <= status < 500 and status != 408:
            # Policy syntax, auth, quota: polling cannot fix any of these, and
            # a same-name 409 would otherwise "find" the OLD sandbox RUNNING and
            # report the failed create as success.
            click.echo(f"Error: {e}", err=True)
            sys.exit(1)
        # 408 / 5xx: the server may still be provisioning; keep polling.
        click.echo(f"(create request did not return cleanly: {e})", err=True)
        click.echo("Provisioning may still be running server-side; polling status...")
    except requests.RequestException as e:
        click.echo(f"(create response did not arrive: {e})", err=True)
        click.echo("Provisioning may still be running server-side; polling status...")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)

    if no_wait:
        click.echo(f"Tip: run `sandrpod-cli get {routing_id}` to check state")
        return

    # Poll until RUNNING / ERROR / timeout. Tolerate early 404s (record may
    # appear a moment later on older servers). Poll by routing id when the
    # create response gave us one; the display name is only a label.
    ref = routing_id
    deadline = _time.time() + wait_timeout
    last_state = None
    while _time.time() < deadline:
        _time.sleep(5)
        try:
            info = client.get_sandbox(ref)
            routing_id = info.get("routing_id") or routing_id
            ref = routing_id
            state = info.get("state")
        except Exception:
            state = None
        if state != last_state and state:
            click.echo(f"State:      {state}")
            last_state = state
        if state == "RUNNING":
            click.echo(f"Sandbox '{name}' is ready (routing id {routing_id})")
            return
        if state == "ERROR":
            msg = ""
            if job_id:
                try:
                    msg = client.get_job(job_id).get("error_message", "")
                except Exception:
                    pass
            click.echo(f"Error: sandbox entered ERROR state{': ' + msg if msg else ''}", err=True)
            sys.exit(1)
    click.echo(f"Error: timed out after {wait_timeout}s waiting for '{name}' (check `sandrpod-cli get {routing_id}`)", err=True)
    sys.exit(1)


@cli.command(name="get")
@click.argument("name")
@click.pass_context
def get_sandbox(ctx, name):
    """Get sandbox info"""
    client = ctx.obj["client"]
    try:
        sandbox = client.get_sandbox(name)
        click.echo(f"Name:          {sandbox.get('name')}")
        click.echo(f"Routing ID:    {sandbox.get('routing_id') or '-'}")
        click.echo(f"State:         {sandbox.get('state')}")
        click.echo(f"Region:        {sandbox.get('region')}")
        click.echo(f"Provider Type: {sandbox.get('provider_type')}")
        click.echo(f"Instance Type: {sandbox.get('instance_type')}")
        click.echo(f"Poder ID:      {sandbox.get('poder_id')}")
        if sandbox.get("runtime"):
            click.echo(f"Runtime:       {sandbox.get('runtime')}")
        click.echo(f"IP:            {sandbox.get('ip', 'N/A')}")
        if sandbox.get("arch"):
            click.echo(f"Arch:          {sandbox.get('arch')}")
        if sandbox.get("os"):
            click.echo(f"OS:            {sandbox.get('os')}")
        if sandbox.get("os_version"):
            click.echo(f"OS Version:    {sandbox.get('os_version')}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@cli.group()
def egress():
    """Egress allow-list of a sandbox (who it may reach, and why not)."""


@egress.command(name="get")
@click.argument("name")
@click.pass_context
def egress_get(ctx, name):
    """Show the egress policy (JSON; `null` means none is configured)."""
    client = ctx.obj["client"]
    try:
        out = client.get_egress(name)
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)
    policy = out.get("policy")
    if policy is None:
        click.echo(f"{name}: no egress policy configured")
        return
    click.echo(json.dumps(policy, indent=2, sort_keys=True))


@egress.command(name="set")
@click.argument("name")
@click.argument("policy_source", metavar="[FILE|-|JSON]", required=False)
@click.option("--allow-domain", "allow_domains", multiple=True, metavar="HOST[:PORT]")
@click.option("--deny-domain", "deny_domains", multiple=True, metavar="HOST[:PORT]")
@click.pass_context
def egress_set(ctx, name, policy_source, allow_domains, deny_domains):
    """Replace the egress policy: a file, `-` for stdin, inline JSON, or flags."""
    client = ctx.obj["client"]
    if policy_source is None and not allow_domains and not deny_domains:
        click.echo("Error: give a policy (FILE, -, or JSON) or at least one "
                   "--allow-domain/--deny-domain", err=True)
        sys.exit(1)
    policy = merge_egress(load_egress_policy(policy_source), allow_domains, deny_domains)
    try:
        out = client.set_egress(name, policy)
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)
    click.echo(f"Egress policy of '{name}' updated (applies to the next connection):")
    click.echo(json.dumps(out.get("policy"), indent=2, sort_keys=True))


@egress.command(name="clear")
@click.argument("name")
@click.option("--yes", "-y", is_flag=True, help="Do not ask for confirmation")
@click.pass_context
def egress_clear(ctx, name, yes):
    """Remove the policy, returning the sandbox to "unconfigured".

    Not the same as setting `{}`: an empty policy allows nothing.
    """
    client = ctx.obj["client"]
    if not yes:
        click.confirm(f"Remove the egress policy of '{name}'?", abort=True)
    try:
        client.clear_egress(name)
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)
    click.echo(f"Egress policy of '{name}' removed")


@cli.command()
@click.argument("name")
@click.pass_context
def env(ctx, name):
    """Show sandbox runtime environment info (arch, OS, shell, etc.)"""
    client = ctx.obj["client"]
    try:
        info = client.get_sandbox_env(name)
        click.echo(f"Arch:           {info.get('arch', 'N/A')}")
        click.echo(f"OS:             {info.get('os', 'N/A')}")
        click.echo(f"OS Version:     {info.get('os_version', 'N/A')}")
        click.echo(f"Kernel Version: {info.get('kernel_version', 'N/A')}")
        click.echo(f"Shell:          {info.get('shell', 'N/A')}")
        click.echo(f"Work Dir:       {info.get('work_dir', 'N/A')}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@cli.command()
@click.argument("names", nargs=-1, required=True)
@click.pass_context
def delete(ctx, names):
    """Delete one or more sandboxes (space-separated names)"""
    client = ctx.obj["client"]
    failed = []
    for name in names:
        try:
            rid = client.sandbox_id(name)
            client.delete_sandbox(rid)
            suffix = f" ({rid})" if rid != name else ""
            click.echo(f"Sandbox '{name}'{suffix} deleted")
        except Exception as e:
            click.echo(f"Error deleting '{name}': {e}", err=True)
            failed.append(name)
    if failed:
        sys.exit(1)


@cli.command()
@click.argument("name")
@click.pass_context
def start(ctx, name):
    """Start a sandbox"""
    client = ctx.obj["client"]
    try:
        client.start_sandbox(name)
        click.echo(f"Sandbox '{name}' started")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@cli.command()
@click.argument("name")
@click.pass_context
def stop(ctx, name):
    """Stop a sandbox"""
    client = ctx.obj["client"]
    try:
        client.stop_sandbox(name)
        click.echo(f"Sandbox '{name}' stopped")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@cli.command()
@click.argument("name")
@click.option("--tail", default="100", help="Tail lines")
@click.pass_context
def logs(ctx, name, tail):
    """Get sandbox logs"""
    client = ctx.obj["client"]
    try:
        logs = client.get_sandbox_logs(name, tail)
        click.echo(logs)
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@cli.command()
@click.argument("name")
@click.argument("code")
@click.option("--language", "-l", default="bash", help="Language (python, node, bash)")
@click.option("--timeout", default=30, help="Timeout in seconds")
@click.pass_context
def execute(ctx, name, code, language, timeout):
    """Execute code in a sandbox (default: bash)"""
    client = ctx.obj["client"]
    try:
        result = client.execute_code(name, language, code, timeout)
        if result.get("error"):
            click.echo(f"Error: {result.get('error')}", err=True)
            sys.exit(1)
        exit_code = result.get("exit_code", 0)
        if result.get("stdout"):
            click.echo(f"{result.get('stdout')}")
        # stderr is not only errors: git and curl print progress and warnings
        # there, and dropping it on a successful command hid them.
        if result.get("stderr"):
            click.echo(f"Stderr: {result.get('stderr')}", err=True)
        # Exit with what the command exited with, so `execute … && next-step`
        # means what it says. Reporting 0 for a failed remote command makes
        # every shell and CI conditional built on this silently wrong.
        if exit_code != 0:
            sys.exit(exit_code)
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@cli.command()
@click.argument("name")
@click.argument("code")
@click.option("--language", "-l", default="bash", help="Language (python, node, bash)")
@click.option("--timeout", default=30, help="Timeout in seconds")
@click.pass_context
def stream(ctx, name, code, language, timeout):
    """Execute code and stream output live as it is produced"""
    client = ctx.obj["client"]
    exit_code = 0
    try:
        for ev in client.stream_execute(name, language, code, timeout):
            kind, data = ev.get("event"), ev.get("data", "")
            if kind == "exit":
                try:
                    exit_code = int(data.strip())
                except ValueError:
                    pass
            elif kind == "error":
                click.echo(f"Error: {data}", err=True)
                exit_code = exit_code or 1
            else:  # stdout / stderr
                click.echo(data, err=(kind == "stderr"))
        if exit_code != 0:
            sys.exit(exit_code)
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@cli.command()
@click.argument("name")
@click.argument("port", type=int)
@click.argument("path", default="/")
@click.pass_context
def preview(ctx, name, port, path):
    """Fetch a web service running inside the sandbox (proxied via the tunnel)"""
    client = ctx.obj["client"]
    try:
        body = client.preview(name, port, path)
        click.echo(body.decode("utf-8", errors="replace"))
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@cli.command()
@click.argument("name")
@click.pass_context
def shell(ctx, name):
    """Open an interactive shell in the sandbox (PTY over WebSocket)"""
    try:
        import websocket  # websocket-client
    except ImportError:
        click.echo("Error: interactive shell needs 'websocket-client'.\n"
                   "  pip install websocket-client   (or: pip install 'sandrpod-cli[shell]')", err=True)
        sys.exit(1)
    import threading

    if sys.platform == "win32":
        # The interactive loop needs a POSIX terminal (termios raw mode and
        # select on stdin). Failing with a traceback helps nobody: say what
        # works instead.
        click.echo("Error: the interactive shell needs a POSIX terminal (macOS/Linux).\n"
                   "  On Windows use `sandrpod-cli execute` or `session exec`.", err=True)
        sys.exit(1)
    import termios
    import tty

    client = ctx.obj["client"]
    url = client.pty_url(name)
    header = []
    auth = client.auth_header()
    if auth:
        header.append(f"Authorization: {auth}")

    try:
        ws = websocket.create_connection(url, header=header, enable_multithread=True)
    except Exception as e:
        click.echo(f"Error: failed to open shell for '{name}': {e}", err=True)
        sys.exit(1)

    click.echo(f"Connected to '{name}'. Press Ctrl-] to exit.")
    old_attrs = None
    if sys.stdin.isatty():
        old_attrs = termios.tcgetattr(sys.stdin)
        tty.setraw(sys.stdin.fileno())

    stop = threading.Event()

    def pump_output():
        try:
            while not stop.is_set():
                data = ws.recv()
                if data is None or data == "":
                    break
                if isinstance(data, str):
                    data = data.encode("utf-8", errors="replace")
                sys.stdout.buffer.write(data)
                sys.stdout.buffer.flush()
        except Exception:
            pass
        finally:
            stop.set()

    reader = threading.Thread(target=pump_output, daemon=True)
    reader.start()
    try:
        while not stop.is_set():
            ch = sys.stdin.read(1)
            if not ch or ch == "\x1d":  # Ctrl-]
                break
            ws.send(ch)
    except (KeyboardInterrupt, Exception):
        pass
    finally:
        stop.set()
        try:
            ws.close()
        except Exception:
            pass
        if old_attrs is not None:
            termios.tcsetattr(sys.stdin, termios.TCSADRAIN, old_attrs)
        click.echo("\nShell closed.")


@cli.command()
@click.argument("name")
@click.option("--image", default="", help="Target image ref (repo:tag); default sandrpod-snapshot/<name>:latest")
@click.option("--timeout", default=600, show_default=True,
              help="Seconds to wait for the commit (and registry push) to finish")
@click.pass_context
def snapshot(ctx, name, image, timeout):
    """Commit the sandbox's current state to a new image (docker commit)"""
    client = ctx.obj["client"]
    try:
        res = client.snapshot(name, image, timeout=timeout)
        click.echo(f"Snapshot image: {res.get('image', 'N/A')}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


# ========== Observability & Code Interpreter ==========

@cli.command()
@click.argument("name")
@click.pass_context
def stats(ctx, name):
    """Show a sandbox's live CPU / memory / disk usage (per-sandbox, not server metrics)."""
    client = ctx.obj["client"]
    try:
        m = client.get_sandbox_stats(name)

        def gib(b):
            return f"{(b or 0) / 1024 / 1024 / 1024:.2f} GiB"

        click.echo(f"CPU:    {m.get('cpu_used_pct', 0):.1f}% of {m.get('cpu_count', 0)} cores")
        click.echo(f"Memory: {gib(m.get('mem_used'))} / {gib(m.get('mem_total'))}")
        click.echo(f"Disk:   {gib(m.get('disk_used'))} / {gib(m.get('disk_total'))}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@cli.command()
@click.argument("name")
@click.argument("code")
@click.option("--context", "context_id", default="",
              help="Stateful context id; variables persist across runs within it")
@click.pass_context
def run(ctx, name, code, context_id):
    """Run code in a STATEFUL kernel (state persists across runs in the same --context)."""
    client = ctx.obj["client"]
    try:
        res = client.run_code(name, code, context_id)
        if res.get("stdout"):
            click.echo(res["stdout"], nl=False)
        if res.get("stderr"):
            click.echo(res["stderr"], nl=False, err=True)
        if res.get("error"):
            click.echo(res["error"], err=True)
            sys.exit(1)
        # Rich results, E2B-shaped: print the main result's text (DataFrame ASCII,
        # scalar values) and save each artifact a terminal can't render inline
        # (png/jpeg/svg/html + structured chart JSON) to a file.
        import base64
        import json as _json
        results = res.get("results")
        if results:
            for n, r in enumerate(results, start=1):
                if r.get("is_main_result") and r.get("text"):
                    click.echo(r["text"])
                for key, ext, is_binary in (("png", "png", True), ("jpeg", "jpg", True),
                                            ("svg", "svg", False), ("html", "html", False)):
                    if r.get(key):
                        data = base64.b64decode(r[key]) if is_binary else r[key].encode()
                        with open(f"result-{n}.{ext}", "wb") as fh:
                            fh.write(data)
                        click.echo(f"[saved {key} → result-{n}.{ext}]")
                if r.get("chart"):
                    with open(f"result-{n}.chart.json", "w") as fh:
                        _json.dump(r["chart"], fh, indent=2)
                    click.echo(f"[chart data → result-{n}.chart.json]")
        elif res.get("text"):
            click.echo(res["text"])
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@click.group(name="context")
@click.pass_context
def code_context_group(ctx):
    """Manage stateful code-interpreter contexts (isolated namespaces for `run`)."""
    pass


@code_context_group.command(name="create")
@click.argument("name")
@click.option("--language", default="python")
@click.option("--cwd", default="")
@click.pass_context
def context_create(ctx, name, language, cwd):
    """Create a new stateful context; prints its id."""
    client = ctx.parent.parent.obj["client"]
    try:
        click.echo(client.create_code_context(name, language, cwd).get("id", ""))
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@code_context_group.command(name="list")
@click.argument("name")
@click.pass_context
def context_list(ctx, name):
    """List stateful contexts."""
    client = ctx.parent.parent.obj["client"]
    try:
        ctxs = client.list_code_contexts(name)
        if not ctxs:
            click.echo("(none)")
            return
        for c in ctxs:
            click.echo(f"{c.get('id', ''):16}  {c.get('language', '')}  {c.get('cwd', '')}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@code_context_group.command(name="restart")
@click.argument("name")
@click.argument("context_id")
@click.pass_context
def context_restart(ctx, name, context_id):
    """Restart a context's kernel (clears its variables, keeps the id)."""
    client = ctx.parent.parent.obj["client"]
    try:
        client.restart_code_context(name, context_id)
        click.echo("restarted")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@code_context_group.command(name="rm")
@click.argument("name")
@click.argument("context_id")
@click.pass_context
def context_rm(ctx, name, context_id):
    """Remove a context and its kernel."""
    client = ctx.parent.parent.obj["client"]
    try:
        client.remove_code_context(name, context_id)
        click.echo("removed")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


cli.add_command(code_context_group)


# ========== File Commands ==========

@click.group(name="fs")
@click.pass_context
def fs_group(ctx):
    """File operations on sandbox"""
    pass


@fs_group.command(name="ls")
@click.argument("name")
# Positional, like every other fs subcommand — `fs cat NAME PATH`,
# `fs mkdir NAME PATH`, and so on. ls used to be the one that demanded --path,
# so `fs ls sb /workspace` (the obvious thing to type) failed with a usage
# error. --path still works for anyone who scripted against it.
@click.argument("path", required=False, default=None)
@click.option("--path", "path_opt", default=None, help="Directory path (deprecated: pass it positionally)")
@click.pass_context
def fs_ls(ctx, name, path, path_opt):
    """List directory contents"""
    client = ctx.parent.parent.obj["client"]
    target = path if path is not None else (path_opt or "")
    try:
        result = client.list_files(name, target)
        files = result.get("files", [])
        if not files:
            click.echo("(empty)")
            return
        for f in files:
            type_str = "d" if f.get("is_dir") else "f"
            size = f.get("size", 0)
            click.echo(f"{type_str} {size:<10} {f.get('name', 'N/A')}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@fs_group.command(name="cat")
@click.argument("name")
@click.argument("path")
@click.pass_context
def fs_cat(ctx, name, path):
    """Read file contents"""
    client = ctx.parent.parent.obj["client"]
    try:
        content = client.read_file(name, path)
        click.echo(content.decode("utf-8", errors="replace"))
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@fs_group.command(name="write")
@click.argument("name")
@click.argument("path")
@click.argument("content")
@click.pass_context
def fs_write(ctx, name, path, content):
    """Write file contents"""
    client = ctx.parent.parent.obj["client"]
    try:
        result = client.write_file(name, path, content)
        click.echo(f"Written: {result.get('path')} ({result.get('size')} bytes)")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@fs_group.command(name="mkdir")
@click.argument("name")
@click.argument("path")
@click.pass_context
def fs_mkdir(ctx, name, path):
    """Create directory"""
    client = ctx.parent.parent.obj["client"]
    try:
        result = client.create_folder(name, path)
        click.echo(f"Created: {result.get('path')}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@fs_group.command(name="rm")
@click.argument("name")
@click.argument("path")
@click.pass_context
def fs_rm(ctx, name, path):
    """Delete file or directory"""
    client = ctx.parent.parent.obj["client"]
    try:
        result = client.delete_file(name, path)
        click.echo(f"Deleted: {result.get('path')}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@fs_group.command(name="mv")
@click.argument("name")
@click.argument("source")
@click.argument("destination")
@click.pass_context
def fs_mv(ctx, name, source, destination):
    """Move/rename file or directory"""
    client = ctx.parent.parent.obj["client"]
    try:
        result = client.move_file(name, source, destination)
        click.echo(f"Moved: {result.get('source')} -> {result.get('destination')}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@fs_group.command(name="search")
@click.argument("name")
@click.option("--path", default="", help="Search path")
@click.argument("pattern")
@click.pass_context
def fs_search(ctx, name, path, pattern):
    """Search files by glob pattern"""
    client = ctx.parent.parent.obj["client"]
    try:
        result = client.search_files(name, path if path else "", pattern)
        files = result.get("files", [])
        if not files:
            click.echo("(no matches)")
            return
        for f in files:
            click.echo(f)
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@fs_group.command(name="grep")
@click.argument("name")
@click.argument("pattern")
@click.option("--path", default="", help="Search path")
@click.pass_context
def fs_grep(ctx, name, pattern, path):
    """Search for pattern in files"""
    client = ctx.parent.parent.obj["client"]
    try:
        result = client.find_in_files(name, path if path else "", pattern)
        # The toolbox answers with a list. Accept a {matches: [...]} envelope
        # too so a proxy/older server cannot turn a successful search into
        # "Error: 'str' object has no attribute 'get'".
        if isinstance(result, dict):
            result = result.get("matches", [])
        if not isinstance(result, list):
            result = []
        if not result:
            click.echo("(no matches)")
            return
        for m in result:
            if not isinstance(m, dict):
                continue
            line = m.get("line", "?")
            content = m.get("content", "").strip()
            click.echo(f"{m.get('file')}:{line}: {content}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@fs_group.command(name="replace")
@click.argument("name")
@click.argument("file")
@click.argument("pattern")
@click.argument("new_value")
@click.pass_context
def fs_replace(ctx, name, file, pattern, new_value):
    """Replace text in a file. Usage: fs replace SANDBOX FILE PATTERN NEW_VALUE"""
    client = ctx.parent.parent.obj["client"]
    try:
        result = client.replace_in_files(name, [file], pattern, new_value)
        # The API answers with a per-file result list; print the outcome, not
        # the envelope.
        entry = result[0] if isinstance(result, list) and result else {}
        if entry.get("success", True):
            click.echo(f"Replaced in {file}")
        else:
            click.echo(f"Failed to replace in {file}: "
                       f"{entry.get('error', 'unknown error')}", err=True)
            sys.exit(1)
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@fs_group.command(name="info")
@click.argument("name")
@click.argument("path")
@click.pass_context
def fs_info(ctx, name, path):
    """Get file/directory info"""
    client = ctx.parent.parent.obj["client"]
    try:
        info = client.get_file_info(name, path)
        click.echo(f"Name: {info.get('name')}")
        click.echo(f"Path: {info.get('path')}")
        click.echo(f"Type: {'directory' if info.get('is_dir') else 'file'}")
        click.echo(f"Size: {info.get('size', 0)} bytes")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@fs_group.command(name="upload")
@click.argument("name")
@click.argument("local_path", type=click.Path(exists=True))
@click.argument("remote_path")
@click.pass_context
def fs_upload(ctx, name, local_path, remote_path):
    """Upload a local file to sandbox. Usage: fs upload SANDBOX LOCAL_PATH REMOTE_PATH"""
    import os
    client = ctx.parent.parent.obj["client"]
    try:
        local_path = os.path.expanduser(local_path)
        filename = os.path.basename(local_path)
        with open(local_path, "rb") as f:
            content = f.read()
        size = len(content)
        # If remote_path ends with '/', treat as a directory and append the
        # filename. Otherwise it is the exact destination file path — including
        # a bare "foo.txt" or "/", which used to yield an empty directory and a
        # 400 from the bulk endpoint.
        if remote_path.endswith("/"):
            dest_dir = remote_path.rstrip("/")
            dest_file = f"{dest_dir}/{filename}" if dest_dir else f"/{filename}"
        else:
            dest_file = remote_path
        result = client.upload_file(name, dest_file, content)
        if not result.get("success", False):
            click.echo(f"Error: upload failed: {result.get('error', 'unknown error')}", err=True)
            sys.exit(1)
        click.echo(f"Uploaded: {local_path} → {dest_file} ({size} bytes)")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@fs_group.command(name="download")
@click.argument("name")
@click.argument("remote_path")
@click.argument("local_path", required=False)
@click.pass_context
def fs_download(ctx, name, remote_path, local_path):
    """Download a file from sandbox. Usage: fs download SANDBOX REMOTE_PATH [LOCAL_PATH]"""
    import os
    client = ctx.parent.parent.obj["client"]
    try:
        content = client.read_file(name, remote_path)
        # Default local path: current dir + remote filename
        if not local_path:
            local_path = os.path.basename(remote_path)
        local_path = os.path.expanduser(local_path)
        with open(local_path, "wb") as f:
            f.write(content)
        click.echo(f"Downloaded: {remote_path} → {local_path} ({len(content)} bytes)")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@fs_group.command(name="watch")
@click.argument("name")
@click.argument("path")
@click.option("--recursive", is_flag=True, help="Watch subdirectories too")
@click.option("--interval", default=1.0, help="Poll interval in seconds")
@click.pass_context
def fs_watch(ctx, name, path, recursive, interval):
    """Watch a directory and print filesystem events until Ctrl-C."""
    import time

    client = ctx.parent.parent.obj["client"]
    watcher_id = ""
    try:
        watcher_id = client.watch_create(name, path, recursive)
        click.echo(f"Watching {path} (Ctrl-C to stop)...")
        while True:
            for ev in client.watch_events(name, watcher_id):
                click.echo(f"{ev.get('type', '?'):8} {ev.get('name', '')}")
            time.sleep(interval)
    except KeyboardInterrupt:
        click.echo("\nStopped.")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)
    finally:
        if watcher_id:
            try:
                client.watch_remove(name, watcher_id)
            except Exception:
                pass


# Register file group
cli.add_command(fs_group)


# ─────────────────────────────── MCP bridge ───────────────────────────────
# Manage a sandbox's native MCP bridge (the always-on /mcp that aggregates MCP
# servers from mcp.json and hot-reloads on change). Distinct from the E2B
# gateway (:50005) — this is sandrpod's own way to equip a sandbox with tools.
DEFAULT_MCP_CONFIG = "/workspace/.sandrpod/mcp.json"


def _kv(pairs):
    """['K=V', …] → {K: V}"""
    out = {}
    for p in pairs:
        if "=" in p:
            k, v = p.split("=", 1)
            out[k] = v
    return out


def _mcp_config_path(client, name, override):
    """mcp.json 路径: --config-path > manifest.config_path > 按 substrate 猜默认。

    优先用 bridge 在 /mcp/manifest 里自报的绝对路径(精确;需较新的
    agent/toolbox)。旧 bridge 不报 config_path 时按 substrate 回退:
    poder(容器)沙箱用 /workspace/.sandrpod/mcp.json,direct agent(本机)
    用 ~/.sandrpod/mcp.json(agent 的 DefaultConfigPath)。
    """
    if override:
        return override
    try:
        manifest = client.mcp_manifest(name)
        if manifest.get("config_path"):
            return manifest["config_path"]
    except Exception:
        pass
    try:
        sb = client.get_sandbox(name)
        if str(sb.get("proxy_url", "")).startswith("direct://"):
            return os.path.expanduser("~/.sandrpod/mcp.json")
    except Exception:
        pass
    return DEFAULT_MCP_CONFIG


def _load_mcp_config(client, name, config_path):
    """读 mcp.json → dict (404/空 → 空配置；其他错误直接抛出)

    Only "the file does not exist" means "empty config". Treating an auth
    failure, a tunnel error or a timeout as empty made ``mcp add`` write a
    config containing just the new server — silently wiping every server the
    user had configured.
    """
    try:
        raw = client.read_file(name, config_path)
    except requests.HTTPError as e:
        status = e.response.status_code if e.response is not None else 0
        if status == 404:
            return {"mcpServers": {}}
        raise
    text = raw.decode("utf-8", errors="replace").strip()
    if not text:
        return {"mcpServers": {}}
    cfg = json.loads(text)
    if not isinstance(cfg.get("mcpServers"), dict):
        cfg = {**cfg, "mcpServers": {}}
    return cfg


@click.group(name="mcp")
@click.pass_context
def mcp_group(ctx):
    """Manage the sandbox's native MCP bridge (/mcp: aggregates MCP servers, hot-reloads on config change)."""
    pass


@mcp_group.command(name="ls")
@click.argument("name")
@click.option("--config-path", default="", help="Override the mcp.json path (auto-detected by default)")
@click.pass_context
def mcp_ls(ctx, name, config_path):
    """List the MCP servers configured in the sandbox (reads mcp.json)."""
    client = ctx.parent.parent.obj["client"]
    try:
        path = _mcp_config_path(client, name, config_path)
        servers = _load_mcp_config(client, name, path).get("mcpServers", {})
        if not servers:
            click.echo(f"(no MCP servers configured in {path})")
            return
        click.echo(f"# {path}")

        # 桥接的运行时状态（含 waiting_auth 的授权 URL）。bridge 没跑或沙箱不可达时
        # 降级为只显示配置——配置文件还是有效的，只是看不到运行时。
        runtime = {}
        try:
            manifest = client.mcp_manifest(name)
            runtime = {s.get("name", ""): s for s in manifest.get("servers", [])}
        except Exception:
            pass

        for sname, sc in servers.items():
            rt = runtime.get(sname, {})
            state = rt.get("state", "")
            suffix = f"  [{state}]" if state else ""
            if sc.get("url"):
                click.echo(f"  {sname}  →  {sc['url']}  ({sc.get('type', 'streamable-http')}){suffix}")
            else:
                argv = " ".join([sc.get("command", "")] + sc.get("args", [])).strip()
                click.echo(f"  {sname}  →  {argv}{suffix}")
            # waiting_auth 的服务器把授权 URL 打印出来——用户点开就完成授权。
            if state == "waiting_auth" and rt.get("auth_url"):
                click.echo(f"    ↳ 授权: {rt['auth_url']}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@mcp_group.command(name="add")
@click.argument("name")
@click.argument("server")
@click.argument("command", required=False)
@click.option("--url", default="", help="Remote MCP endpoint (alternative to a stdio command)")
@click.option("--type", "server_type", default="", help="Remote transport: streamable-http (default) | http | sse")
@click.option("--env", "envs", multiple=True, help="Environment variable K=V (repeatable)")
@click.option("--header", "headers", multiple=True, help="Remote request header K=V (repeatable)")
@click.option("--config-path", default="", help="Override the mcp.json path")
@click.pass_context
def mcp_add(ctx, name, server, command, url, server_type, envs, headers, config_path):
    """Add an MCP server (quote the whole stdio command).

    stdio:  sandrpod-cli mcp add <sb> exa "npx -y exa-mcp-server" --env EXA_API_KEY=xxx
    remote: sandrpod-cli mcp add <sb> gh --url https://api.githubcopilot.com/mcp/ --header "Authorization=Bearer xxx"
    """
    client = ctx.parent.parent.obj["client"]
    try:
        entry = {}
        if url:
            entry["url"] = url
            if server_type:
                entry["type"] = server_type
            hdr = _kv(headers)
            if hdr:
                entry["headers"] = hdr
        elif command:
            parts = shlex.split(command)
            if not parts:
                click.echo("Error: empty stdio command", err=True)
                sys.exit(1)
            entry["command"] = parts[0]
            if len(parts) > 1:
                entry["args"] = parts[1:]
        else:
            click.echo('Error: need a quoted stdio command (e.g. "npx -y exa-mcp-server") or --url', err=True)
            sys.exit(1)
        env = _kv(envs)
        if env:
            entry["env"] = env
        path = _mcp_config_path(client, name, config_path)
        cfg = _load_mcp_config(client, name, path)
        servers = {**cfg.get("mcpServers", {}), server: entry}
        new_cfg = {**cfg, "mcpServers": servers}
        client.write_file(name, path, json.dumps(new_cfg, indent=2))
        click.echo(f"Added MCP server '{server}' → {path} (bridge hot-reloads; run `mcp tools {name}` to verify)")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@mcp_group.command(name="rm")
@click.argument("name")
@click.argument("server")
@click.option("--config-path", default="", help="Override the mcp.json path")
@click.pass_context
def mcp_rm(ctx, name, server, config_path):
    """Remove an MCP server."""
    client = ctx.parent.parent.obj["client"]
    try:
        path = _mcp_config_path(client, name, config_path)
        cfg = _load_mcp_config(client, name, path)
        if server not in cfg.get("mcpServers", {}):
            click.echo(f"(no such server '{server}' in {path})")
            return
        servers = {k: v for k, v in cfg["mcpServers"].items() if k != server}
        new_cfg = {**cfg, "mcpServers": servers}
        client.write_file(name, path, json.dumps(new_cfg, indent=2))
        click.echo(f"Removed MCP server '{server}' → {path} (bridge hot-reloads)")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@mcp_group.command(name="url")
@click.argument("name")
@click.pass_context
def mcp_url(ctx, name):
    """Print the sandbox's native MCP endpoint URL and the two auth headers needed to connect."""
    client = ctx.parent.parent.obj["client"]
    click.echo(client.mcp_url(name))
    # 两层鉴权(见 MCP_AUTH_HEADER_CONFLICT_FIX):平台 token 走 X-Sandrpod-Token,
    # 个人 MCP token 走 Authorization: Bearer(server 原样透传给 agent 校验)。
    click.echo("# Connection headers (two-layer auth):", err=True)
    click.echo("#   X-Sandrpod-Token: <platform token>", err=True)
    click.echo("#   Authorization: Bearer <personal mcp_token>   (only when the agent runs with -mcp-token)", err=True)


@mcp_group.command(name="tools")
@click.argument("name")
@click.pass_context
def mcp_tools(ctx, name):
    """List the live aggregated MCP servers and their tool counts (queries /mcp/manifest)."""
    client = ctx.parent.parent.obj["client"]
    try:
        manifest = client.mcp_manifest(name)
        servers = manifest.get("servers", [])
        click.echo(f"total_tools={manifest.get('total_tools', 0)}  servers={len(servers)}")
        for s in servers:
            err = f"  ERR: {s['last_error']}" if s.get("last_error") else ""
            click.echo(f"  [{s.get('state', '?'):<8}] {s.get('name', '?'):<20} tools={s.get('tool_count', 0)}{err}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


# Register MCP group
cli.add_command(mcp_group)


# ========== Session Commands ==========

@click.group(name="session")
@click.pass_context
def session_group(ctx):
    """Session operations (stateful shell)"""
    pass


@session_group.command(name="create")
@click.argument("name")
@click.option("--session-id", default=None, help="Session ID (auto-generated if not provided)")
@click.pass_context
def session_create(ctx, name, session_id):
    """Create a new session"""
    client = ctx.obj["client"]
    try:
        session = client.create_session(name, session_id)
        click.echo(f"Session created: {session.get('session_id')}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@session_group.command(name="list")
@click.argument("name")
@click.pass_context
def session_list(ctx, name):
    """List all sessions"""
    client = ctx.obj["client"]
    try:
        sessions = client.list_sessions(name)
        if not sessions:
            click.echo("No sessions found")
            return
        click.echo(f"{'Session ID':<40} {'Created At':<30}")
        click.echo("-" * 75)
        for s in sessions:
            click.echo(f"{s.get('session_id', 'N/A'):<40} {s.get('created_at', 'N/A'):<30}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@session_group.command(name="get")
@click.argument("name")
@click.argument("session_id")
@click.pass_context
def session_get(ctx, name, session_id):
    """Get session info"""
    client = ctx.obj["client"]
    try:
        session = client.get_session(name, session_id)
        click.echo(f"Session ID: {session.get('session_id')}")
        click.echo(f"Created At: {session.get('created_at')}")
        commands = session.get("commands", [])
        if commands:
            click.echo(f"Commands: {len(commands)}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@session_group.command(name="exec")
@click.argument("name")
@click.argument("session_id")
@click.argument("command")
@click.pass_context
def session_exec(ctx, name, session_id, command):
    """Execute command in session (stateful - cd/env persist)"""
    client = ctx.obj["client"]
    try:
        result = client.execute_in_session(name, session_id, command)
        if result.get("error"):
            click.echo(f"Error: {result.get('error')}", err=True)
            sys.exit(1)
        if result.get("output"):
            click.echo(result.get("output"))
        exit_code = result.get("exit_code", 0)
        if exit_code != 0:
            click.echo(f"Exit code: {exit_code}", err=True)
            # Same contract as `execute`: the CLI's status is the command's.
            sys.exit(exit_code)
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@session_group.command(name="delete")
@click.argument("name")
@click.argument("session_id")
@click.pass_context
def session_delete(ctx, name, session_id):
    """Delete a session"""
    client = ctx.obj["client"]
    try:
        client.delete_session(name, session_id)
        click.echo(f"Session '{session_id}' deleted")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


# Register session group
cli.add_command(session_group)


# ========== Job Commands ==========

@cli.group()
@click.pass_context
def job(ctx):
    """Inspect async provisioning jobs (from `create --no-wait`)"""
    pass


@job.command("get")
@click.argument("job_id")
@click.pass_context
def job_get(ctx, job_id):
    """Show a job's status/result/error"""
    client = ctx.obj["client"]
    try:
        j = client.get_job(job_id)
        click.echo(f"Job:      {j.get('id', job_id)}")
        click.echo(f"Type:     {j.get('type', 'N/A')}")
        click.echo(f"Status:   {j.get('status', 'N/A')}")
        click.echo(f"Sandbox:  {j.get('sandbox_name', 'N/A')}")
        if j.get("error_message"):
            click.echo(f"Error:    {j['error_message']}")
        result = j.get("result")
        if result:
            click.echo(f"Result:   ip={result.get('ip', '-')} proxy={result.get('proxy_url', '-')}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


# ========== Metrics ==========

@cli.command()
@click.pass_context
def metrics(ctx):
    """Fetch server Prometheus /metrics (needs an admin token)"""
    client = ctx.obj["client"]
    try:
        click.echo(client.metrics(), nl=False)
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


# ========== Token Commands ==========

@cli.group()
@click.pass_context
def token(ctx):
    """Manage API tokens (admin). Issued keys are e2b_<hex> — drop-in E2B_API_KEY."""
    pass


@token.command("create")
@click.argument("name")
@click.option("--role", type=click.Choice(["user", "admin"]), default="user",
              help="Token role (default: user)")
@click.pass_context
def token_create(ctx, name, role):
    """Issue a new API token. The raw key is shown ONCE."""
    client = ctx.obj["client"]
    try:
        t = client.create_token(name, role)
        key = t.get("key", "")
        click.echo(f"✓ Issued token for {click.style(t.get('name', ''), bold=True)} (role={t.get('role')})")
        click.echo()
        click.echo(f"  {click.style(key, fg='green', bold=True)}")
        click.echo()
        click.echo("  ⚠  Save it now — only the hash is stored; the key cannot be shown again.")
        click.echo(f"  Use as:  E2B_DOMAIN=<your-domain> E2B_API_KEY={key}")
        click.echo(f"  Revoke:  sandrpod-cli token rm {t.get('prefix')}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@token.command("list")
@click.pass_context
def token_list(ctx):
    """List issued tokens (prefix only; raw keys are never shown)."""
    client = ctx.obj["client"]
    try:
        toks = client.list_tokens()
        if not toks:
            click.echo("No tokens issued")
            return
        click.echo(f"{'PREFIX':<20} {'NAME':<24} {'ROLE':<8} CREATED")
        click.echo("-" * 72)
        for t in toks:
            click.echo(
                f"{t.get('prefix', '-'):<20} {t.get('name', '-'):<24} "
                f"{t.get('role', '-'):<8} {t.get('created_at', '-')}"
            )
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@token.command("rm")
@click.argument("prefix")
@click.pass_context
def token_rm(ctx, prefix):
    """Revoke a token by its display prefix (e.g. e2b_1a2b3c4d5e6f)."""
    client = ctx.obj["client"]
    try:
        client.delete_token(prefix)
        click.echo(f"✓ Revoked {prefix}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


# ========== Poder Commands ==========

@cli.group()
@click.pass_context
def poder(ctx):
    """Manage Poder worker nodes"""
    pass


@poder.command("list")
@click.pass_context
def poder_list(ctx):
    """List all poder worker nodes"""
    client = ctx.obj["client"]
    try:
        poders = client.list_poders()
        if not poders:
            click.echo("No poders found")
            return
        click.echo(f"{'ID':<20} {'State':<10} {'Provider':<10} {'Arch':<8} {'OS Version':<30} {'URL'}")
        click.echo("-" * 95)
        for p in poders:
            res = p.get("resources", {})
            arch = res.get("arch", "-")
            os_ver = res.get("os_version", "-")
            click.echo(
                f"{p.get('id', 'N/A'):<20} {p.get('state', 'N/A'):<10} "
                f"{p.get('provider_type', 'N/A'):<10} {arch:<8} {os_ver:<30} "
                f"{p.get('url', 'N/A')}"
            )
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@poder.command("get")
@click.argument("poder_id")
@click.pass_context
def poder_get(ctx, poder_id):
    """Get a single poder's info by ID"""
    client = ctx.obj["client"]
    try:
        p = client.get_poder(poder_id)
        res = p.get("resources", {})
        click.echo(f"ID:            {p.get('id')}")
        click.echo(f"Name:          {p.get('name')}")
        click.echo(f"State:         {p.get('state')}")
        click.echo(f"Provider Type: {p.get('provider_type')}")
        click.echo(f"Region:        {p.get('region')}")
        click.echo(f"VM ID:         {p.get('vm_id', 'N/A')}")
        click.echo(f"URL:           {p.get('url')}")
        click.echo(f"Arch:          {res.get('arch', 'N/A')}")
        click.echo(f"OS Version:    {res.get('os_version', 'N/A')}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


@poder.command("delete")
@click.argument("poder_id")
@click.option("--yes", "-y", is_flag=True, help="Skip confirmation prompt")
@click.option("--keep-vm", is_flag=True,
              help="Delete only the poder record; do not terminate its cloud VM")
@click.pass_context
def poder_delete(ctx, poder_id, yes, keep_vm):
    """Delete a poder worker node by ID"""
    client = ctx.obj["client"]
    if not yes:
        prompt = f"Delete poder '{poder_id}'?"
        if not keep_vm:
            prompt += " (its cloud VM, if any, will be terminated)"
        click.confirm(prompt, abort=True)
    try:
        client.delete_poder(poder_id, keep_vm=keep_vm)
        click.echo(f"Poder '{poder_id}' deleted." + (" (VM kept)" if keep_vm else ""))
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


# ========== Health Command ==========

@cli.command()
@click.pass_context
def health(ctx):
    """Check server health"""
    client = ctx.obj["client"]
    try:
        health = client.health()
        click.echo(f"Status: {health.get('status', 'unknown')}")
    except Exception as e:
        click.echo(f"Error: {e}", err=True)
        sys.exit(1)


if __name__ == "__main__":
    cli(obj={})