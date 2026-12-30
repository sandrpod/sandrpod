# Changelog

All notable changes to SandrPod are documented here.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/) and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html). Dates are month-granularity; the project moves in continuous small releases, so entries group by theme.

---

## [0.13.19] - 2026-12-30

### Added

- **Recursive file search in the toolbox.** `GET /files/search?recursive=true`
  matches `*.py` at any depth and `src/**/*.py` relative to the root, returns
  regular files only, and says when the result is incomplete (`truncated`,
  `truncation_reason`). `GET /files/find?detail=true` accepts `glob`,
  `ignore_case`, `max_count` and repeated `exclude_dir`, and reports
  `truncated`. Without the new parameters both endpoints answer exactly as
  before.
- **`langchain-sandrpod` runs langchain's sandbox conformance suite in CI**,
  against a real server and agent (`make test-langchain`).

### Changed

- **`langchain-sandrpod` 0.3.0 requires `deepagents>=0.7.49`.**
  - `write` creates or overwrites, the contract since deepagents 0.7. (The
    unreleased code on `main` refused an existing file; 0.2.7 on PyPI did not.)
  - `execute` includes stderr of a command that succeeded.

### Fixed

- **`langchain-sandrpod` with current deepagents:**
  - Async agents (`ainvoke`, LangGraph server) bypassed the file API: deepagents
    0.6.12 added async file operations to `BaseSandbox` that run `python3`
    scripts through the shell, so they skipped the agent's file permission gate
    and failed where the sandbox has no `python3`.
  - `glob("**/*.py")` found nothing and `glob("*.py")` only the top level;
    `grep` with a path glob matched nothing. Sandboxes with an older toolbox are
    handled on the client.
  - `grep` supports `ignore_case`, skips `.git`, and reports truncation.
  - `read` reports the window it returned and the next offset, so the model is
    told when a file continues.

## [0.13.18] - 2026-12-16

### Fixed

- **A timed-out consent dialog could hang on its output pipe.** The dialog's
  stdout is a pipe the prompter owns, and anything the dialog spawned inherits
  it. Killing the dialog left a grandchild holding the pipe open, so `Wait`
  blocked for the grandchild's lifetime and the timeout never returned. The
  drain is now bounded by `WaitDelay` (one second) on every platform's prompter
  — zenity, kdialog, osascript and PowerShell — after which the context check
  reports the timeout as intended.

## [0.13.17] - 2026-12-16

### Security

- **Requests proxied into a worker followed redirects.** Both tunnel HTTP
  clients and the poder's stream proxy client now hand a 3xx back to the caller
  instead of following it. A sandbox controls its own `Location` header and a
  worker's mux answers a `..` path with a redirect; following either re-issued
  the request — with the server's authority — to another sandbox's toolbox or a
  poder-internal route. The 3xx is relayed unchanged.
- **A decoded `.` or `..` segment in a sandbox sub-path reached the worker.**
  `%2e%2e` arrives as `..`, and the path after `/api/v1/sandboxes/{name}/` is
  spliced into a URL the worker routes again, so the worker's mux cleaned it
  into a redirect to another sandbox or a control route. Such a path is refused
  with `400` on both `/api/v1/sandboxes/{name}/…` and the E2B port proxy before
  it is spliced.

## [0.13.16] - 2026-12-01

### Security

- **Cloud providers: a cross-region create produced an unreachable, undeletable
  VM.** From a review of `pkg/provider` (common layer, AWS, Aliyun, Tencent):
  the Aliyun client is bound to `ALIYUN_REGION`, but `CreateVM` honoured the
  request's region while every other call (describe, delete, execute, list)
  used the configured one — so a create naming another region launched a real,
  billable ECS instance that health checks, the tunnel and even orphan cleanup
  could not find, and the cloud sweep never listed. It is refused like the AWS
  and Tencent drivers do, and an empty request region falls back to the
  configured one instead of being sent as an empty `RegionId`.
- **Tray settings page: stored XSS, and every remove button broken.** From a
  review of `cmd/sandrpod-tray` and `pkg/audit`: the rule and command-policy
  rows spliced their value into an HTML attribute with `%q` — the Go quotes
  closed the attribute (so every "移除" button was a JS syntax error) and the
  path/command was never escaped, letting a crafted rule inject script into a
  page that can grant permanent filesystem access. Values travel in escaped
  `data-*` attributes now and the handlers read them from the dataset.
- **Worker: a sandbox-level `NO_PROXY` disabled its egress proxy.** From a
  review of `pkg/poder` and `cmd/poder`: the enforced proxy variables are
  appended after the caller's env so duplicates lose, but `setupEgress` never
  wrote `NO_PROXY`/`no_proxy` — a caller-supplied `NO_PROXY=*` survived and every
  request skipped the proxy, which is also the credential-masking boundary.
  Both are pinned to `localhost,127.0.0.1,::1`, last: loopback is the
  container's own namespace and never leaves it, and sent to the proxy (which
  refuses loopback) it broke `curl localhost:…` inside a walled sandbox.


- **SQL placement checked only the first required capability, and an unlimited
  tenant page returned every tenant.** From a review of `pkg/sandpod`,
  `pkg/store`, `pkg/tunnel`:

  - `poderRepo.SelectBestFor` filtered on `require[0]` alone, and the scheduler
    legitimately asks for several at once (`egress` + `gvisor`, `egress` +
    `gpu`). On SQLite/PostgreSQL a gVisor sandbox with an egress policy was
    placed on an ordinary runc worker — reported as isolated, running without
    the boundary — and a GPU sandbox on a worker with no GPU. Every required
    capability is a condition in the query now.
  - `sandboxRepo.ListByOwnerPage` fell through to `List()` when `limit <= 0`,
    i.e. an unpaged tenant request returned the whole fleet. It filters by
    owner at every limit, and applies the offset in Go when there is none.


- **Control plane: snapshots were fleet-readable, and credentials reached the
  sandbox.** From a review of `pkg/server`:

  - `GET /api/v1/snapshots` listed every snapshot on every online worker with no
    ownership filter, and `DELETE` by tag removed it from every worker — so any
    authenticated key could list and delete another tenant's image. Both are
    scoped to the sandbox the image was committed from now (admin bypasses),
    and a non-admin's delete is narrowed to the workers holding their own copy.
    Because the usual reason to snapshot is to delete the sandbox and keep the
    image, the worker also records the owner on the image
    (`sandrpod.snapshot-owner`, sent by the control plane — never taken from the
    caller — and always written so a base image cannot pass one on); with the
    source record gone, that owner decides. Snapshots committed by an older
    worker carry no owner and stay admin-only once their sandbox is deleted.
  - `GET /api/v1/sandboxes/stream` replayed every request header into the
    worker, including `X-Sandrpod-Token` and `Authorization`; the WebSocket
    relay did the same with a raw request head. The worker binary is controlled
    by the (semi-trusted) end user in employee-PC mode, so a forwarded platform
    credential is one they can replay against the control plane. Both strip the
    platform credentials; the streaming proxy keeps only a Bearer that is *not*
    a platform credential (the MCP token the in-sandbox bridge needs). An
    embedding build's own credential scheme is consulted too, so its bearer is
    not mistaken for the sandbox's — with the proxied request's context, since
    such a scheme may only accept a token that its middleware vetted (the
    hosted build's OAuth access tokens).
  - The MCP surface spliced tool-supplied sandbox and context names into REST
    paths with escaping alone. `url.PathEscape` leaves `.` and `..` unchanged
    and the mux cleans the path before routing, so `sandbox: ".."` addressed a
    different route; such names are refused. The exec tool's `?sandbox=` is
    query-escaped like every other query value (a `+` or `&` in a name
    otherwise changed the request).


- **Toolbox: three gate bypasses and a case-sensitive blacklist.** From a
  review of `pkg/toolbox`:

  - The read/write blacklist compared paths case-sensitively, so on Windows
    (`c:\windows\system32\config\SAM`, `.SSH`) and macOS (`/ETC/...`) the
    protected system paths could be read or written.
  - `POST /watch/create` never went through the permission gate: a caller could
    recursively watch a hard-locked directory (`~/.ssh`) with no prompt and no
    audit row. It is now authorized as a read of the directory.
  - `POST /procmgr/start` with `pty:true` — what E2B's `pty.create` reaches —
    only ran the command deny-list, skipping the interactive-shell consent that
    `/pty/create` asks for. It asks now.
  - A caller's `envs` could unset the sandbox's own environment
    (`HTTP_PROXY=""`), taking a child out from behind the egress proxy. The
    sandbox-owned variables win — but only those: `PATH`, `TERM` and the rest
    of the caller's variables apply as before.


- **The macOS consent dialog was an AppleScript injection.** `quoteAS` escaped
  the quote but not the backslash, which is also an escape character in
  AppleScript: a prompt path or reason containing `\"` closed the string and the
  rest ran as AppleScript in the agent's process — host-side code execution,
  outside the sandbox and the gate. Backslashes are doubled first now, CRLF/CR
  line breaks are normalised, and the builder has tests.
- **The mandatory write-deny matched case-sensitively.** `.GIT/hooks/pre-commit`
  and `.git/CONFIG` were not denied on APFS or NTFS (the comparison was
  exact-case for directories and `.git`-relative files), so an agent could plant
  a git hook through a case variation. The rules, the walk that renders them
  into the OS sandbox, and the walk for git directories all fold case now, and a
  worktree's `.git` *file* is protected like the directory (it used to be
  missed entirely).

- **An egress allow-list entry `*.example.com` matched `evilexample.com`.** The
  rule is stored as `.example.com` (the leading dot is the label boundary), but
  the matcher stripped the first byte again before the suffix test, so any
  registry-registered look-alike passed the allow-list — and the same matcher
  backs the TLS-termination exclude list. Wildcards now match only names under
  the domain, and `*.a*b.com` / `*.*.example.com` are refused at policy load
  instead of silently matching nothing.

### Fixed

- **SDKs and CLI: an MCP config that wiped itself, false successes, and
  client-side timeouts.** From a review of `pkg/sdk` (Python CLI, LangChain SDK,
  TypeScript SDK):

  - The LangChain SDK wrote `mcp.json` without creating its parent directory
    first, so a missing `/workspace/.sandrpod` became a *file* named
    `.sandrpod` holding the JSON — the config was never written and the
    directory could never be created. It creates the tree first now.
  - Both Python libraries treated any failure to read `mcp.json` (401, 502,
    timeout) as an empty config, and `mcp add` then wrote back a config
    containing only the new server — silently deleting every server the user
    had. Only 404 means "empty"; other errors propagate.
  - The LangChain client sent the platform token only in `Authorization`, which
    an MCP call replaces with the per-sandbox `mcp_token`: with both configured,
    every such request lost platform auth and was answered 401. It sets
    `X-Sandrpod-Token` too, like the CLI.
  - `sandrpod-cli create` turned server rejections into a 15-minute wait — and a
    same-name 409 into "is ready" (it found the *old* sandbox RUNNING). 4xx now
    fails immediately with the server's message; only 408/5xx/network errors
    continue polling. `fs upload` reports a failed upload instead of printing
    "Uploaded", and uploads to an exact path (a bare filename or `/` used to
    produce an empty directory and a 400); the parent is created server-side.
  - Timeouts: the CLI's `execute`/`stream` HTTP deadline was exactly the
    command's, so it aborted just as the server answered 124 — it has a buffer
    now; the LangChain client's synchronous create allows 20 minutes; the
    TypeScript create (which may block when an older server ignores `async`) and
    `runCode` accept long budgets; the LangChain egress helpers no longer hang
    forever.
  - `sandrpod-cli stream` sends the code in a POST body instead of the query
    string (large scripts overflowed the URL limit and the code landed in
    access logs). All three SDKs escape names and ids in URL path segments.
  - TypeScript: `createSandbox` polls immediately (it slept five seconds first),
    prefers the returned `routing_id`, and rethrows 401/403 instead of polling
    them into a timeout; the types gained `PROVISIONING`, `routing_id`, `gpu`,
    `desktop`, `poder_id` and `denied_resolved_addresses`.
  - `sandrpod-cli shell` says so clearly on Windows instead of a `termios`
    traceback; `session exec` exits with the command's status; `execute` prints
    stderr on success too. The LangChain client and sandbox can be closed (the
    sandbox never closes a client it shares), `delete()` distinguishes "not
    found" from a failed lookup, and `grep` matches Windows-style basenames.

- **The remaining five cloud drivers: a false success, a cross-zone orphan, and
  leaked billable resources.** From the final provider review:

  - Azure Run Command reported a failed bootstrap as success. The exit-code
    sentinel was appended after the command, so an explicit `exit 1` skipped
    it — and a missing sentinel was read as 0. The command runs in a subshell
    now, and a missing sentinel means failure.
  - Azure leaked a monthly-billed managed OS disk for every VM ever deleted
    (`DeleteOption: Delete` is set), and a create that failed after building
    the public IP/NIC left both behind; it now rolls them back (VM → NIC →
    public IP) with its own context.
  - GCP had the same cross-zone hole as Aliyun: `CreateVM` used the request's
    zone while every other call used the configured one, so an instance in
    another zone could not be health-checked, reached, or deleted. It is
    refused now, like the other drivers.
  - Oracle picked the newest Ubuntu image with no shape filter — an arm64
    (Ampere) or GPU image fails to boot on an x86 shape — and re-queried with
    the shape's compatible images; its agent-command poll swallowed every error
    (including 401/403) into a five-minute timeout.
  - All five drivers (GCP, Azure, DigitalOcean, Hetzner, Oracle) protect the
    ownership tag/label from `req.Tags` (GCP/Hetzner sanitize the key, so
    "SandrPod" could collide with the marker and untag the VM out of every
    list); `Cleanup` is opt-in (`SANDRPOD_{GCP,AZURE,DIGITALOCEAN,HETZNER,ORACLE}_ALLOW_CLEANUP=1`)
    like the other drivers'; and deleting an already-gone VM is a success
    rather than an error.
  - GCP remote execution now uses the shared `sshexec` helper instead of its
    own copy: keys can persist across a control-plane restart
    (`SANDRPOD_SSH_KEY_DIR`), and the dial respects the caller's context.

