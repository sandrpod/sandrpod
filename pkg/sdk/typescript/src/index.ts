// Copyright 2026 SandrPod Contributors
// Minimal, dependency-free TypeScript client for the SandrPod API. Uses the
// global fetch (Node >= 18, browsers, Deno, Bun).

export type SandboxState =
  | "PENDING"
  | "STARTING"
  | "RUNNING"
  | "STOPPING"
  | "STOPPED"
  | "ERROR"
  | "TERMINATED";

export interface Sandbox {
  id: string;
  name: string;
  /** Immutable global key; every operational call should use it. */
  routing_id?: string;
  region: string;
  provider_type?: string;
  instance_type?: string;
  state: SandboxState;
  ip?: string;
  owner?: string;
  arch?: string;
  os?: string;
  os_version?: string;
  runtime?: "runc" | "gvisor" | "";
  /** GPU count the sandbox reserved (0 = none). */
  gpu?: number;
  /** True when the sandbox image is a desktop (KasmVNC/noVNC) image. */
  desktop?: boolean;
  created_at: string;
  last_activity?: string;
}

/**
 * Egress allow-list for a sandbox (docs/EGRESS_POLICY.md). The same shape the
 * API takes on create and on `PUT .../egress`. Entries are `host[:port]`, with
 * a leading `*.` for subdomains; unknown keys are rejected by the server.
 */
export interface EgressPolicy {
  allowed_domains?: string[];
  denied_domains?: string[];
  denied_domain_reasons?: Record<string, string>;
  /** Addresses the server resolved a denied domain to, when it reports them. */
  denied_resolved_addresses?: string[];
  /** When true, anything not explicitly allowed is refused (the default). */
  strict_allowlist?: boolean;
}

export interface CreateSandboxOptions {
  region?: string;
  providerType?: string;
  instanceType?: string;
  image?: string;
  ttlSeconds?: number;
  cpuCores?: number;
  memoryMB?: number;
  /** Return a job immediately instead of blocking until RUNNING. */
  async?: boolean;
  /**
   * Egress allow-list (docs/EGRESS_POLICY.md). Omitted = the deployment default;
   * `{}` = a wall that allows nothing. Those are different requests.
   */
  network?: EgressPolicy;
  /** "runc" (default) or "gvisor"; requires a worker with runsc registered. */
  runtime?: "runc" | "gvisor";
  /** GPUs to attach; placement requires a worker that advertises the capability. */
  gpu?: number;
  /** Pin the create to one worker (skips the scheduler). */
  poderId?: string;
  /** Mark the sandbox as a desktop image. */
  desktop?: boolean;
}

export interface Job {
  id: string;
  type: string;
  status: "PENDING" | "IN_PROGRESS" | "PROVISIONING" | "COMPLETED" | "FAILED";
  sandbox_name: string;
  error_message?: string;
  owner?: string;
}

export interface ExecuteResult {
  exit_code: number;
  stdout: string;
  stderr: string;
  started_at?: string;
  ended_at?: string;
}

/** Per-sandbox live resource usage (bytes for memory/disk). */
export interface SandboxMetrics {
  cpu_count: number;
  cpu_used_pct: number;
  mem_total: number;
  mem_used: number;
  disk_total: number;
  disk_used: number;
}

/** A stateful code-interpreter context (isolated namespace). */
export interface CodeContext {
  id: string;
  language: string;
  cwd: string;
}

/** Structured chart data parsed from a matplotlib figure (E2B chart schema). */
export interface ChartData {
  /** line | scatter | bar | pie | box_and_whisker | superchart | unknown */
  type: string;
  title?: string | null;
  /** Data elements (PointData / BarData / PieData / … per chart type). */
  elements: unknown[];
  x_label?: string | null;
  y_label?: string | null;
  [key: string]: unknown;
}

/**
 * One rich result from a runCode call — the E2B Result shape. A DataFrame yields
 * `html`, a matplotlib figure yields `png` + `chart`, sympy yields `latex`, etc.
 */
