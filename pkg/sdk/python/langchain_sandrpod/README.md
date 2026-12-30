# langchain-sandrpod

SandrPod sandbox integration for [Deep Agents](https://github.com/langchain-ai/deepagents).

## Installation

```bash
pip install langchain-sandrpod
```

Requires `deepagents` 0.7.49 or newer (below 0.8).

## Quick Start

```python
from langchain_sandrpod import SandrPodClient
from deepagents import create_deep_agent

client = SandrPodClient(api_url="http://localhost:8080")
model = "anthropic:claude-opus-5-6"  # any LangChain chat model

with client.sandbox("my-sandbox") as sb:
    # Run a command directly
    result = sb.execute("python3 -c 'print(42)'")
    print(result.output)  # 42

    # Or plug the sandbox into a deepagents agent
    agent = create_deep_agent(model=model, backend=sb)
    result = agent.invoke({"messages": [{"role": "user", "content": "List the files under /workspace"}]})
```

## Sandbox surface

| Capability | Methods |
|------------|---------|
| One-shot execution | `execute(cmd)` |
| Files | `ls / read / write / edit / delete / grep / glob / upload_files / download_files` (each has an async twin, `als`, `aread`…; `write` creates or overwrites, as deepagents 0.7 specifies) |
| Stateful interpreter (variables persist across calls) | `run_code(code, context=…)` + `create/list/restart/remove_code_context` |
| Directory watch | `watch_dir(path)` / `get_new_events(watcher_id)` |
| Resource usage | `metrics()` |
| MCP config & calls | `mcp_ls / mcp_add / mcp_rm / mcp_tools / mcp_manifest / mcp_url` |

File operations, sync and async alike, go through SandrPod's file API: they obey
the agent's file permission gate and need no `python3` in the sandbox.

`grep` and `glob` need toolbox support that ships after SandrPod 0.13.18. Against
an older toolbox the package compensates: `glob` walks the tree one directory
listing at a time (slower; 20 s budget), `grep` filters on the client, and
`grep(ignore_case=True)` returns an error instead of a case-sensitive result.

See [examples/](examples/) — including `04_personal_mcp.py`, which exposes the
personal MCP tools on an employee machine to a remote agent via the sandbox's
`/mcp` endpoint.

## Egress (optional, ours, not deepagents')

`deepagents` knows files and a shell: `SandboxBackendProtocol` has no network
concept, and `SandboxProvider.get_or_create(**kwargs)` rejects unknown keywords,
so nothing upstream will call an egress API. It is exposed anyway, for the two
people who need it:

```python
with client.sandbox("run-1", egress={"allowed_domains": ["*.pypi.org"]}) as sb:
    sb.execute("pip install requests")          # works
    sb.set_egress({"allowed_domains": []})      # tighten for one step
    sb.get_egress()                             # read it back (None = unconfigured)
    sb.clear_egress()                           # remove the policy
```

`{}` and `None` are different requests: an empty policy allows nothing, while
clearing it returns the sandbox to "no policy configured" (for a container
sandbox that means no egress sidecar at all). See `docs/EGRESS_POLICY.md`.

## Environment Variables

| Variable | Description | Default |
|----------|-------------|---------|
| `SANDRPOD_API_URL` | API Server address | `http://localhost:8080` |
| `SANDRPOD_API_TOKEN` | Platform-layer Bearer token | (empty) |
| `SANDRPOD_MCP_TOKEN` | Resource-layer `mcp_token` (shared secret of the in-sandbox bridge, optional) | (empty) |

## Tests

`make test-langchain` from the repository root starts a server and an agent and
runs everything against them, including langchain's
`SandboxIntegrationTests`. See `docs/APP_INTEGRATION.md` for the exceptions.