- **Cloud providers: orphan billing, missed failures, and zombie alerts.** From
  the same provider review:

  - AWS and Tencent returned an error from `CreateVM` after launching an
    instance whose wait timed out, and the scheduler discarded the ID — a
    billable orphan. Both now terminate it before returning (with an
    independent context), the scheduler keeps the ID and does a last-resort
    cleanup for any provider that returns one with an error, and the Aliyun /
    Tencent instance polls wait for **Running and** the public IP when one was
    requested (returning on Running alone made the scheduler destroy a machine
    whose address was a few seconds late).
  - Aliyun `ExecuteCommand` swallowed every `DescribeInvocationResults` error
    until the deadline and then reported a timeout; only "not visible yet" is
    retried now. A `Failed` invocation with exit code 0 (a bootstrap script
    that never produced one) is reported as a failure instead of success.
  - AWS `ListVMs` no longer lists `terminated` instances (EC2 keeps them for
    about an hour), which made the cloud sweep re-report every normally
    destroyed VM as an orphan.
  - Aliyun and Tencent `CreateVM` now send a `ClientToken`, so an SDK transport
    retry cannot launch a second instance; both treat a delete of an
    already-gone instance as success.
  - AWS registers only when a credential actually resolves: the default chain
    resolves lazily, so a deployment with no AWS access still advertised the
    provider and failed every sweep with an auth error.
  - Tencent `GetDefaultImage` filters to x86_64 and excludes GPU/CUDA variants
    (the newest Ubuntu image could be an ARM or CUDA build, which RunInstances
    rejects on a plain instance type); `tatExecTimeout` now outlives the
    command's own 15-minute budget; `isAgentNotReady` uses `errors.As`; and the
    zone error names `TENCENTCLOUD_ZONE`, the variable that exists.
  - Aliyun and Tencent `Cleanup` are opt-in like AWS's (`SANDRPOD_ALIYUN_ALLOW_CLEANUP`
    / `SANDRPOD_TENCENT_ALLOW_CLEANUP`): they destroy every tenant's instances
    in the region and had no guard at all.
  - All three drivers deduplicate tag keys: a caller tag redefining `sandrpod`
    / `Name` made the create fail with a duplicate-key error. Aliyun
    `ListInstanceTypes` pages through the catalog and reports GPU count/type;
    `GetDefaultImage` lost dead code in its ranking.
  - Minor: Aliyun `ListVMs` checks cancellation between pages, AWS mapping is
    nil-safe, and `sshexec` strips CR/LF from cloud-init keys and dials SSH
    under the caller's context.

- **Tray and audit: stale rules overwritten, uploads wedged, rotations lost.**
  From the same review:

  - The tray loaded `permissions.json` once at startup. Rules the agent or the
    CLI wrote later were invisible, and the next settings-page edit flushed the
    stale snapshot back over them. Handlers reload before reading or
    read-modify-writing, and the hardlock pre-check normalizes the path
    (`~/.ssh/` used to skip the 403 and silently answer 204).
  - The audit uploader stopped forever behind an empty or fully-corrupt rotated
    file: `cycle` returned on an empty batch before deleting the drained file,
    which stayed `pendingFiles()[0]`. It removes it and continues now. A
    rotated file ending mid-line is drained (those bytes can never complete),
    and a file that shrank below the cursor (rotated and recreated) is re-read
    from the start instead of silently skipping everything after the old
    offset.
  - Rotation names were second-granular, so two rotations in one second
    overwrote the first rotated file on Unix (losing audit records) and failed
    on Windows; they carry nanoseconds and a collision suffix. A rotation that
    fails after closing the active file leaves the recorder able to reopen it
    instead of erroring forever, `Close` is idempotent, and `Record` after
    `Close` fails instead of writing into a closed descriptor.
  - `Uploader.Stop` panicked on a second call and blocked forever if the loop
    was never started; both are safe now. The error backoff started at twice
    the poll interval after a successful cycle (it reused the same variable);
    it resets to a second. The line reader reuses one buffer and discards an
    unbounded line in bounded chunks instead of growing until OOM.
  - MCP server actions are allow-listed (`restart`/`disable`) and the server
    name may not contain a path separator or name a relative directory, which
    escaping alone does not stop. The tray menu's pause state restores itself
    when the hour expires (it stayed on "恢复"), the countdown rounds up, the
    "（未连接）" placeholder hides once connected, and a re-added server is
    re-enabled. `seed` installs the default command policy it advertises,
    POST bodies are size-capped, and the settings listener is closed on token
    failure and on exit.

- **Worker: container leaks, data loss on retry, and truncated commands.** From
  the same review:

  - The in-memory pod registry was keyed by the generated pod ID while every
    delete/start resolved the container and unregistered Docker's container ID,
    so entries (and the PodInfo they hold) leaked for the life of the worker;
    deletes now drop the entry by name as well. A five-second goroutine also
    forced `RUNNING` (overwriting a crashed container's state) and wrote through
    a pointer shared with every reader — the registry hands out copies now, and
    the state comes from a live inspect.
  - A retried create replaced a stopped/crashed container with `DeletePod`,
    which removes the workspace volume: the user's `/workspace` was wiped by the
    retry the name-based volume exists to survive. The replace path keeps it;
    only an explicit delete removes data.
  - `/execute` and `/process/session` wrapped the toolbox call in a hard
    60-second client; an execution with a longer timeout was cut and answered
    500. The caller's context (and the execution's own timeout) bounds it now,
    and `/execute` bounds the body it buffers.
  - `WaitUntilRunning` leaked a ticker per call; the egress sweep removed a
    network while the containerised worker was still attached (Docker refuses,
    and the error was dropped — the bridge held its subnet slot forever) and
    never looked for networks whose sidecar was already gone. Both fixed.
  - A pod whose `GetPod` failed between the wait and the response panicked the
    handler (the error was dropped, the value dereferenced).
  - The worker-key expiry check treated an unparseable timestamp as **valid**;
    it is treated as expired now and the timestamp is parsed as RFC3339Nano. A
    failed yamux session (`yamux.Server`) redialled with no backoff, and a
    heartbeat answering 401/404 reset the failure counter silently; the worker
    now logs the rejection and backs off.
  - On a host without `/proc` the worker reported CPU/memory usage as `-1`,
    which is a term in the placement score; it reports 0, and CPU is sampled
    between heartbeats instead of averaging since boot.
  - `Cleanup` matched a `sandrpod=true` label `CreatePod` never wrote (it does
    now; pre-existing containers are matched by their sandbox-name label), and
    `CreatePod` wrote into the caller's `req.Labels` map instead of a copy.
  - Also: logs no longer slice network ids blindly (panic on a short id), the
    upstream response head is bounded, a failed image pull is reported instead
    of surfacing later as "No such image", `FindPodByName` filters labels in
    Docker instead of listing every container, a PTY exec applies the requested
    window size, and the PTY websocket dial honours the request context.


- **SQL persistence, placement liveness and the outbox.** From the same review:

  - `jobs` had no `routing_id` column: the routing key was dropped on write, so
    on a SQL backend the resumer addressed sandboxes by display name, deleting a
    sandbox could not cancel its pending create, and the status report updated
    the wrong row. The column and its migration are there, and
    `AddJob`/`upsertTx`/both scanners carry it.
  - `scanJobs` (the `ListJobs` path the resumer reads) dropped `UpdatedAtRaw`,
    so the outbox claim never used the stored timestamp spelling it was added
    for. `sandboxRepo.upsertTx` dropped `desktop` on conflict — a sandbox
    recognised as a desktop lost the flag on its next update — and the initial
    `sandboxes` schema now carries `desktop`/`gpu` so a fresh database does not
    depend on the column migrations.
  - PostgreSQL `Update`/`UpdateJob`/`UpdateUsage` read, mutated and wrote back
    without `FOR UPDATE`, so concurrent updates lost one another. The three
    transactional reads take the row lock now.
  - `poderRepo.Heartbeat` did not clear OFFLINE and `SetOnline` did not refresh
    `last_heartbeat`: an SQL-backed fleet could keep a live worker offline
    forever, and a peer node's liveness sweep marked a just-onlined worker down
    again on its next pass. Both mirror the in-memory store.
  - The scheduler's provisioning reservation was keyed by provider+region only,
    so one tenant waited eight minutes for a worker it could not use; the
    post-wait `reserve` result was ignored, letting two waiters both "own" the
    claim and release each other's. The key includes the workspace and the
    acquire is a loop. A VM that came back without a public IP is now
    terminated instead of left billing, the VM-ready and registration waits
    honour cancellation, and the "worker is full / lacks the capability" counts
    are tenant-scoped.
  - The in-memory job store replaced the map entry on update but not the queue
    entry, so `PollJobs` re-delivered completed jobs and `PruneJobs` never
    removed them; its claim was a `GetJob`-then-`UpdateJob` race that also
    overwrote the caller's timestamp. Updates now replace both, the claim is one
    locked compare-and-swap, and job ids come from crypto/rand instead of a
    nanosecond clock.
  - `PoderStore.Get`/`SelectBestFor`/`Register` handed out the live record that
    `Heartbeat`/`SetOffline` mutate; they return copies (with a locked `Update`
    for the rare caller that must change one). `SandboxStore.Update` moved the
    display index only when the display name changed, so an owner backfill (a
    direct agent claiming its legacy ownerless record) left it resolvable only
    under the empty owner.
  - A yamux stream opened for a request whose context was cancelled was never
    closed and stayed open at both ends for the life of the tunnel; the
    streaming client's dial also ignored its context, and `StreamClient` lazily
    wrote a field `Close` read without synchronisation. The stream opener is one
    context-aware method that drains and closes the late stream, the streaming
    client is built with the tunnel, and its dial is cancellable.


- **Control plane: create/resume, GPU accounting and background loops.** From
  the same review:

  - `SandboxInfo.GPU` was never written on any create path and had no SQL
    column, so the per-owner GPU quota counted zero forever and metering
    reported every GPU sandbox as a CPU one. The field is written and persisted
    (new `gpu` column, migrated in place), and a GPU create with **no** TTL no
    longer skips the maximum-TTL clamp.
  - The resumer rebuilt a sandbox record for a lost delivery but never stored
    it; delivery is `pushCreateToPoder`, which only *updates*, so the container
    started on the worker with nothing on the control plane naming it. The
    rebuilt record is persisted first, and the peer-delivery budget matches the
    five-minute container-create budget instead of two.
  - `PATCH /api/v1/jobs/{id}` updated the sandbox row by its **display** name
    instead of its routing key, silently missing every sandbox whose two names
    differ. An async create whose record could not be written now fails its job
    instead of leaving it PENDING for the resumer.
  - `GET .../preview/{port}` ignored `SANDRPOD_E2B_DOMAIN` because the config
    was assigned after the handler was built, and a deployment that issues only
    DB tokens (no preview secret) refused every preview before it checked the
    key. Both fixed; an invalid key is still refused.
  - The idle reaper re-stopped STOPPED sandboxes every minute forever and
    rewrote ERROR to STOPPED; it now only releases RUNNING ones. `New` and
    `Main` each started the fleet reapers (one copy unstoppable), the direct
    agent's disconnect was detected by a 5-second poll per agent instead of the
    tunnel's own `Wait`, enrolment read the platform credential from the other
    header than the authenticator did, the rate limiters' maps had no hard cap,
    and the cloud sweeper's startup sleep ignored shutdown. All corrected.


- **Toolbox: leaks and stalls in the process, PTY, kernel and HTTP layers.**
  From the same review:

  - `/procmgr/stream` parked its handler goroutine in `cond.Wait()` with no
    context: a disconnected client leaked it for the life of the process. The
    stream watches the request context now; PTY masters are closed when their
    process ends (one fd per session leaked); the output buffer is capped (8 MiB
    / 4096 events, dropping the oldest); and exited processes leave the table
    after ten minutes instead of never.
  - The toolbox's `http.Server` had `WriteTimeout: 60s`, which cut every long
    `/process`, SSE, `/procmgr/stream`, code-interpreter and MCP stream at a
    minute. It is gone; `Stop` no longer races the goroutine that calls `Start`
    (and no longer panics when a signal arrives before it), and it closes PTY
    sessions, managed processes, watchers and kernels.
  - A Python kernel that exits (`sys.exit`, OOM) stayed in the table, so every
    later execution on that context failed forever; it is evicted and reaped,
    the context's `cwd` is honoured, and the interpreter name is the
    platform's (`python` on Windows).
  - SSE frames with multi-line output were malformed (only the first line had
    `data:`), `/process` and `/stream` ignored the request context, and a
    denied execution answered 500 instead of 403.
  - Windows: `signalProcess` called `Process.Signal`, which Windows rejects;
    it kills.
  - Uploads left their multipart temp files behind, and a relative upload path
    was tested with `os.Stat` against the process cwd instead of the work dir.
  - An explicit `-mcp-config` was overwritten by the default path after the
    home directory was moved onto the workspace volume.
  - PTY sessions: closing one killed its child but never reaped it (a zombie
    per session), the two I/O goroutines raced on `LastActivity`, and the
    Telnet NAWS parser read the height from the IAC bytes (so it "resized" to
    65535). Session manager: idle sessions were read without their lock and
    killed without a wait; command exit codes are written under a lock.
  - Minor: the toolbox auth token is compared in constant time; a missing file
    answers 404 on Windows too; `files.replace` asks for read-write (it both
    reads and writes); watcher buffers are bounded; `ExecuteStream` reports
    pipe failures instead of panicking and runs in the executor's work dir.