export interface CodeResultItem {
  text?: string;
  html?: string;
  markdown?: string;
  svg?: string;
  png?: string;
  jpeg?: string;
  pdf?: string;
  latex?: string;
  json?: unknown;
  javascript?: string;
  chart?: ChartData;
  is_main_result?: boolean;
}

/** Result of a stateful runCode call. */
export interface CodeResult {
  stdout: string;
  stderr: string;
  /** Value of the final expression, if any. */
  text: string;
  /** Traceback if the cell raised. */
  error: string;
  /** Base64-encoded PNGs of any matplotlib figures (convenience mirror of `results`). */
  images?: string[];
  /** Rich results (matplotlib figures + the final expression), E2B-shaped. */
  results?: CodeResultItem[];
}

/** One filesystem change from a directory watcher. */
export interface WatchEvent {
  name: string;
  /** create | write | remove | rename | chmod */
  type: string;
}

export interface ClientOptions {
  apiUrl?: string;
  token?: string;
  /** Per-request timeout in milliseconds (default 30_000). */
  timeoutMs?: number;
}

export class SandrPodError extends Error {
  constructor(
    message: string,
    readonly status: number,
    readonly body: string,
  ) {
    super(message);
    this.name = "SandrPodError";
  }
}

export class SandrPodClient {
  private readonly apiUrl: string;
  private readonly token?: string;
  private readonly timeoutMs: number;

  constructor(opts: ClientOptions = {}) {
    this.apiUrl = (opts.apiUrl ?? "http://localhost:8080").replace(/\/+$/, "");
    this.token = opts.token;
    this.timeoutMs = opts.timeoutMs ?? 30_000;
  }