- **MCP bridge: restarts that hit the wrong process, unroutable long aliases,
  collisions the index alone knew about.** From a review of `pkg/mcpbridge` and
  `cmd/mcp-gateway`:

  - A child that died was respawned after a backoff without checking that it was
    still the registered instance: a reload or `DisableServer` during the wait
    was undone, and a freshly started child was dropped (without `Stop`) and
    replaced by one built from the old config. The respawn now re-checks
    ownership, and the restart counters are copied under the child's lock
    instead of being shared.
  - Servers whose alias is longer than 16 characters had every **resource
    template** read fail: the outbound URI carries the shortened alias and the
    reverse lookup compared it against the full one. One `shortAlias` is used on
    both sides now.
  - Two servers with the same alias and the same tool name were disambiguated in
    the dispatch index only; the advertised list showed the same name twice, so
    the second server could not be called. The index and the advertised
    tools/prompts/resources/templates share one naming helper.
  - `Shutdown` never closed the OAuth callback listener, so a callback arriving
    during shutdown could restart a child; the lifecycle fields (supervisor
    context, watcher, OAuth broker) are now behind a mutex instead of being
    written and read across goroutines. `parentDir` used a hardcoded `/` —
    Windows hot-reload never worked, and a config at the filesystem root failed
    to create its watch dir.
  - `cmd/mcp-gateway` exited without stopping its children (leaving `npx`/`uvx`
    orphans). `daemonize` now learns about a child that died on startup through
    `Wait()` — the first attempt used `Signal(0)`, which a zombie answers with
    success on Unix and which Windows rejects outright — and a repo-key clone
    chains with `&&` so a failed clone stops instead of `cd`-ing into nothing.
  - Desktop tools: `xdotool type`/`key` now pass `--` (typing `--help` or `-la`
    was read as flags), `desktop_scroll` is bounded to 50 steps and honours the
    request context, and `desktop_click` refuses a call with no coordinates
    instead of clicking (0,0).
  - Resource templates bypassed `ResourceAllowlist`/`ResourceDenylist`; they are
    filtered like concrete resources, so a denied template cannot be read
    through an expansion.
  - `exec` clamped its timeout after converting to `time.Duration`, so a huge
    number overflowed negative and slipped past the cap; `edit_file` did not
    check the size of the file it was about to write.
  - OAuth token files for names that sanitise to the same string (`my/server`
    vs `my_server`) shared one file; a rewritten name carries a digest now.
    Names that were already safe keep their file, so existing tokens survive.


- **Permissions, sandbox and prompts: session grants, races and platform
  details.** From a review of `pkg/permission`, `pkg/sandbox`, `pkg/notify`:

  - Session grants were keyed by path alone. Two AI sessions granting the same
    path overwrote each other, and within one session `r` then `w` replaced the
    rule instead of widening it to `rw`. Keyed by (path, session) now, widening
    within a session.
  - `SetAuditSink` replaced an interface field that every decision read: a data
    race, despite the comment promising otherwise. Guarded with an RWMutex.
  - The audit record used the path as the caller spelled it; a hardlock hit
    through a symlink was recorded as the symlink. The canonical path is
    recorded.
  - The Seatbelt DNS rule used `(remote unix-socket …)` — not an SBPL
    operation — against the symlinked `/var` path, so with `ProxyOnlyPort` the
    profile could fail to compile or break all DNS. It is
    `(literal "/private/var/run/mDNSResponder")`, as Apple's own profiles write
    it.
  - Linux prompts reported a context-driven kill as "unexpected exit -1"
    instead of `PromptTimeout` (the ctx check sat behind the exit-code check);
    zenity rendered sandbox-supplied text as Pango markup; and kdialog told a
    PTY request its third button was "永久允许" while returning a permanent
    grant — the manager downgrades it, but the dialog lied. `--no-markup` and a
    mode-aware legend are in place.
  - The Windows legend contained a literal `` `r`n`r`n `` (PowerShell escapes
    inside a single-quoted literal are text); it uses real CRLFs.
  - `IPCClient.Ask` returned a denial-plus-error when its deadline fired instead
    of `PromptTimeout`, and a context cancelled without a deadline could not
    unblock the read at all. Both now surface as a timeout.
  - `RemoveRule` compared the raw path, so `~/.ssh/` did not remove `~/.ssh`;
    store mutations are rolled back in memory when the write fails; the bwrap
    wrapper script quotes the relay log path like every other argument.
- **Egress: four things that broke or leaked while running.** From a review of
  `pkg/egress`:

  - **Terminated TLS could never complete when the client pipelined.** The
    hijacked reader was wrapped *around* the TLS connection instead of *under*
    it, so the ClientHello the client sent immediately after its CONNECT was
    either invisible to the TLS server or read as ciphertext by the HTTP server.
    It is now the TLS server's connection, and the HTTP server sees only
    decrypted bytes. The per-tunnel transport is also closed with its tunnel.
  - **Per-host leaf certificates were cached forever.** A leaf signed for 24
    hours was returned from the cache indefinitely; the day after the agent
    started, every terminated HTTPS request failed with an expired-certificate
    error. Leaves are renewed shortly before expiry, and the cache is bounded
    (the names come from the sandbox).
  - **A rotated CA kept its old `trust-bundle.pem`.** The bundle was reused if it
    existed, so after a CA rotation every client failed with unknown authority.
    It is regenerated unless it carries the current CA.
  - **SigV4 re-signing was wrong outside S3**: a body without
    `X-Amz-Content-Sha256` was signed as `UNSIGNED-PAYLOAD` (STS, EC2, DynamoDB,
    IAM, Bedrock reject it), the canonical query was sorted before being
    normalised, repeated headers were read as one value, and the session token
    was set after signing. Each is fixed; the published-example signature test
    still matches.
  - A masked file's fake name now carries a digest of its source path: two
    `config.json` files in different directories used to overwrite one another
    in the fake directory.
  - A credential injected into **cleartext** (the opt-in
    `-credential-allow-plaintext` path) was not recorded on the audit event —
    the highest-risk path was the one that stayed silent. It is recorded now.
  - The decider's verdict cache canonicalises its key and drops itself when it
    reaches 4096 fresh entries, so a sandbox probing random names in one TTL
    cannot grow it without bound. `Masker`'s plaintext flag is atomic and
    `LinkAWS` reads the sentinel maps under the lock.

- **`sandrpod-agent`: leaked temp directories, a frozen credential, a silent
  masking gap.** From a review of `cmd/agent`:

  - The sandbox policy is rebuilt on every spawn, and building it re-wrote the
    masked credential files into a **new** temp directory each time. One
    directory per executed command leaked until the disk filled. The copies now
    live in one directory, rewritten only when a source file changes, and it is
    removed at shutdown.
  - The egress sync loop, the decider and the audit uploader captured the
    credential at startup. After a delayed enrolment replaced an expiring join
    token with a worker key, they kept presenting the retired one: policy sync
    and audit uploads got 401, and in decider mode every destination was
    refused. All three read the current credential per request.
  - `-egress-mode=decider` skipped credential masking entirely — no masker, no
    TLS termination, no warning — while `-credential-mask` was set. Both proxy
    modes now configure it through one function.
  - `openBrowser` handed the remote server's OAuth URL to the system launcher
    unchecked: a `file:`, UNC or custom-scheme URL would run a local program, and
    on macOS an argument starting with `-` is an option to `open`. It now accepts
    only `http(s)` with a host, and reaps the child.
  - Every exit path now goes through one shutdown: the 410 ("deleted on the
    platform") path used to `os.Exit` before draining the MCP bridge, stopping
    the egress proxy and its sync loop, or removing `/tmp/sandrpod-egress-*`;
    the audit uploader is stopped so its last batch is sent. A failed yamux
    session backs off instead of looping.
  - The agent had two version variables, and only one was ever injected: release
    binaries reported `dev` in the startup log and the audit header. One
    `main.version`, stamped by the Makefile and the release workflow.
  - A failed mask-directory rebuild no longer leaves the tracked directory
    pointing at a path it just removed (the next spawn would have been handed
    fakes that no longer exist); the new directory is built before the old one is
    dropped.
  - The audit uploader refuses to send a request with no credential (it would
    have presented `Bearer ` with an empty token), and an agent with no
    credential at all leaves uploads off instead of starting a loop that can
    never succeed.
  - MCP: a failed audit write is logged like the other sinks, a permanent grant
    is written under one lock (no reload/flush gap), the just-written file's
    stamp is remembered, and the child environment is set once.
- **The E2B surface decodes requests instead of guessing at them.** A review of
  `pkg/e2bcompat` turned up several places where a malformed or unlucky request
  was silently turned into a different one:

  - `ProcessConfig.envs` (field 3) was missing from the protobuf decoder, so a
    binary-protobuf client — the SDK's streaming calls — ran commands without
    the environment it asked for. `commands.run(envs=…)` and `pty.create(envs=…)`
    were affected; JSON clients were not.
  - `E2BNetwork.UnmarshalJSON` ignored per-field type errors. An `allowOut` sent
    as a string parsed as an empty list, which downstream means "no
    restriction" — the sandbox came up with open egress while the caller
    believed it had an allow-list. A wrong type is now a 400.
  - The body readers (`readUnary`, process Start/Connect) discarded their errors,
    so a body over the size limit was decoded from a truncated buffer instead of
    answered with 413. The control plane's mutation endpoints (timeout,
    refreshes, connect, resume, fork, snapshots, code contexts) ignored JSON
    decode errors; they now answer 400, and `timeout` rejects zero and negative
    values instead of passing them to the backend.
  - `stripEnvelope` treated any body whose first five bytes looked like a frame
    header as one, so a bare JSON message was stripped by five bytes before
    decoding. It now requires an exact frame (flag 0/1, length equal to the
    body) and leaves anything else alone.
  - `writeConnectErr` used a type assertion, so a wrapped `NotFoundError`
    answered 500; it uses `errors.As`.
  - Sandbox hostnames are matched after folding the Host to lowercase, as DNS
    names are case-insensitive (RFC 4343). An upper-case Host used to fall
    through to the control plane.
  - An empty PTY write (`{"input":{"pty":""}}`) is no longer mistaken for a
    stdin write.

  The protobuf codec had no tests at all; the new ones cover envs decoding, the
  envelope boundary, the network type checks and the size/error paths.

## [0.13.15] - 2026-12-01

### Fixed

- **A machine deleted in the console can be re-registered.** Deleting a direct
  (agent) sandbox tombstones its workspace + display name so the agent, which is
  still running and retrying, cannot recreate the record it was just removed
  with. The tombstone was re-armed on *every* rejected attempt, so an agent that
  retries forever held it open forever — deleting the record and then
  reinstalling the agent left the machine permanently refused with 410 and no
  way back short of restarting the server. The refresh is now bounded
  (`sandboxTombstoneMax`, 10 minutes from the delete): the delete stays
  effective while somebody is watching, and afterwards the agent is admitted
  again.

## [0.13.14] - 2026-12-01

### Fixed

- **The sandbox MCP URL works on a direct agent.** The documented
  `/api/v1/sandboxes/<name>/toolbox/mcp` reaches a container sandbox because the
  poder hands it to the toolbox, which mounts `/mcp`. `sandrpod-agent` mounts the
  bridge on its own mux, so its `/toolbox/` rewrite sent the request to the
  embedded toolbox, which answered 404. An `mcp` sub-path is now routed to the
  bridge (and `mcp/manifest` with it); every other sub-path still goes to the
  toolbox.

## [0.13.13] - 2026-11-29

### Added

- **`exec`, `read_file`, `write_file` and `edit_file` on the sandbox's `/mcp`.**
  An agent holding only a sandbox's MCP URL could see and click the desktop but
  not run a command or touch a file. The sandbox `/mcp` now serves those four
  built-in tools beside the desktop ones. The bridge does none of the work: they
  call `SandboxOps`, implemented by the toolbox with the same executor and
  `resolveAndAuthorize` that `/process` and `/files` use — so on an employee PC
  they pass the permission gate, the command deny-list, the OS sandbox, the
  egress environment and the audit trail, and in a container they are the same
  code path as the HTTP API.

  Served by the toolbox and `sandrpod-agent` only — not by `mcp-gateway`,
  `--mcp-only` or the agent's local admin socket. A toolbox started with
  `-token` but no `-mcp-token` withholds them, because `/mcp` is not behind the
  toolbox token and they would be a way around it.

## [0.13.12] - 2026-11-29

### Security