  private async request<T>(
    method: string,
    path: string,
    body?: unknown,
    timeoutMs?: number,
  ): Promise<T> {
    const headers: Record<string, string> = {};
    if (this.token) {
      // Two-tier auth (docs/MCP_AUTH_HEADER_CONFLICT_FIX.md): the platform
      // credential rides X-Sandrpod-Token so Authorization stays free for a
      // per-sandbox mcp token. Authorization is kept for older servers.
      headers["X-Sandrpod-Token"] = this.token;
      headers["Authorization"] = `Bearer ${this.token}`;
    }
    if (body !== undefined) headers["Content-Type"] = "application/json";

    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), timeoutMs ?? this.timeoutMs);
    try {
      const resp = await fetch(`${this.apiUrl}${path}`, {
        method,
        headers,
        body: body === undefined ? undefined : JSON.stringify(body),
        signal: controller.signal,
      });
      const text = await resp.text();
      if (!resp.ok) {
        throw new SandrPodError(
          `${method} ${path} failed: HTTP ${resp.status}`,
          resp.status,
          text,
        );
      }
      return (text ? JSON.parse(text) : undefined) as T;
    } finally {
      clearTimeout(timer);
    }
  }

  /** List sandboxes visible to the token. */
  async listSandboxes(): Promise<Sandbox[]> {
    const r = await this.request<{ sandboxes: Sandbox[] | null }>(
      "GET",
      "/api/v1/sandboxes",
    );
    return r.sandboxes ?? [];
  }

  async getSandbox(name: string): Promise<Sandbox> {
    return this.request<Sandbox>("GET", `/api/v1/sandboxes/${encodeURIComponent(name)}`);
  }

  async getJob(jobId: string): Promise<Job> {
    return this.request<Job>("GET", `/api/v1/jobs/${encodeURIComponent(jobId)}`);
  }

  /**
   * Create a sandbox. Returns the create response ({ job_id, status, sandbox }).
   * With `waitUntilRunning`, polls until the sandbox reaches RUNNING or throws.
   */
  async createSandbox(
    name: string,
    opts: CreateSandboxOptions = {},
    waitUntilRunning = false,
    pollTimeoutMs = 900_000,
  ): Promise<{ job_id?: string; status?: string; sandbox: Sandbox }> {
    const body: Record<string, unknown> = {
      name,
      region: opts.region ?? "local",
      provider_type: opts.providerType ?? "local",
    };
    if (opts.instanceType) body["instance_type"] = opts.instanceType;
    if (opts.image) body["image_id"] = opts.image;
    if (opts.ttlSeconds) body["ttl_seconds"] = opts.ttlSeconds;
    if (opts.cpuCores) body["cpu_cores"] = opts.cpuCores;
    if (opts.memoryMB) body["memory_mb"] = opts.memoryMB;
    if (opts.network !== undefined) body["network"] = opts.network;
    if (opts.runtime) body["runtime"] = opts.runtime;
    if (opts.gpu) body["gpu"] = opts.gpu;
    if (opts.poderId) body["poder_id"] = opts.poderId;
    if (opts.desktop) body["desktop"] = true;
    if (opts.async ?? waitUntilRunning) body["async"] = true;

    // An older server ignores `async` and blocks until the sandbox is up — for
    // a cloud VM that is minutes, far past the default 30s request timeout.
    const resp = await this.request<{ job_id?: string; status?: string; sandbox: Sandbox }>(
      "POST",
      "/api/v1/sandboxes",
      body,
      waitUntilRunning ? Math.max(this.timeoutMs, 20 * 60_000) : undefined,
    );
    if (!waitUntilRunning) return resp;

    const ref = resp.sandbox?.routing_id ?? resp.sandbox?.name ?? name;
    const deadline = Date.now() + pollTimeoutMs;
    while (Date.now() < deadline) {
      let sb: Sandbox | undefined;
      try {
        sb = await this.getSandbox(ref);
      } catch (err) {
        // An early 404 is normal (the record may appear a moment later), but a
        // 401/403 will not fix itself: polling it into a 15-minute "timeout"
        // misreports an auth problem as a slow sandbox.
        if (err instanceof SandrPodError && (err.status === 401 || err.status === 403)) {
          throw err;
        }
        await sleep(2000);
        continue;
      }
      if (sb.state === "RUNNING") return { ...resp, sandbox: sb };
      if (sb.state === "ERROR") {
        let msg = "";
        if (resp.job_id) {
          try {
            msg = (await this.getJob(resp.job_id)).error_message ?? "";
          } catch {
            /* ignore */
          }
        }
        throw new Error(`sandbox ${ref} entered ERROR state${msg ? ": " + msg : ""}`);
      }
      await sleep(2000);
    }
    throw new Error(`timed out waiting for sandbox ${name} to reach RUNNING`);
  }

  /** The sandbox's egress policy, or null when none is configured. */
  async getEgress(name: string): Promise<EgressPolicy | null> {
    const resp = await this.request<{ sandbox: string; policy: EgressPolicy | null }>(
      "GET",
      `/api/v1/sandboxes/${encodeURIComponent(name)}/egress`,
    );
    return resp.policy ?? null;
  }

  /**
   * Replace the egress policy. Applies to the sandbox's next connection.
   *
   * `{}` allows nothing; use {@link clearEgress} to go back to "unconfigured".
   */
  async setEgress(name: string, policy: EgressPolicy): Promise<EgressPolicy | null> {
    const resp = await this.request<{ sandbox: string; policy: EgressPolicy | null }>(
      "PUT",
      `/api/v1/sandboxes/${encodeURIComponent(name)}/egress`,
      policy,
    );
    return resp.policy ?? null;
  }

  /** Remove the policy (not the same as setting an empty one). */
  async clearEgress(name: string): Promise<void> {
    await this.request<unknown>(
      "DELETE",
      `/api/v1/sandboxes/${encodeURIComponent(name)}/egress`,
    );
  }

  async deleteSandbox(name: string): Promise<void> {
    await this.request<unknown>("DELETE", `/api/v1/sandboxes/${encodeURIComponent(name)}`);
  }

  /** Run a shell command in the sandbox and return its output. */
  async execute(name: string, command: string, timeoutSec = 30): Promise<ExecuteResult> {
    return this.request<ExecuteResult>(
      "POST",
      `/api/v1/sandboxes/execute?sandbox=${encodeURIComponent(name)}`,
      { language: "bash", code: command, timeout: timeoutSec },
      timeoutSec * 1000 + 5_000,
    );
  }

  // ---- per-sandbox resource stats (toolbox /metrics) ----

  /** Live CPU / memory / disk usage for one sandbox. */
  async stats(name: string): Promise<SandboxMetrics> {
    return this.request<SandboxMetrics>("GET", this.toolboxPath(name, "metrics"));
  }

  // ---- stateful code interpreter (toolbox /code-interpreter/*) ----

  /**
   * Run code in a stateful kernel. Variables persist across calls that share
   * the same `contextId` (Jupyter-style), unlike {@link execute}.
   */
  async runCode(
    name: string,
    code: string,
    contextId?: string,
    timeoutMs?: number,
  ): Promise<CodeResult> {
    const body: Record<string, unknown> = { code };
    if (contextId) body.context_id = contextId;
    // A kernel call (a DataFrame build, a slow import) can outlive the default
    // 30s request timeout; callers with a long cell pass their own budget.
    return this.request<CodeResult>(
      "POST",
      this.toolboxPath(name, "code-interpreter/execute"),
      body,
      timeoutMs,
    );
  }

  /** Create a new stateful context (isolated namespace). */
  async createCodeContext(name: string, language = "python", cwd = ""): Promise<CodeContext> {
    return this.request<CodeContext>(
      "POST",
      this.toolboxPath(name, "code-interpreter/contexts"),
      { language, cwd },
    );
  }

  /** List stateful contexts. */
  async listCodeContexts(name: string): Promise<CodeContext[]> {
    const r = await this.request<CodeContext[] | null>(
      "GET",
      this.toolboxPath(name, "code-interpreter/contexts"),
    );
    return r ?? [];
  }

  /** Restart a context's kernel (clears its variables, keeps the id). */
  async restartCodeContext(name: string, contextId: string): Promise<void> {
    await this.request<unknown>(
      "POST",
      this.toolboxPath(name, `code-interpreter/contexts/${encodeURIComponent(contextId)}/restart`),
    );
  }

  /** Remove a context and its kernel. */
  async removeCodeContext(name: string, contextId: string): Promise<void> {
    await this.request<unknown>(
      "DELETE",
      this.toolboxPath(name, `code-interpreter/contexts/${encodeURIComponent(contextId)}`),
    );
  }

  // ---- directory watch (toolbox /watch/*) ----

  /** Start watching a directory; returns a handle to poll events and stop. */
  async watchDir(name: string, path: string, recursive = false): Promise<WatchHandle> {
    const r = await this.request<{ watcher_id: string }>(
      "POST",
      this.toolboxPath(name, "watch/create"),
      { path, recursive },
    );
    return new WatchHandle(this, name, r.watcher_id);
  }

  /** @internal Used by {@link WatchHandle}. */
  async _watchEvents(name: string, watcherId: string): Promise<WatchEvent[]> {
    const r = await this.request<{ events: WatchEvent[] | null }>(
      "GET",
      this.toolboxPath(name, `watch/events?id=${encodeURIComponent(watcherId)}`),
    );
    return r.events ?? [];
  }

  /** @internal Used by {@link WatchHandle}. */
  async _watchRemove(name: string, watcherId: string): Promise<void> {
    await this.request<unknown>(
      "POST",
      this.toolboxPath(name, "watch/remove"),
      { watcher_id: watcherId },
    );
  }

  private toolboxPath(name: string, sub: string): string {
    return `/api/v1/sandboxes/${encodeURIComponent(name)}/toolbox/${sub}`;
  }
}

/**
 * Poll handle for a directory watcher. Call {@link getNewEvents} to fetch the
 * events accrued since the last call, and {@link stop} when done.
 */
export class WatchHandle {
  private closed = false;

  constructor(
    private readonly client: SandrPodClient,
    private readonly sandbox: string,
    readonly watcherId: string,
  ) {}

  /** Events since the last call (`[{ name, type }]`). */
  async getNewEvents(): Promise<WatchEvent[]> {
    if (this.closed) return [];
    return this.client._watchEvents(this.sandbox, this.watcherId);
  }

  /** Stop the watcher (idempotent). */
  async stop(): Promise<void> {
    if (this.closed) return;
    this.closed = true;
    try {
      await this.client._watchRemove(this.sandbox, this.watcherId);
    } catch {
      /* best-effort */
    }
  }
}

function sleep(ms: number): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, ms));
}