- **A worker credential can no longer claim another tenant's poder id.** The
  tunnel handshake upserted whatever id the connection named, rewriting the
  record's workspace and replacing the live tunnel — a tenant that had learned
  an id (every sandbox record shows its `poder_id`, and on a shared fleet that
  is the platform's own worker) received the traffic for every sandbox on it.
  The handshake and heartbeat now share one rule: a new id, or one already in
  the caller's tenant; a machine-bound credential only its own machine. The
  refusal happens before the upgrade, leaving the record and tunnel untouched.
  The in-memory poder store also drops nothing on register any more, so this
  holds without `-db`.
- **The E2B surface no longer leaks the control plane or other tenants' ports.**
  A sandbox hostname that fell through the port proxy (unknown or stopped id)
  reached `/sandboxes` with an empty identity, which owned everything; a sandbox
  hostname now never reaches the control plane. Desktop/debugger and private
  ports require the sandbox's owner, an admin, or that sandbox's envd token.
  An envd token is confined to its own sandbox's data plane — it is no longer an
  API key for the owner and cannot create untenanted sandboxes. The port proxy
  strips platform credentials before forwarding; signed uploads write only the
  path they were signed for and are capped at 100 MiB; debug mode takes no
  anonymous request from a non-loopback peer and never trusts a target header.
- **Stdio MCP servers on `sandrpod-agent` now spawn confined.** They inherit
  the toolbox's child environment (egress proxy, masked credentials) and go
  through the OS sandbox like every other process the agent starts; before, they
  ran with the agent's real environment, outside both, and `mcp.json` is
  hot-reloaded. A permanent spawn grant is keyed by a digest of what runs
  (command, args, env values, URL) instead of the server name, so a rewritten
  entry prompts again. `-mcp-sandbox=false` restores the old behaviour.
  `mcp-gateway` listens on loopback without a token, writes its config 0600,
  refuses to overwrite a running gateway's port, and quotes repo keys for `sh`.

### Fixed

- **A rate limit below 0.5 req/s never served a request** (the bucket held
  `rate*2` tokens). The burst is now at least one.
- **`-auth-fail-limit N`** (env `SANDRPOD_AUTH_FAIL_LIMIT`, off by default)
  refuses an address for 10 minutes after N wrong credentials in 10 minutes,
  without checking the credential — so guessing stops. Built-in token scheme
  only; keyed on the connection address, so it is documented as unsuitable
  behind a shared reverse proxy. The gateway applies it on the E2B surface too.
- **`files/permissions` reported success for what it had not done**: an owner
  given by name was parsed as a number and dropped, a failed `chown` was
  ignored, and a call without `mode` reset the file to 0644. Names now resolve
  via `os/user`, failures are returned before anything changes, and no mode
  leaves the mode alone.
- `PollJobs` no longer ignores `rows.Scan` / `rows.Err`.

## [0.13.11] - 2026-11-26

### Fixed

- **`/files/upload` (`sandbox_write_file`) now creates missing parent directories.**
  `filesUploadHandler` in `pkg/toolbox/api.go` now runs `os.MkdirAll` on the
  authorized destination's parent directory before opening the file, matching
  the tool schema and documentation.
- **Snapshot fork workspace volume copy no longer fails on unset `SANDRPOD_TOOLBOX_IMAGE`.**
  `DockerPoder.copyVolume` now runs its volume-copy helper container using the
  snapshot image itself (already verified locally by `CreatePod`), falling back
  to `p.toolboxImage()` only when empty. This prevents silent empty-`/workspace`
  forks when a worker has no local `sandrpod-toolbox:v2` tag.

## [0.13.10] - 2026-11-26

### Fixed

- **Omit empty `required` from `/mcp` tool JSON schemas.** `obj()` in
  `pkg/server/mcp.go` serialized a nil variadic `[]string` as `"required": null`
  on `sandbox_list`, causing strict MCP clients to reject or disable the tool.
  `required` is now omitted when empty, `sandbox_list` exposes its optional
  `limit`/`offset` pagination parameters, and tests validate every `/mcp` tool's
  JSON Schema.

## [0.13.9] - 2026-11-26

### Changed

- **Unified platform MCP (`/mcp`) via `sandbox_mcp_list` and `sandbox_mcp_call`.**
  Replaced the 5 hardcoded `desktop_*` forwarding tools on `/mcp` with two
  generic meta-tools (`sandbox_mcp_list`, `sandbox_mcp_call`) that discover and
  invoke any MCP tool exposed inside a sandbox — desktop, Obscura headless
  browser, and user-configured `mcp.json` servers — through a single static
  platform endpoint (15 tools total). Requests forward through
  `/api/v1/sandboxes/{sandbox}/mcp` (supporting both container and direct-agent
  sandboxes), cache `Mcp-Session-Id` per `(caller, sandbox)` with automatic
  re-initialization on expiry, and strip the platform API key before forwarding
  so credentials never leak into the sandbox. Direct sandbox endpoints
  (`/api/v1/sandboxes/{name}/mcp`) remain unchanged.

## [0.13.8] - 2026-11-24

### Added

- **`sandbox.stopped` / `sandbox.started` lifecycle events.** The event sink
  saw only creation and deletion, so a metering consumer billed a stopped,
  E2B-paused or idle-reaped sandbox for every hour until it was deleted. A
  transition out of `RUNNING`/`STOPPING` into `STOPPED`/`ERROR` now emits
  `sandbox.stopped`, and the reverse emits `sandbox.started`. Wired at every
  site that changes state: REST start/stop (both routes), E2B pause/resume, the
  idle reaper, heartbeat reconciliation (container vanished / restored) and the
  job-status report. Creation keeps `sandbox.running`; deletion keeps its own
  event.

## [0.13.7] - 2026-11-24

### Security

- **A tree search now authorizes every path it reads, not just its root.**
  `files.find` / `files.search` checked the directory once and then read
  everything beneath it: searching an authorized `~` returned the contents of
  hard-locked `~/.ssh` files, a symlink inside the root was followed anywhere,
  and a `../` glob climbed out. Each reached path is resolved and dropped when
  it leaves the root, hits the read blacklist, or lies under a hardlock
  (`permission.Manager.HardlockMatcher` — non-prompting, rules resolved once).
  `files.find` also reads regular files only, so a FIFO can no longer hang it.
- **Revoking the last API key cannot leave the server without a credential.**
  An empty DB key index used to make `authDisabled` true, turning a running
  server into an anonymous-admin endpoint the moment the last key was revoked;
  the index now latches once it has held a key, and the last key is refused
  (409) unless a static `-token` / tokens file exists. The refusal is atomic
  with the delete (`DeleteByPrefixIfNotLast`; the SQL repo locks the rows first,
  so two concurrent revocations cannot both win).
- **`GET /api/v1/jobs/poll` is gone.** Nothing polled (creates are pushed down
  the tunnel and lost deliveries are re-sent by the resumer), but any worker
  credential — including a tenant's provision token — could call it and receive
  every tenant's pending create requests, env vars included, while each call
  flipped job statuses under the resumer.

## [0.13.6] - 2026-11-21

### Fixed

- **AWS provider, five more things that were quietly wrong.** A terminated
  instance reports `TERMINATED` (it reported `STOPPED`, so a caller waiting for
  removal — or an orphan sweep — saw a machine that never went away); `GetVM`
  reports the region it was asked for rather than the availability zone in that
  field; `Cleanup` refuses to run unless `SANDRPOD_AWS_ALLOW_CLEANUP=1` is set,
  because it terminates **every** SandrPod instance in the region regardless of
  workspace and a method call is not consent; `ListInstanceTypes` now asks
  `DescribeInstanceTypes` (paginated, 1 373 types in `us-east-1`) instead of
  returning a fixed handful, with the old list kept as the offline fallback; and
  the EBS volume is tagged alongside the instance, so cost allocation and
  orphan searches by tag see it. All five were checked on a live account.

## [0.13.5] - 2026-11-21

### Fixed

- **Tencent provider: code review plus a live run on a real mainland account.**
  A zone outside the client's region is refused with both names instead of an
  API error about the zone; `SANDRPOD_VM_PUBLIC_IP_TENCENT=false` is honoured (a
  NAT deployment used to get a public IP anyway); spot is implemented
  (`SPOTPAID` + one-time market request) and — as the live run proved —
  **requires a max price**: `RunInstances` answers `MissingParameter` without
  `MaxPrice`, so the scheduler now passes `SANDRPOD_SPOT_MAX_PRICE[_TENCENT]` and
  the provider names the setting when it is missing. Deleting an instance whose
  termination is already in flight (`OperationDenied.InstanceOperationInProgress`)
  now retries instead of reporting a fabricated "left running";
  `DescribeInvocationTasks` errors surface instead of being polled into a
  timeout; and a create whose machine never reaches RUNNING within 90 s reports
  that instead of returning a pending instance.
- **TAT commands get 15 minutes.** Tencent's `RunCommand` defaults `Timeout` to
  60 seconds and the provider never set it: `apt-get install docker` plus a cold
  image pull exceeds that on a fresh VM, and the live run watched a healthy VM's
  bootstrap die at that boundary. Commands that never reached the instance
  (`DELIVER_FAILED`, `START_FAILED`) are retried, since they never ran.
- **AWS provider, eight findings from reading it against what the scheduler
  assumes.** The SSM terminal-status mapping now treats only `Success` as
  success (the exit code AWS attaches to a cancelled or timed-out invocation is
  not something to rely on); a public IP without a subnet is refused up front
  with the setting named, instead of letting AWS answer with a parameter error
  that reads like a bug here; `RunInstances` carries a per-call `ClientToken`,
  so an SDK retry cannot become a second billing instance; a create naming a
  region other than `AWS_REGION` is refused instead of launching somewhere else
  while the record says otherwise. Also: `SANDRPOD_SPOT_AWS` now actually
  requests spot capacity (it was a silent no-op), instances launch with IMDSv2
  required and a hop limit of 1 (sandboxes are containers on that host), deleting
  an already-terminated instance is not an error, and only the "invocation not
  registered yet" error is retried while polling SSM. A create whose instance is
  not running when the waiter returns is now reported as a failure instead of
  being handed back as a pending VM.

## [0.13.4] - 2026-11-21

### Security

- **A worker credential can no longer use the sandbox API.** It exists for the
  tunnel handshake, the job poll, its own heartbeat, the enrolment exchange and
  the two calls an agent makes directly (capabilities, egress decisions). A
  compromised worker used to reach `POST /api/v1/sandboxes` like any tenant.

### Changed

- **Async creates are `PROVISIONING`, not `PENDING`, while a VM boots.** The
  resume pass only resumes `PENDING` rows, so a create that is legitimately
  taking minutes is no longer handed to a worker that does not exist yet. A row
  left `PROVISIONING` by a crash is put back after 30 minutes
  (`SANDRPOD_PROVISIONING_STALE_AFTER`).
- **Aliyun spot instances**: `SANDRPOD_SPOT_ALIYUN=true` (or `SANDRPOD_SPOT`)
  requests `SpotAsPriceGo` capacity. Off by default.

## [0.13.3] - 2026-11-20

### Fixed

- **An embedding build could not accept a provision token.** `VerifyProvisionToken`
  is exported so a program that supplies its own `Config.Authenticator` — the
  hosted product does — can resolve the per-VM credential the scheduler mints.
  Without it, that front door rejected every provisioned worker's handshake.

## [0.13.2] - 2026-11-20

### Fixed

- **The outbox could not resume a job it did not write.** The resume claim is a
  compare-and-swap on `updated_at` stored as text; it re-formatted the instant it
  read, which is only the same string when this process wrote the row. A job from
  an import, an operator's `psql` or an older build spelled the same instant
  differently (`…40.813130Z` vs `…40.81313Z`), the claim matched zero rows, and
  the delivery stayed PENDING forever with nothing in the log. The claim now uses
  the spelling the store holds (`Job.UpdatedAtRaw` / `RawTimeClaimer`), and the
  SQL store reads the column through `updated_at||''` so the SQLite driver stops
  re-rendering it. Regression tests on both backends.
- `ResumeStaleAfter` / `ResumeInterval` are overridable
  (`SANDRPOD_RESUME_STALE_AFTER` / `SANDRPOD_RESUME_INTERVAL`); the
  multi-instance check uses a 2 s tick instead of racing the production cadence.

### Security

- **Provisioned VMs no longer receive the platform token.** A VM the scheduler
  boots is handed a per-VM provision token instead: HMAC-signed with the platform
  secret, authenticated as a `worker` scoped to the tenant that requested the
  machine, and limited to the tunnel handshake, the job poll and its own
  heartbeat. The bootstrap hop (SSH against an unpinned host key, or a cloud
  run-command API) therefore leaks at worst one worker's credential, not an
  administrator key. See [docs/AUTH_AND_KEYS.md](docs/AUTH_AND_KEYS.md).

## [0.13.1] - 2026-11-20

### Fixed

- **Pinned creates persist `/workspace` by default.** The console always pins the
  chosen worker; that path skipped `PersistData=true`, so stopping a desktop
  sandbox lost its workspace. It now follows the same default as the scheduled
  path (`SANDRPOD_SANDBOX_PERSIST=false` still opts out).

## [0.13.0] - 2026-11-20

### Added

- **Opt-in gVisor runtime.** `runtime: "gvisor"` on a create (CLI
  `--runtime gvisor`) places the sandbox on a worker whose Docker daemon has
  `runsc` registered and creates it with that runtime. Workers advertise a
  `gvisor` capability only when `docker info` lists it; a request without a
  capable worker is refused with `409` rather than silently running under
  `runc`. The node installer installs and registers gVisor by default
  (`--no-gvisor` opts out). See [docs/GVISOR.md](docs/GVISOR.md).
- gVisor sandboxes get a real upstream resolver (`SANDRPOD_GVISOR_DNS`) and an
  `/etc/hosts` entry for their egress sidecar; Docker's embedded resolver at
  `127.0.0.11` is unreachable from netstack. Live egress updates move that
  entry to the replacement sidecar.
- **Snapshot/fork under gVisor is refused with `409`** instead of returning a
  valid-looking image that lacks the sandbox's writes: `docker commit` does not
  capture runsc filesystem state.

### Fixed

- **Duplicate containers on a slow create.** Delivery is at-least-once; two
  deliveries could both pass the "no existing container" check while the first
  was still pulling an image or booting gVisor. Creates are now serialized per
  sandbox name, and a retry that finds a running container returns it instead of
  replacing it.
- **Host-network workers can create sandboxes again.** `deploy/node-install.sh`
  runs the worker with `--network host`, where the hostname is the machine's,
  not a container id; the self-attach path treated it as a container name and
  failed with `No such container`.
- **The quickstart compose keeps the worker's identity.** `docker-compose.yml` and
  `docker-compose.local.yml` mounted only the Docker socket, so every
  `docker compose down/up` generated a new poder id; sandboxes still pointed at
  the dead record and answered `503 sandbox tunnel not available`. Both now mount
  `/var/lib/sandrpod` as a volume, as the production compose already did.
- Python SDK examples in the README use `E2B_DOMAIN` instead of the debug-only
  `E2B_API_URL`/`E2B_SANDBOX_URL` overrides.

## [0.12.1] - 2026-11-19

### Fixed

- **Fork returns to the worker that holds the snapshot.** A pinned create now
  follows the same tenant rule as normal placement, so an operator-owned sandbox
  can fork onto its source worker instead of being refused as another workspace's.
- **Snapshot ids are the tag Docker actually stores.** `create_snapshot` returns
  the familiar `repo:tag`, which is what `list_snapshots` and `delete_snapshot`
  see; the two spellings no longer disagree.
- Snapshot deletion removes both the local tag and the registry copy.

## [0.12.0] - 2026-11-19

The E2B surface became complete enough to run the official SDK without caveats,
and same-workspace sandboxes stopped sharing a network.

### Added

- **E2B snapshots** — `create_snapshot` / `list_snapshots` / `delete_snapshot`,
  mapped onto worker images; deletion clears the local tag and the registry copy.
- **E2B fork** — `fork` snapshots the source and starts the requested children on
  the worker that holds the image, returning per-child success/error.
- **E2B network updates** — `PUT /sandboxes/{id}/network` replaces a running
  sandbox's egress sidecar. Adding a first policy to a sandbox that never had one
  is refused with `409`, because Docker cannot move a live container.
- **Private ports** — `allowPublicTraffic=false` makes every public port of that
  sandbox require a signed URL or API key.
- E2B `cpuCount`, including reads back from the stored reservation; camelCase
  `allowOut`/`denyOut`/`allowPublicTraffic` are accepted alongside snake_case.
- Anonymous public-port traffic is rate-limited per client IP and sandbox
  (50 req/s, burst 100; `SANDRPOD_E2B_ANON_RATE`).

### Changed

- **Each non-egress sandbox gets its own bridge** (`sandrpod-s-<hash>`); the
  worker attaches itself and removes it with the sandbox.
- CPU, memory and storage have explicit defaults (1 vCPU / 1 GiB / 2 GiB) instead
  of reaching Docker as zero, which Docker reads as unlimited.
- Ownerless legacy sandbox and job records are admin-only.
- The egress sidecar image is pulled on demand instead of failing a policy create
  on a fresh worker.

## [0.11.1] - 2026-11-17

### Fixed

- Routing keys are DNS-label safe (`sb-<hex>`), so a display name can be used as
  a preview host label without breaking the wildcard hostname.

## [0.11.0] - 2026-11-17

### Added

- **Workspace-scoped sandbox names.** Two workspaces may both create
  `mysandbox`; every record also carries a global, immutable `routing_id` that
  preview hosts and API paths address.
- A racing create of a name that belongs to another workspace is refused before
  scheduling, not after a container exists.

## [0.10.3] - 2026-11-17

### Added

- **Worker enrolment.** A join token is now an invitation (one hour, one
  workspace) exchanged once for a per-machine worker key (180 days, revocable
  per machine). Workers persist the key and use it across restarts.
- Five desktop image variants, plus a headless toolbox with the Obscura browser
  MCP.
- `/install.sh` and `/agent.sh` are published with the docs site.

### Fixed

- Preview URLs are scoped to the sandbox owner.
- Agent-generated names widened to 32 bits to avoid collisions.

## [0.10.0] - 2026-11-16

### Fixed

- Desktop images survive container restarts, start in `/workspace`, and keep the
  dock and panel layout when the viewer resizes.
- MCP sandbox file tools call routes that exist; interactive PTY sessions start in
  the work tree.

## [0.9.0] - 2026-11-10

### Added

- **Desktop sandboxes**: KasmVNC viewer, CDP access, a desktop tool surface and
  persistence across container restarts.
- **GPU sandboxes**: device allocation, a glibc toolbox image, per-owner
  concurrency caps and an idle-TTL clamp.
- Snapshots that push to a registry, so a fork works on any worker; snapshot
  listing and deletion.
- Desktop, GPU and snapshot documentation pages.
- Kubernetes feasibility analysis.

## [0.8.0] - 2026-10-29

A worker no longer authenticates with the invitation a human pasted.

The join token was doing two jobs: getting a machine into the fleet once, and being
the credential it used forever after. Those want opposite lifetimes, and the
compromise broke a production fleet today — the token expired while the tunnel was
up (authentication happens at the handshake), and the next restart took the node out
of the console with nothing in it that said why.

### Added

- `POST /api/v1/poders/enroll`: a worker exchanges its invitation for a **worker
  key** bound to its poder id. A `Config` seam (`Enrolment`), nil in the standard
  build — a self-hosted server hands out static tokens and needs no exchange.
- The worker stores the key beside its poder id (`worker-key`, `0600`, atomic
  rename) and uses it across restarts, ignoring the token on its command line.

### Changed

- A **join token is an invitation**: one hour, one workspace, exchanged once. It is
  no longer a credential.
- A **worker key** is the credential: 180 days, bound to one machine, revocable per
  machine from the console (`GET`/`DELETE /portal/v1/worker-keys`).

### Verified

On the deployment: a worker started with `jn_…` logged
`Enrolled as worker poder-… — credential stored in /var/lib/sandrpod/worker-key`,
and a restart **with no token at all** logged
`Using the worker key from … (expires 2027-04-27)` and reconnected.

## [0.7.9] - 2026-10-29

### Fixed

- **`Tunnel dial failed: websocket: bad handshake`** — the library's wording for
  every rejection, and it hid the actual cause for hours: every join token had been
  revoked, so the worker was refused, went offline, and its record was reaped after
  ten minutes. The dial now reports the status code and what to do about it: 401/403
  is a credential problem (issue a new token and restart), 410 is "this worker was
  deleted, re-attach it".

## [0.7.8] - 2026-10-29

### Fixed

- **`zsh: locking failed for ~/.zsh_history`** — 0.7.7 allowed writing the history
  file and the shell still complained, because the file it actually writes is the
  sibling temp file: zsh rewrites history by writing `.zsh_history.new` and renaming
  it over the original, and `compinit` writes `.zcompdump-<host>-<version>`. One
  regex now covers the shell state files at the top level of the user's own home
  (`.zsh_history`, `.zcompdump`, `.bash_history`, `.zsh_sessions`, and their
  suffixed forms) and nothing else.

Found by bisecting with a three-line probe rather than guessing: open+`fcntl` lock,
write `.new`, rename. Under the profile the first two passed and the third was
refused, which named the path precisely.

Verified through a real PTY session: three interactive starts, zero warnings of any
kind, and `execute` on the same sandbox returns empty stderr.

## [0.7.7] - 2026-10-29

### Fixed

- **`compdef:95: can't set tty pgrp: operation not permitted`** — with the preference
  noise gone, the next layer of the same problem was visible. Claiming a terminal is
  an `ioctl`, not a read or a write, so the profile needs
  `(allow file-ioctl (subpath "/dev"))`. Without it a login shell could not take the
  tty: zsh complained at every interactive start and job control (Ctrl-C, `fg`,
  `bg`) did not work inside a device sandbox.
- **`zsh: locking failed for ~/.zsh_history: operation not permitted`** — `rc` files
  set `HISTFILE` to `~/.zsh_history` regardless of the environment, so a shell in a
  read-only home warns on start and saves nothing. The profile now allows writes to
  exactly three files — `~/.zsh_history`, its lock, `~/.bash_history` — and to nothing
  else outside the work tree. The shell also gets `HISTFILE` inside the work tree, so
  a sandbox that keeps no host history keeps its own.

Verified through a real PTY session against an agent on macOS: three consecutive
interactive starts, zero warnings.

## [0.7.6] - 2026-10-29

### Fixed

- **`sandbox_extension_issue_file failed for …` on a launchd-installed agent.**
  0.7.5 allowed *reading* the preference plists, which is not what a daemon needs:
  it asks cfprefsd for settings over XPC and the kernel hands it a **sandbox
  extension** for the file. Without `file-issue-extension` on the preference roots
  and `cfprefsd` in `mach-lookup`, the request is refused and libsystem prints one
  line per file on the stderr of every command that reads a setting — seven lines
  ahead of an ordinary `curl`'s output.

  The earlier explanation (a sandbox created before the upgrade) was wrong: the
  variable is how the agent was started. Agents run in the foreground are clean;
  ones started by launchd — i.e. by the installer — are not.

  The profile now allows both, scoped to the preference roots and the two cfprefsd
  services, and `ProcessResult.Stderr` drops those lines if they still appear. Other
  sandbox refusals are kept: they are the evidence the sandbox works.

## [0.7.5] - 2026-10-29

### Fixed

- **A denied preference read printed an error into every command's output.** Under
  the seatbelt profile, any process that touches CFPreferences asks the kernel for a
  sandbox extension on `/Library/Preferences`, `~/Library/Preferences` and the managed
  variants; the refusal printed, on stderr, once per file:

  ```
  sandbox_extension_issue_file failed for /Library/Managed Preferences/…:
  1 (Operation not permitted)
  ```

  So an ordinary `curl` in a device sandbox came back with seven alarming lines
  before its output. Reading global preferences is not a persistence vector — writing
  them is, and that stays denied — so the profile allows the read now. Verified:
  `stderr` empty, no `sandbox_extension_issue_file` lines, `http=200`.

## [0.7.4] - 2026-10-29

The one-line cause of everything in 0.7.2 and 0.7.3: the resumer never looked at
`job.Status`.

`ListJobs` returns every row, and the only gate was age. So **every** create job ever
recorded was re-delivered every minute or so, forever — completed ones included. On a
worker that is one new container per minute per sandbox name, each with its own egress
network, until docker runs out of addresses; on a laptop worker it is the same, with
the added excitement of the machine filling up.

The fixes in 0.7.2 and 0.7.3 were real and are kept — the delivery window, the
completion write, the idempotent create, the liveness reapers — but they were treating
symptoms of this. With the status filter, a finished job is finished.

### Fixed

- The resumer skips jobs that are not `PENDING`. A test asserts a completed job is
  never re-delivered.

## [0.7.3] - 2026-10-29

The same evening, from watching 0.7.2 run for ten minutes.

### Fixed

- **A resumed delivery was never marked complete.** The resumer delivered the job,
  logged it, and left it PENDING — so the next pass delivered it again, once a
  minute, for as long as the record lived. On a worker that looked like
  "Creating sandbox: smoke6" every 60 seconds.
- **Creating a container was not idempotent.** Because delivery is at-least-once, a
  retry must land on the same sandbox; instead each attempt made a new `sp-…`
  container (and its egress network). `CreatePod` now removes any existing container
  labelled with that sandbox name first, which is what makes the retry a retry.
- **A worker that stopped heartbeating stayed ONLINE forever.** The liveness and
  reclamation reapers were started from `Main()` too, so an embedding build never
  ran them: a killed agent still showed "ONLINE, usage=70/10" and counted against
  placement for as long as the process was gone. `New` now starts them.

## [0.7.2] - 2026-10-29

Two hours after 0.7.1, from running it. The resumer told the truth about a lost
delivery and then kept telling it about every delivery ever lost.

### Fixed

- **A pending create with no sandbox record is delivered again.** The create writes
  the job first and the record second, so that state is a delivery that never got
  going — which is what this pass exists for. 0.7.1's parent commit had made it a
  permanent failure, and the multi-instance check had been red since.
- **Only deliveries inside the window are retried.** With that restored, the pending
  jobs of sandboxes deleted days earlier came back: each one recreated its sandbox,
  its egress network and its container, on a real worker until docker ran out of
  addresses (`all predefined address pools have been fully subnetted`) and every new
  create failed. A job older than 40 minutes is now failed with a reason.
- **Deleting a sandbox finishes its pending creates**, so the resumer cannot deliver
  one and resurrect what somebody removed.

## [0.7.1] - 2026-10-29

The release that made the cloud path real. Driving a live Aliyun deployment from the
console found five defects that between them made every `provider_type` other than
`local` fail — each one in a different layer, each one pointing somewhere else. Also
the lifecycle of a device agent, and an installer for a machine that has nothing on it.

### Added

- `deploy/node-install.sh`: a guided installer for a fresh worker — data disk, swap,
  Docker from a China-reachable mirror, registry mirrors, the sysctls development
  tooling needs, and the two images it will pull. `--dry-run` prints the plan.
- `deploy/agent-install.sh` (published at `docs.sandrpod.com/agent.sh`): turns a
  machine into a sandbox — installs the release binary, writes a systemd unit or
  launchd plist, and confines it by default.
- `/api/v1/capabilities` reports `providers`: which substrates this deployment can
  actually provision, so a client can stop offering the others.
- A device agent can be attached by a workspace, not only by an operator.
- [docs/UPSTREAM_CHANGES.md](docs/UPSTREAM_CHANGES.md): for each release, what
  breaks, who it breaks, and how to roll back.

### Fixed

- **An embedding build registered no cloud providers at all.** Registration lived in
  `Main()`, which a commercial build never runs, so every provider answered
  `provider aws not found` — after the customer had filled in a region and a size.
- **Provisioned VMs were told to dial `127.0.0.1`.** The address handed to a worker
  was the loopback fallback, so a cloud VM connected to itself and the create timed
  out waiting for a worker that could never arrive.
- **Cloud Assistant's 60-second default killed the Docker install, and a timeout
  counted as success.** The bootstrap then ran `docker run` on a machine with no
  Docker and reported `docker: command not found` after it had been terminated. The
  command timeout is 10 minutes now and `Timeout`/`Stopped` are failures.
- **The first create pulled a 550 MB image inside a two-minute budget.** The container
  appeared after the caller was told the create had failed, with no record pointing at
  it. The image is pre-pulled during bootstrap.
- **The idle reaper never ran in an embedding build**, so every cloud VM provisioned
  for a sandbox stayed up and billed after the sandbox was deleted. It also judged
  "empty" by container count, so an orphan container pinned a machine alive.
- **A delete leaked the egress sidecar, on every delete.** Create named the sidecar
  after the container's name; delete looked it up by the container's ID and treated
  "not found" as success. One container and one bridge network per egress sandbox.
- **Deleting a device sandbox did not stick.** The delete dropped a pointer instead of
  the connection, so the agent kept the socket, believed it was still serving, and a
  reconnect recreated the record. Deleted names are tombstoned, the tunnel is closed
  for real, and an agent told `410` stops and exits.
- **A provisioned VM's worker belonged to nobody.** It registered with the platform
  token, so it was invisible in the workspace that paid for it and eligible for every
  other tenant's sandboxes. It inherits the requesting workspace now.
- A closed tunnel left the peer blocked on a read: `Close` shut the yamux session and
  not the transport.
- `agent.sh` exited silently on macOS — `getent` does not exist there, and `set -e`
  turned that into a script that printed two lines and stopped.
- The images could not be built without buildx: `FROM --platform=$BUILDPLATFORM` with
  the variable unset is a parse error on its first line.

### Changed

- The project positions itself as a **production service**, not a prototype: version
  support policy, upgrade guarantees and support channels are in the README.
- A device agent is confined by default: it runs as the invoking user, writes only
  under `~/sandrpod-work` (plus the system temp dir), gates the rest, and uses the
  kernel sandbox where the platform has one. `--full-machine` opens all of it and
  says so.
- Both installers accept `--flag=value`, the form the console prints.

## [0.7.0] - 2026-10-27

The control plane becomes a library, and tenant isolation reaches the paths it
had missed. Release notes (what changed, the upgrade order, the breaking Go API
changes, the limits) are in [docs/RELEASE_NOTES.md](docs/RELEASE_NOTES.md).

### Added

- `pkg/server`: `New`, `Main`, `NewE2BGateway` — the API server as an importable
  package, with its flags bound to a private FlagSet.
- `Config.Authenticator`, `Config.Admission`, `Config.Events`: three seams an
  embedding build supplies.
- `RoleWorker` and `workerRoute`: a join token can handshake and poll, nothing else.
- `Config.E2BAPIKeys`: the E2B surface resolves its own keys and carries the tenant.

### Fixed

- Async create dropped the tenant, so a sandbox could land on another tenant's
  worker; the grace-period fallback used the unscoped selector.
- A refusal at the create choke point left the sandbox `PENDING` forever.
- `sandbox.deleted` events carried no owner or resources, so metering lost them.
- An embedding build's `-port`/`-db` panicked with `flag redefined`.
- `poder` heartbeats from join-token workers were rejected (403), leaving the
  worker online but stale.
- Sandbox creation pulled the toolbox image unconditionally (4.2s → 230ms).
- `poder` reported `0.5` as host CPU/memory when `/proc` was unreadable; it now
  reports `-1`, and reads `/proc` directly instead of gating on a docker call.
- A browser terminal's resize frame was written into the shell.
- The playground's fleet phase skipped itself on CI instead of failing.

## [0.6.0] - 2026-10-25

The release notes for this version — what it adds, the upgrade order, the breaking
Go API changes and the known limits — are in [docs/RELEASE_NOTES.md](docs/RELEASE_NOTES.md).

### Upgrade notes

Read this before tagging a release: everything below is what an *existing*
deployment can notice.

- **Defaults are unchanged.** Every feature added in this cycle is opt-in
  (`-os-sandbox`, `-egress-mode`, `-credential-mask`, `-mandatory-deny-depth`
  is inert without a gate). An upgrade that changes no flags behaves exactly as
  before, including on the agent path.
- **Storage and wire format are additive.** `sandboxes.egress_policy` is an
  `ADD COLUMN … DEFAULT ''` migration, and every new JSON field is
  `omitempty`/ignored-if-unknown, so an old binary can still read a database and
  a payload produced by a new one. Rolling either direction is safe.
- **Mixed-version fleets are now detected, not trusted.** A worker advertises
  what it can enforce on the tunnel handshake (`X-Poder-Capabilities`), and the
  control plane refuses to schedule a sandbox that asks for a policy onto one
  that does not advertise `egress` — `409` with "worker capability unavailable",
  rather than a sandbox reported as walled that runs with no route policy. A
  worker from before this change advertises nothing, so it is refused; upgrade
  poders *or* drop the policy. (The refusal is per-capability, so a plain
  sandbox still schedules onto an old worker.)
- **New agent with an old server**: `-egress-mode=server` polls
  `GET /api/v1/sandboxes/{name}/egress`, and `decider` calls
  `POST /api/v1/policy/decide`. Both are new endpoints; against an old server
  they 404, and both modes then **deny all egress** (fail-closed by design).
  Upgrade the server first if you intend to use them.
- **Go API (only for importers of `pkg/...`)**: `permission.AuditSink.Record`
  gained a `modelReason` parameter — an interface implementer will fail to
  compile until it adds one. `egress.Server.SOCKSURL()` now returns `""` when the
  proxy listens on a unix socket instead of a malformed URL. Everything else in
  this cycle is additive at the Go level.
- **Image tags**: a release publishes `<version>` **and moves `latest`**. Running
  containers keep the image they were started with (Docker does not re-pull on
  restart); anything that pulls `latest` explicitly, or starts on a machine
  without the image, gets the new one. Pin tags in production if that timing
  matters.

### Added

- **The E2B surface scopes placement like every other surface.** `e2bcompat.Config`
  gained an optional `Authz func(key) (Identity, bool)` — the richer form of
  `Auth`, which can also report the caller's tenant — and `NewSandbox` carries
  that tenant to the backend on a field that is not part of E2B's wire format.
  A hosted build that issues workspace-scoped keys now gets tenant-scoped
  placement on `/v2/sandboxes` too, instead of sandboxes landing wherever there
  was capacity. `Auth` keeps working unchanged for hosts that only have names;
  `Authz` wins when both are set.

### Added

- **Sandbox create latency: 4.2s → 230ms (p50, measured).** The pode called
  `ImagePull` on every create, which costs a registry round-trip even when the
  image is already local (1.8s here) — the single largest part of the cold
  start. It now inspects first and pulls only when the image is missing, so a
  warm host creates a sandbox in about 230ms and the nightly playground asserts
  a 1.5s budget. The GTM target of "under 500ms" was reached without the
  snapshot/warm-pool work that was planned for it.

- **The mixed-version refusals are re-proven every night.** The playground's
  legacy phase starts a second control plane with `-emulate-legacy` (404 on
  `/api/v1/capabilities`, as an older build does) and a worker container that
  advertises nothing, then asserts all four facts: the agent refuses that control
  plane with the upgrade message, a policy on that worker is refused `409`, the
  message names the capability, and a sandbox *without* a policy still runs.
  Both flags are TEST ONLY and only remove what the binary claims — they cannot
  widen anything — and both log a warning at startup. The failure they guard
  against is silent (a sandbox reported RUNNING with no route policy), which is
  what makes it worth a nightly rather than a paragraph.

### Added

- **The control plane states its capabilities, and the agent refuses a server it
  cannot rely on** (`GET /api/v1/capabilities` -> `egress_policy`,
  `egress_decider`). `-egress-mode=server|decider` probe it at startup: an older
  server has no such route, and the agent now exits with
  `the control plane at ... has no /api/v1/capabilities - it predates "egress_policy"...`
  instead of starting deny-all and making every connection in the sandbox fail as
  if the network were down. A 404 is the honest signal here: an absent route
  cannot mean "not registered yet" the way a missing record can. Verified against
  a server without the route and against a current one, where both modes start
  and register.

### Added

- **The TypeScript SDK can manage egress**: `createSandbox(..., { network })` and
  `getEgress`/`setEgress`/`clearEgress`, mirroring the Python client. Verified
  against a live server from Node (create with a policy, read it back, replace,
  execute, clear, delete).
- **The CLI takes the common case as flags**: `--allow-domain` / `--deny-domain`
  (repeatable) on `create` and `egress set`, merged into a `--egress-policy` file
  when both are given. `egress set` now requires only one of the two.
- **The playground proves the fleet path too**: a policy created through the CLI,
  enforced by the real sidecar in a real container (allowed host 200, denied host
  403 with `X-Deny-Reason: denied_domain`). It builds the worker and the egress
  sidecar from the tree under test — its first version used the published
  `poder:latest`, which predates the egress work, ignored the `network` field and
  ran the sandbox completely unwalled while reporting `RUNNING`. That is the
  mixed-version hazard in the upgrade notes, reproduced: the phase now builds
  from source and skips loudly when an image is unavailable.

- **The CLI can manage egress.** `create --egress-policy file.json` pins the
  allow-list at creation, and `egress get` / `egress set` / `egress clear` read
  and edit it afterwards (`set` takes a file, `-` for stdin, or inline JSON; the
  server's validation errors surface as-is). `egress clear` needed a new
  `DELETE /api/v1/sandboxes/{name}/egress`, because `PUT {}` is not "unset" — an
  empty policy is a wall with an empty allow-list. Both distinctions are in the
  help text, and `CLIClient` grew `get_egress`/`set_egress`/`clear_egress` plus
  a `network=` argument on both create paths for anyone using it as a SDK.

### Fixed

- **The langchain backend did not follow the sandbox protocol in three places.**
  Checked against langchain's own `SandboxIntegrationTests` (86 tests) and
  against deepagents' `LocalShellBackend` as a control: `write` overwrote an
  existing file where the protocol says "error if file exists" (and `edit` is the
  path for changing one); `read(limit=0)` returned the whole file instead of
  nothing; and `upload_files` did not create the parent directory, which the
  protocol makes it responsible for — that single omission accounted for seven
  failing conformance cases. 69/86 pass now, and every remaining failure is one
  deepagents' own backend fails too, with 18 the other way (we pass where it
  does not).

### Fixed

A review of everything borrowed from sandbox-runtime found and fixed these.
Each one has a regression test; the two marked “playground” were found by
running the assembled product.

- **The interactive PTY path never went through the sandbox.**
  `ProcManager.Start` returned from its PTY branch before `wrapSandbox`, so
  `POST /procmgr/start` with `pty: true` ran a shell completely outside
  bubblewrap/Seatbelt — the one path an interactive session uses.
- **A SigV4 request was never re-signed when masking was on.** Header
  substitution rewrote the credential scope to the real access key *before*
  `ResignAWS` looked for the sentinel, so the lookup missed and the request went
  upstream with a signature over a key id it did not match: every masked AWS
  call failed with `SignatureDoesNotMatch`. Re-signing now recognises both
  spellings, and the canonical query is built from the raw bytes the client
  signed instead of re-encoded parsed values.
- **The terminated path forwarded the proxy's own headers upstream**, including
  `Proxy-Authorization`, which carries the sandbox token. Hop-by-hop headers are
  stripped before forwarding, and the `Connection:` token list is now honoured
  (the HTTP path deleted `Connection` before reading it, so marked headers
  travelled anyway).
- **A masked credentials file inside a hardlocked directory was invisible.**
  The substitution was mounted before the hardlock masks, and the default seeds
  hardlock `~/.aws` wholesale — so the documented `-credential-mask-files
  ~/.aws/credentials` produced a sandbox with no credentials file at all.
  Substitutions are mounted last, and a missing sentinel copy now refuses the
  spawn instead of falling back to the real file.
- **An inherited `NO_PROXY` silently disabled the proxy.** The child environment
  is the agent's environment plus ours, so a `NO_PROXY` from the launching shell
  survived and every proxy-aware client went direct. It is set empty now, and
  `ALL_PROXY` is omitted entirely when the proxy listens on a unix socket.
- **The SOCKS tunnel dropped bytes the client sent with the handshake.** The
  handshake parser buffers up to 4 KiB; splicing the raw connection discarded
  whatever a pipelining client had already sent. The buffered reader is now
  re-attached, as the HTTP CONNECT path already did.
- **A transient accept error permanently killed a listener** (SOCKS, and the
  relay's equivalent), and the relay wrapper ran the command even when the relay
  never started — with no proxy and no diagnostic. Both retry or fail loudly
  now, and the relay's own log goes to a file instead of the command's stderr.
- **`.github/config` was shaded read-only as if it were git's config** in the
  kernel plan (a `contains ".git"` test matches `.github`), while the gate
  allowed it: the two layers disagreed about the same path.
- **A sandbox could unlink its own proxy socket.** The socket directory is in
  `/tmp`, which is bound writable; the read-only bind over it now comes after
  the writable binds, so it wins.
- **Path lists were not symlink-resolved.** bubblewrap refuses to mount on a
  symlink destination (dotfile-managed `~/.aws` is a symlink), and Seatbelt
  matches resolved paths (`/var` vs `/private/var` on macOS): every plan now
  carries resolved paths.
- **`CreatePod` could leave an orphaned container** when a step after
  `ContainerCreate` failed, which also blocked removal of the per-pod egress
  network.
- Smaller: the truncated-upstream-body case now aborts instead of delivering a
  well-formed short response; token/argument refusals are counted and audited
  like every other refusal (the stats used to stay at zero); the decider cache is
  bounded; a trailing-dot allow entry (`example.com.`) matches; an interface
  enumeration failure denies instead of allowing for 30 seconds; an out-of-range
  CONNECT port is a 400 rather than a silent 443; the 502 body no longer carries
  the vetted IP.
- **The sandbox policy is rebuilt for every spawn** (`SetSandboxPolicyFunc`), so
  a `.git` created inside the sandbox, a hardlock unlocked in the tray, or a
  rotated credentials file reaches the kernel and not only the gate. It also
  drops `--cap-drop ALL` and `--unshare-ipc`/`--unshare-uts` into the plan, and
  the plan is what the probe now exercises.

### Added

- **The playground as a script, and a nightly job that runs it**
  (`hack/playground/run.sh`, `.github/workflows/playground.yml`). The manual
  walkthrough in `docs/PLAYGROUND.md` §B is now one command: it builds the agent
  for Linux, starts a control plane and an upstream, runs the agent in a
  privileged container with every layer on, and asserts each outcome — the
  hard-locked key is unreadable, a git hook cannot be written, `.git/config`
  stays readable, an allow-listed host answers, an unlisted one is refused with
  `X-Deny-Reason`, the sandbox holds a sentinel while the upstream logs the real
  key, a cleartext credential is refused, and the audit records the termination
  with the credential name. It exits non-zero with the failing assertion named,
  keeps the containers on failure, and cleans up otherwise. Nightly plus on PRs
  that touch egress, sandbox, the gate or the agent — it needs `--privileged`
  and two containers, and its first run found four bugs that only appear once
  the layers are assembled.

- **`docs/APP_INTEGRATION.md` and `docs/PLAYGROUND.md`** (both with Chinese
  versions). The first answers "what does upgrading do to my application": the
  API diff is empty, three things are visible inside the sandbox, four kinds of
  tool are expected to break, and the three deployment profiles are spelled out.
  The second is a manual walkthrough that verifies every layer end to end — the
  gate, the kernel floor, the network namespace, the egress policy and
  credential masking — with the real output of each check, plus
  `hack/playground/echo`, a sixty-line TLS upstream that reports the
  `Authorization` header it received so masking can be verified without a third
  party.

### Fixed

- **The OS sandbox never actually ran through the toolbox.** `Resolve` returned
  `bwrap` as a bare name, and `wrapSandbox` assigned it to `exec.Cmd.Path`, which
  `execve` takes verbatim: every `Execute` with `-os-sandbox` failed with
  `fork/exec bwrap: no such file or directory`. The path is now resolved by
  `exec.LookPath` in `Resolve` and again defensively in `wrapSandbox`. The
  automated sandbox tests missed it because they call `Command()` and hand the
  result to `exec.Command`, which does the lookup themselves; the playground
  found it in the first command it ran.
- **Masking silently dropped the proxy environment.** `applyEgressChildEnv` set
  the child environment, then the credential path set it again with only the
  sentinels and the trust bundle, so `HTTP_PROXY` vanished and every request in
  the sandbox failed to connect. The two now build one list.
- **Only port 443 was ever terminated**, so a masked credential sent to any other
  HTTPS port arrived upstream as a sentinel. `-credential-terminate-ports`
  (default `443`) makes the set explicit, and an unparsable value fails startup.
- **Credential use did not reach the audit trail.** The egress event carried
  `Terminated`/`Credentials` but neither `audit.Event` nor the agent's adapter
  mapped them, and allowed events were dropped unless `LogAllowed` was on.
  "Which secret went to which host" is recorded now even when allowed-logging is
  off — names only, never values.
- **A terminated request dropped a non-443 port from the Host header**, which
  made a terminated tunnel behave differently from an opaque one for upstreams
  that build absolute links.

- **Credentials the agent can use but not read** (`-credential-mask`,
  `docs/CREDENTIALS.md`). A key in the sandbox's environment is a key the model
  can print: masked credentials are replaced with `fake_value_<uuid4>` sentinels
  and substituted back by the egress proxy on the way out — in headers, in
  bodies (length-preserving, so `Content-Length` stays valid), in credentials
  files bound over the originals, and in AWS SigV4 signatures, which are
  re-signed with the real secret and checked against AWS's published example.
  This requires terminating TLS for allow-listed hosts, which is a real loss:
  the sandbox's certificate is ours, pinning breaks, and mTLS cannot work. That
  is why it is opt-in, per-host excludable (`-credential-terminate-exclude`
  keeps mTLS and pinned hosts opaque, without masking), and why a masked
  credential over plain HTTP is refused rather than leaked. The proxy records
  which credential went where, and marks the connection `terminated` — breaking
  end-to-end TLS should be a visible event, not a footnote. Verified end to end
  in a real network namespace: a sandboxed process with no route fetches HTTPS
  through the relay, the upstream reads the real key, and the sandbox's own
  output never contains it.

### Added

- **Decider mode: per-connection verdicts from the control plane**
  (`-egress-mode=decider`, `POST /api/v1/policy/decide`). `-egress-mode=server`
  polls a copy of the policy; this one holds no rules at all and asks for every
  destination, so a tightened rule applies to the next connection instead of the
  next sync, and the server sees each decision as it happens. A decider that
  cannot answer is a denial (`X-Deny-Reason: decider_unavailable`), never an
  allow — an unreachable policy server must not become an open proxy — and a
  10-second per-destination cache keeps a page load from becoming a round trip
  per socket. The address check (loopback, link-local, cloud metadata, own
  addresses) stays local: name resolution is not a policy question and should
  not depend on the network.

- **Every refusal now carries two explanations.** `Reason` stays the localized
  string the person sees in the consent dialog; `ModelReason` is one line of
  English with what was refused and what to do instead, and it is what the tool
  result hands back to the agent (`Decision.Explanation()`). Both land in the
  audit record (`reason`, `model_reason`), so "why did the agent keep retrying"
  has an answer. A localized UI string surfaced to a model is noise it cannot
  act on; an English imperative in a dialog reads as a bug to the human.

- **macOS egress is narrowed to the proxy.** No network namespace exists there,
  so with egress enforcing the Seatbelt profile allows outbound to exactly one
  destination, `localhost:<proxy port>`. A process that ignores `HTTP_PROXY` can
  still open a socket — to the proxy, and nowhere else.

- **Mandatory deny: the persistence paths inside a work tree stay write-only
  protected, whatever was granted.** Granting `work_dir` used to mean "write
  anything under it", which included `.git/hooks/pre-commit` — a file that
  survives every later sandbox and runs on the host at the next `git commit` —
  plus `.bashrc`, `.mcp.json` (which configures what the agent itself may run)
  and IDE launch configs. Those are now refused on write even with an explicit
  rw grant, sit above the `work_dir` shortcut in the gate, and stay readable
  (a build may need to read `.git/config`). The same list is handed to the OS
  sandbox: `--ro-bind` islands over the writable tree on Linux, a trailing
  `deny file-write*` on macOS, found by a bounded walk of the tree
  (`-mandatory-deny-depth`, default 3). Verified against a real sandboxed
  process: the hook reads, the write fails, the host's copy is untouched, and
  an ordinary file in the same tree is still writable.


- **The network namespace on Linux, with a relay so the proxy survives it.**
  With `-os-sandbox=bwrap|auto` and egress enforcing, a sandboxed process now
  runs in its own network namespace (`--unshare-net`): loopback and nothing
  else — no route, no DNS, no host services. The egress proxy moves to a unix
  socket for that mode (`egress.Options.UnixSocketPath`), the socket directory
  and the agent binary (which doubles as the relay, `sandrpod-agent relay …`)
  are bound into the sandbox read-only, and a shell wrapper starts the relay,
  waits for its ready file, then `exec "$@"` — the argv travels through `$@` so
  arbitrary code is never re-parsed. Proxy variables inside point at
  `127.0.0.1:3128`, the relay. A process that ignores them now reaches nothing
  at all: on Linux with this on, the laptop's egress is a wall, not a filter.
  Verified end to end in a privileged container
  (`TestNetnsRelay_ProxyIsTheOnlyWayOut`): no route without the proxy, an
  allow-listed host through relay → proxy, an unlisted host refused. macOS has
  no equivalent and stays a filter for proxy-unaware processes.

- **An OS sandbox for spawned processes** (`pkg/sandbox`, `-os-sandbox`,
  `SANDRPOD_OS_SANDBOX`). The gate covers the file API and the egress proxy
  covers proxy-aware clients; neither sees a process that calls `open(2)` or
  `connect(2)` directly, which is what `Execute` and the PTY are. With this on,
  every process the toolbox spawns runs under bubblewrap (Linux) or Seatbelt
  (macOS) with a read-only root, a writable `work_dir` and the permission
  store's hardlocks masked — `~/.ssh` is unreadable to `open()`, not just to the
  file API. One list of sensitive paths, enforced in two places. `auto`
  degrades loudly when the backend cannot run; `bwrap`/`seatbelt` refuse to
  start rather than run unprotected. Linux is verified against a real sandboxed
  process (`pkg/sandbox/bwrap_linux_test.go`, run in a privileged container);
  macOS is experimental — `sandbox-exec` cannot be exercised inside an
  already-sandboxed shell, which is where it was written — and is gated behind
  its own probe. The network namespace is implemented but off by default: the
  egress proxy lives on the host's loopback, so taking the network away needs
  the relay that has not been built yet.

- **Egress policy for agent mode** — `pkg/egress`, `-egress-mode=enforce`,
  `-egress-policy <file>`. The agent starts an HTTP and a SOCKS5 proxy on
  loopback behind a per-process token, and hands every process the toolbox
  spawns (one-shot `Execute`, session shells, PTY, the code-interpreter kernel,
  procmgr starts) the proxy address through the new
  `toolbox.SetChildEnv`/`ChildEnv` plumbing. A connection is allowed only when
  an allow-list entry covers the destination **and** the address check passes:
  an allowed hostname is resolved once and refused if it lands in loopback,
  link-local, a cloud metadata endpoint or one of this host's own addresses, so
  allowing `*.example.com` does not also allow `169.254.169.254`. Refusals are
  a 403 with `X-Deny-Reason` plus a sentence the model can act on, and are
  audited as `source: "egress"` with the destination, the deciding rule and the
  resolved address. A policy file that fails to parse, or a typo'd key, is a
  startup error rather than an empty allow-list. This is a filter over tools
  that honour `HTTP_PROXY`, not a kernel boundary: `docs/EGRESS_POLICY.md`
  states where the line is, what is still missing (a network namespace /
  Seatbelt for processes that ignore the environment), and why TLS
  interception and credential masking are not in it yet.

- **Container sandboxes enforce the egress policy with Docker's network
  isolation, not with environment variables alone.** A pod created with a policy
  gets a per-pod `Internal: true` bridge network (no masquerade rule, so no route
  off the machine and no DNS beyond the embedded resolver), a `cmd/egress-proxy`
  sidecar joined to that network and to an ordinary one, and an environment
  pointing at it on fixed ports. The sandbox container joins the internal network
  only, so the proxy is the single way out — `--noproxy '*'` no longer reaches
  anything, which is the difference between this and the laptop case. A poder
  running as a container joins each pod's internal network so the toolbox stays
  reachable; a poder on a Linux host needs nothing. If the proxy cannot be stood
  up, `CreatePod` fails rather than starting a sandbox whose policy nobody
  enforces. New image: `docker/Dockerfile.egress` / `make docker-egress`
  (`ghcr.io/sandrpod/egress-proxy`, override with `SANDRPOD_EGRESS_IMAGE`).

- **The egress policy now travels with the sandbox instead of living on the
  machine.** `POST /api/v1/sandboxes` accepts a `network` block, validated at
  create time (a policy that does not parse is a 400, before any provisioning),
  stored on the sandbox record (`sandboxes.egress_policy`, an additive column
  migration) and served at `GET /api/v1/sandboxes/{name}/egress` — the endpoint
  the sandbox itself polls. `PUT` replaces the policy of a running sandbox and
  applies to its next connection, which is what makes "tighten this sandbox
  now" a call rather than a redeploy. The agent gains `-egress-mode=server`: it
  starts its proxy with an empty policy (deny all) and hot-swaps the policy it
  fetches every `-egress-sync`, so the window between "the sandbox is
  reachable" and "the policy has arrived" is closed rather than open. Both the
  fetch and the swap are fail-closed: a control plane that never answers leaves
  the sandbox without egress and says so in the log, and a 500 keeps the last
  policy that parsed rather than widening to "no policy".

### Fixed

- **A broad `work_dir` silently re-opened every hardlock.** The permission gate
  tested `work_dir` before the hardlock list, and `work_dir` defaults to the
  directory `sandrpod-agent` was started from (`-work-dir` unset →
  `os.Getwd()`). Launched from a home directory — the ordinary double-click or
  launchd case — `work_dir` was `$HOME`, so `~/.ssh`, `~/.aws` and
  `~/.sandrpod/permissions.json` all matched the silent-allow branch first: none
  of the seeded hardlocks ever ran, and the gate could rewrite its own rules
  through the file API. The hardlock branch now runs before every allow path,
  and the agent logs a warning when its `work_dir` contains hardlocked paths
  (with the advice to scope it with `-work-dir`). Regression tests pin the
  order: `TestCheck_HardlockBeatsWorkDir`,
  `TestCheck_HardlockBeatsWorkDir_PolicyFileNotWritable` and
  `TestHardlocksUnder`. Found while comparing our boundary with Anthropic's
  [sandbox-runtime](https://github.com/anthropics/sandbox-runtime), which makes
  the same invariant explicit — a mandatory deny applies inside an allowed
  root. See `docs/SANDBOX_RUNTIME_ANALYSIS.md` §4.5.

## [0.5.5] — 2026-08

The second half of the leak 0.5.4 started on: same mistake, different resource,
and this one shows up in none of the places that caught the first.

### Fixed
- **The tunnel leaked a yamux stream per completed streaming request.**
  `StreamClient()` built a fresh `http.Transport` on every call and both call
  sites discarded it — the same mistake as the tray's in 0.5.4, on a different
  resource. A response that finishes cleanly is read to EOF, which returns its
  stream to the discarded Transport's idle pool instead of closing it, and
  nothing ever collects it. One stream stranded at each end per successful
  `/stream` or MCP proxy request, for the life of the tunnel — invisible to
  `lsof`, so the signals that caught the tray bug would never have shown this
  one. Watch goroutine count and RSS on a long-uptime server instead. Reported
  in #28.

### Changed
- CI checks `gofmt`. Four files had been unformatted for an unknown length of
  time — `vet`, `build` and `test` have no opinion about formatting, so nothing
  was going to report it.

## [0.5.4] — 2026-07

### Fixed
- **The tray leaked a file descriptor pair every ten seconds.** Its MCP admin
  client built a fresh `http.Transport` per call, and a discarded Transport does
  not close the idle connections left in its pool — the garbage collector will
  not do it for you. The menu refreshes on a ten-second ticker, so this cost
  ~8,600 descriptors a day on each side. Observed in the wild after 6 days 19
  hours: 34,315 descriptors held by the tray and 34,314 by the agent, 57% of the
  machine's file table between them, which starved unrelated software — Docker
  could no longer open files for bind mounts, and containers reported imports as
  missing rather than as failures. The client is now a single instance for the
  process, with a bounded idle pool. The agent side was never at fault: it
  releases its half as soon as the peer goes away.

## [0.5.3] — 2026-07

Everything here was found by running real clients against a real deployment —
the unmodified E2B SDK over wildcard TLS, `sandrpod-cli` end to end, and
deepagents through both of its integration paths. None of it showed up in unit
tests, and three of the four failed *silently*, returning something that looked
like an answer.

### Added
- **`scripts/cli-sweep.py`** — an acceptance sweep for `sandrpod-cli` against a
  live deployment, shelling out to the real binary so what is tested is what a
  user types. Six commands are
  39 checks covering **all 55 commands** — server, tokens, lifecycle, exec, the
  stateful kernel, sessions, the filesystem, port previews, async jobs, the
  interactive PTY, directory watching, snapshots, MCP and local config. Each
  check declares which commands it exercises, and the run reconciles that
  against `sandrpod-cli --help`, so a command added later shows up as uncovered
  instead of quietly never being run. The sandbox it creates is torn down in a `finally`, so
  an interrupted run — Ctrl-C, or piping the output through `head` — does not
  leave one running, and `snapshot` writes a fixed tag so repeated runs
  overwrite one image instead of accumulating them on the worker.

### Fixed
- **The sandbox image carries GNU grep and findutils**, not just BusyBox's.
  Agent frameworks build GNU-flavoured commands: deepagents' default sandbox
  backend greps with `grep -rHnFZ`, BusyBox rejects `-Z`, and the command is
  wrapped in `2>/dev/null || true` — so the failure was silent and the agent was
  told the file contained nothing rather than that grep had broken. A wrong
  answer delivered confidently is worse than an error.
- **A missing working directory says so.** `os/exec` reports an absent `Dir` as
  ENOENT against the *binary*, so starting a process with a `cwd` that does not
  exist failed with `fork/exec /bin/bash: no such file or directory` — sending
  you to look for a shell that was right there. Now: `working directory
  "/home/user" is not usable: …`. Reached easily: an agent framework whose
  default workdir is `/home/user` hits it on its first call.
- **`sandrpod-cli fs ls` takes its path positionally**, like every other `fs`
  subcommand (`fs cat NAME PATH`, `fs mkdir NAME PATH`, …). It was the one that
  required `--path`, so the obvious `fs ls my-sandbox /workspace` failed with a
  usage error. `--path` still works. Released to PyPI as `sandrpod-cli` 0.2.5.
- **Enabling the E2B surface no longer takes the whole domain.** The host router
  matched `*.<domain>` and handed all of it to the compatibility gateway, so
  with `SANDRPOD_E2B_DOMAIN` set there was no hostname left for the native API —
  `sandrpod-cli`, the REST API and the SDKs 404'd everywhere under the domain
  and could only be reached over an SSH tunnel to the loopback port. The gateway
  now takes the sandbox hosts `<port>-<sandboxID>.<domain>` whole, and on
  `api.<domain>` only its own paths (`/sandboxes`, `/templates`, `/snapshots`,
  `/volumes`) — which do not overlap the native `/api/v1/*`, `/health`,
  `/metrics` and `/ws/*`. Both surfaces therefore share the one hostname, and
  `sandrpod-cli` and the SDKs keep working exactly as before. Compatibility for
  existing E2B users no longer costs you your own API, or a second hostname.

## [0.5.2] — 2026-07

Three E2B-compatibility fixes, all of them only reachable in **domain mode**
(`SANDRPOD_E2B_DOMAIN`). The earlier verification ran against the plain-HTTP
debug listener, where requests never traverse the `<port>-<sandboxID>.<domain>`
host router — so none of these could show up there.

### Fixed
- **`Sandbox.is_running()` always returned `False`.** The SDK probes `GET
  /health` on the envd host and reads 502 as "not running". `/health` is not an
  envd RPC path, so it fell through to the generic port proxy, which dialled
  `127.0.0.1:49983` inside the container, found nothing listening and returned
  502 — for a perfectly healthy sandbox. After `kill()` the probe now returns
  502 rather than 401, so `is_running()` returns `False` instead of raising:
  the per-sandbox envd token dies with the sandbox it names.
- **Code-interpreter contexts were unusable** (`create_code_context`,
  `list_code_contexts`, `restart_code_context`, `remove_code_context` all 401).
  The SDK sends `X-Access-Token` on `/execute` but no credential at all on
  `/contexts`. Accepted now on the code-interpreter port only, for `/contexts`
  only, and only when the sandbox is named by the Host — never by the
  caller-supplied `E2b-Sandbox-Id` header.

### Changed
- **`get_host(port)` URLs are fetchable without an API key**, matching E2B:
  possession of the unguessable `<port>-<sandboxID>.<domain>` hostname is the
  capability. Requiring a header made the common case — opening the dev server
  running in your sandbox, pointing a webhook at it — impossible rather than
  inconvenient, since a browser cannot attach one. `SANDRPOD_E2B_PRIVATE_PORTS=1`
  restores the previous behaviour. The envd RPC surface (filesystem, process,
  PTY) and the code interpreter authenticate either way.

## [0.5.1] — 2026-07

### Fixed
- **The Poder now negotiates the Docker API version with the daemon**
  instead of demanding whatever version its SDK was built against. Against
  any daemon older than the SDK (Docker 25.x and earlier report a maximum
  of API 1.45, while the vendored SDK speaks 1.51) every call failed with
  `client version 1.51 is too new`, so the Poder connected and heartbeated
  but could never list or create a sandbox. `DOCKER_API_VERSION` still
  overrides the negotiated value when it is set.

## [0.5.0] — 2026-07

### Security
- **Sandbox ownership is enforced on the E2B data plane** (envd, code
  interpreter, and the generic port proxy) — previously only the control
  plane checked ownership, so a valid key holder who learned another
  tenant's sandbox ID could reach it. Agent-connect and admin-create now
  stamp `Owner` so no sandbox is world-visible.
- **Platform credentials are stripped before proxying to workers**
  (`X-Sandrpod-Token` always; `Authorization` except on the MCP path,
  which carries the per-sandbox `mcp_token`) — a malicious worker can no
  longer capture the platform admin token from forwarded requests.
- **The tray settings server is token-gated** (per-session token via
  launch URL, constant-time compare) — closes a localhost port-proxy
  pivot from inside a sandbox.
- **`/procmgr/start` and session exec go through the command gate**
  (deny-scan + audit, same as `/process`); `/code-interpreter/execute` is
  audit-only by design (token scanning of arbitrary source both
  false-positives and is trivially bypassed — documented honestly in
  PERMISSION_AND_AUDIT.md).
- **Loud startup warning when authentication is disabled** — a token-less
  server runs as anonymous admin; that mode is now impossible to miss.
- Hardening bundle: permission-gate session-grant leak, `session_id` path
  traversal, OAuth-callback reflected XSS + state-TTL, seeded hardlocks
  for sandrpod's own security state, widened MCP sensitive-tool keywords,
  `/files/find` result caps, loopback-only OAuth callback, Aliyun
  instance-ID JSON escaping.

### Added
- **E2B MCP Gateway compatibility**: in-sandbox `mcp-gateway` shim
  (`:50005`, Streamable-HTTP + Bearer token) plus generic per-port
  subdomain routing (`<port>-<sandbox-id>.<domain>`).
- **Native OAuth for remote MCP servers** (`"auth": "oauth"` in mcp.json):
  child parks in `waiting_auth`, agent opens the system browser, loopback
  callback exchanges the code (PKCE + dynamic client registration), token
  persisted 0600 and auto-refreshed. Verified end-to-end against Notion's
  hosted MCP.
- `sandrpod-cli mcp` command group (`ls` / `add` / `rm` / `url` / `tools`)
  and matching `mcp_*` methods in the Python SDK.
- MCP permission gate improvements: `-mcp-grant-scope server|tool`
  (server-wide grants by default), real session grants, `server:*`
  wildcards, and grants hot-reload — hand edits and revocations apply
  without an agent restart.
- `SANDRPOD_BRAND` env to white-label the tray and consent-dialog strings.

### Fixed
- Agents on non-UTF-8 Windows (GBK `cmd /c ver` output) failed to persist
  on PostgreSQL and appeared OFFLINE; the server now sanitizes runtime
  strings and no longer swallows store errors.
- Windows tray icon rendered empty (placeholder image + Windows' ICO
  requirement); real per-platform icons are embedded now.
- A corrupt `mcp_grants.json` disabled the permission gate open (allow-all);
  it now degrades to prompt-for-everything.
- Release binaries could not report their version (`-X main.version`
  injected into a nonexistent variable); server/agent/poder now carry it,
  and container images receive it as a build arg.
- Chinese Windows agents (GBK `ver` output) failed to persist on
  PostgreSQL and appeared OFFLINE (also listed above — shipped in this
  release).

### Changed
- **LICENSE is now the canonical Apache-2.0 text** (the previous file was
  a paraphrase that license detectors could not recognize); the Python
  packages' metadata says Apache-2.0 accordingly.
- Default container images point at the published `ghcr.io/sandrpod/*`
  names everywhere (code defaults, compose, docs); the release workflow
  also publishes the `server` image, and image builds cross-compile
  instead of running under QEMU.
- Docs accuracy sweep for open-sourcing: E2B compatibility documented as
  shipped/verified, provisioning guides reflect idle reclamation and
  SSH-key persistence, architecture doc brought to v0.4 reality.

## [0.4.0] — 2026-07

### Added
- **E2B wire-protocol compatibility**: the unmodified E2B SDK works as a
  drop-in — control-plane REST, envd filesystem/process surface, stateful
  code-interpreter contexts with chart extraction, PTY, commands
  (background/stream/stdin/kill), snapshots, pause/resume, metrics,
  watch_dir — behind a config-driven provider and per-sandbox subdomain
  routing.
- **PostgreSQL backend + multi-instance LOAD mode**: one dialect-neutral
  SQL store targets SQLite or PostgreSQL from the same code; N active
  server instances share a database, claim jobs via
  `FOR UPDATE SKIP LOCKED`, and forward requests cross-node to the
  instance holding a sandbox's tunnel.
- API token issuance and management (`sandrpod-cli token create/list/rm`,
  hash-at-rest, hot reload), Prometheus `/metrics`.

## [0.3.0] — 2026-06

### Added
- Cloud coverage grew to **8 providers** — AWS, Aliyun, Azure, GCP,
  Tencent, DigitalOcean, Hetzner, Oracle — over two remote-exec backends
  (managed run-command APIs, or SSH with per-VM ephemeral keys).
- Sandbox lifecycle: idle-TTL reclamation, async create with queryable
  jobs, per-sandbox CPU/memory limits, snapshots (`docker commit`),
  preview port proxy, interactive PTY shell through the tunnel.
- TypeScript SDK MVP and web console MVP.

## [0.2.0] — 2026-05

### Added
- **Employee-PC mode**: opt-in permission gate (work_dir → hardlock →
  permanent → session → ask), native consent dialogs on macOS / Linux /
  Windows, NDJSON audit log with at-least-once central upload, and the
  `sandrpod-tray` companion (menu-bar UI, local settings page, IPC over a
  unix socket).
- **MCP transport bridge**: aggregate N stdio/remote MCP servers from a
  standard `mcp.json` into one Streamable-HTTP `/mcp` endpoint — locally
  (`--mcp-only`) or through the sandbox tunnel; hot reload, per-tool
  allow/deny lists, and two-layer auth (platform header + optional
  per-sandbox `mcp_token`).

## [0.1.0] — 2026-04

### Added
- Initial release: API Server control plane; Poder worker managing Docker
  sandbox lifecycles; Toolbox in-sandbox execution service (exec, PTY,
  files, sessions); WebSocket + yamux reverse tunnel (zero inbound ports
  on workers); `sandrpod-agent` direct-machine mode; AWS and Aliyun
  providers; Python SDK (`langchain-sandrpod`) and `sandrpod-cli`.

### Security

- Dependencies: `golang.org/x/net` v0.60.0, `google.golang.org/grpc` v1.85.0, and the
  Go toolchain 1.26.10 — clearing 40+ reachable CVEs in net/http, crypto/tls, x/net
  and grpc (one of them an HTTP/2 OOM in grpc, reachable through the Aliyun SDK).
- The two remaining docker-client advisories (GO-2026-4887/4883) are accepted with
  rationale: they are daemon-side AuthZ-plugin paths, and this code only speaks the
  client API to the local daemon. The real fix is the `docker/docker` → `moby/moby`
  module migration, tracked as tech debt.
- CI gains a security job: `govulncheck` (reachable CVEs) and `gosec`
  (medium+severity, high confidence) on every push to main.
- Control-plane session/record ids widened from 96 to 128 bits of entropy: session
  ids are looked up by value, so their entropy is the session's.
