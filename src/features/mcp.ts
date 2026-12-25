// SPDX-License-Identifier: AGPL-3.0-only
// Agents over MCP (Settings → General → Agents): the settings, a few made-up
// agents holding tokens, and their admin requests waiting for approval. No
// agent really connects in the demo; the requests are seeded when the page
// loads. Approving one replays its request through the demo's own handlers,
// as the server does, so an OS upgrade asks for the password and starts its
// job, and a container update starts one too.
import type { RequestHandler } from "msw";
import type { Agent, Approval, Level, MCPSettings } from "@/features/mcp/api";
import type { ApprovalItem } from "@/features/approvals/api";
import type { Item } from "@/features/notifications/api";
import { api, badRequest, body, fail, json, notFound } from "../core/http";
import { refresh } from "../core/bus";
import { persisted } from "../core/store";
import { DAY, HOUR, MIN } from "../core/rand";
import { CONTAINERS } from "./host";
import { fullId as containerId } from "./containers";
import { recordAudit } from "./settings";

const LEVELS: Level[] = ["read", "operate", "admin"];
const NEVER = "0001-01-01T00:00:00Z";

interface State {
  settings: MCPSettings;
  agents: Agent[];
  /** Decisions on the seeded requests, by id, kept for an hour like the server's. */
  decided: Record<string, Pick<Approval, "state" | "status" | "result" | "jobId"> & { at: number }>;
}

const iso = (ms: number) => new Date(ms).toISOString();

function initial(): State {
  const now = Date.now();
  return {
    // Off on a real server until the owner turns it on; on here to show it.
    settings: { enabled: true, network: "local", approvalMinutes: 15 },
    agents: [
      { id: "3f9a1c7e20b4", name: "Claude Code on the laptop", level: "admin", createdAt: iso(now - 12 * DAY), lastUsedAt: iso(now - 3 * MIN), lastIp: "192.168.1.42" },
      { id: "a81d2e6b9c05", name: "Morning briefing", level: "read", createdAt: iso(now - 9 * DAY), lastUsedAt: iso(now - 5 * HOUR), lastIp: "192.168.1.31" },
      { id: "5c0e7b3d91fa", name: "Media helper", level: "operate", createdAt: iso(now - 2 * DAY), lastUsedAt: NEVER, lastIp: "" },
    ],
    decided: {},
  };
}

const state = persisted<State>("mcp", initial);

/** When this page load "received" the seeded requests: a fresh pair on every visit. */
const loadedAt = Date.now();
/** Ids end in the load time, so decisions from an earlier visit don't carry over. */
const visit = loadedAt.toString(36).slice(-6);

/** The admin requests an agent made just before the visit, newest first. */
function seeded(): Approval[] {
  const minutes = state.get().settings.approvalMinutes;
  const agent = state.get().agents.find((a) => a.id === "3f9a1c7e20b4");
  if (!agent || agent.level !== "admin") return [];
  const target = CONTAINERS.find((c) => c.name === "radarr")!;
  const fullId = containerId(target.name);
  const make = (id: string, ago: number, p: Omit<Approval, "id" | "agent" | "agentId" | "created" | "expires" | "state">): Approval => {
    const created = loadedAt - ago;
    return { id, agent: { id: agent.id, name: agent.name, tool: p.tool }, agentId: agent.id, created: iso(created), expires: iso(created + minutes * MIN), state: "pending", ...p };
  };
  return [
    make("pR7xN2kQ9v" + visit, 2 * MIN, {
      tool: "update_container",
      args: { id: target.name },
      method: "POST",
      path: `/api/containers/${fullId}/update`,
      body: { strategy: "auto" },
      summary: `Update container ${target.name} (${fullId.slice(0, 12)})`,
    }),
    make("Hq3zT8bYc1" + visit, 4 * MIN, {
      tool: "apply_os_updates",
      args: {},
      method: "POST",
      path: "/api/pkg/upgrade",
      summary: "Install OS updates",
    }),
  ];
}

/** Every request as it is now: decided, expired or still waiting. */
function approvals(): Approval[] {
  const { decided } = state.get();
  const now = Date.now();
  return seeded().map((p) => {
    const d = decided[p.id];
    if (d) return { ...p, state: d.state, status: d.status, result: d.result, jobId: d.jobId };
    if (Date.parse(p.expires) <= now) return { ...p, state: "expired" };
    return p;
  });
}

/** Waiting requests as notifications (Agent approvals), resolved once decided. */
export function approvalItems(): Item[] {
  if (!state.get().settings.enabled) return [];
  const { decided } = state.get();
  return approvals().map((p) => ({
    id: "n-approval-" + p.id,
    category: "agent.approval",
    key: p.id,
    title: "Agent needs approval",
    body: `${p.agent.name}: ${p.summary}`,
    link: "/approve/" + p.id,
    createdAt: p.created,
    resolvedAt: p.state === "pending" ? null : decided[p.id] ? iso(decided[p.id].at) : p.expires,
    clearedAt: null,
  }));
}

export const mcpEnabled = () => state.get().settings.enabled;

/** A request as the approval page reads it. */
const view = (p: Approval) => ({ ...p, source: "agent" as const, running: running.has(p.id) || undefined });

/** The agents' requests on the shared approval list (warden.ts serves it). */
export function agentItems(): ApprovalItem[] {
  if (!state.get().settings.enabled) return [];
  return approvals().map((p) => ({ id: p.id, source: "agent", who: p.agent.name, summary: p.summary, created: p.created, expires: p.expires, state: p.state }));
}

function decide(id: string, d: State["decided"][string]) {
  state.update((s) => {
    for (const [k, v] of Object.entries(s.decided)) if (d.at - v.at > HOUR) delete s.decided[k];
    s.decided[id] = d;
  });
  refresh("notifications");
}

/** Why a request can't be decided, or null when it can. */
function undecidable(p: Approval | undefined): Response | null {
  if (!p) return fail(404, "not_found", "No such request");
  if (p.state === "approved") return fail(409, "already_approved", "This request was already approved");
  if (p.state === "denied") return fail(409, "already_denied", "This request was already denied");
  if (p.state === "expired") return fail(410, "expired", "This request has expired");
  if (!state.get().settings.enabled) return fail(409, "mcp_disabled", "Agents are turned off");
  return null;
}

/** Ids of requests whose approval is replaying right now. */
const running = new Set<string>();

function cleanName(raw: unknown): string | Response {
  const name = typeof raw === "string" ? raw.trim() : "";
  if (!name) return badRequest("The name is required");
  if ([...name].length > 100) return badRequest("The name is too long (100 characters at most)");
  return name;
}

function randomToken() {
  const b = crypto.getRandomValues(new Uint8Array(32));
  return "wargo_" + btoa(String.fromCharCode(...b)).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

const hex = (n: number) => Array.from(crypto.getRandomValues(new Uint8Array(n)), (x) => x.toString(16).padStart(2, "0")).join("");

export const handlers: RequestHandler[] = [
  api.get("/api/mcp/settings", () => json(state.get().settings)),

  api.put("/api/mcp/settings", async ({ request }) => {
    const inp = await body<Partial<MCPSettings>>(request);
    const next: MCPSettings = { enabled: !!inp.enabled, network: inp.network as MCPSettings["network"], approvalMinutes: Number(inp.approvalMinutes) };
    if (next.network !== "local" && next.network !== "anywhere") return badRequest('The network must be "local" or "anywhere"');
    if (!Number.isInteger(next.approvalMinutes) || next.approvalMinutes < 1 || next.approvalMinutes > 60) return badRequest("The approval time must be 1 to 60 minutes");
    state.update((s) => {
      s.settings = next;
    });
    recordAudit({ action: "mcp.settings", target: "", details: next });
    refresh("notifications");
    return json(next);
  }),

  api.get("/api/mcp/agents", () => json(state.get().agents)),

  api.post("/api/mcp/agents", async ({ request }) => {
    const inp = await body<{ name?: string; level?: Level }>(request);
    const name = cleanName(inp.name);
    if (name instanceof Response) return name;
    if (!inp.level || !LEVELS.includes(inp.level)) return badRequest("The level must be read, operate or admin");
    const agent: Agent = { id: hex(6), name, level: inp.level, createdAt: iso(Math.floor(Date.now() / 1000) * 1000), lastUsedAt: NEVER, lastIp: "" };
    state.update((s) => {
      s.agents.push(agent);
    });
    recordAudit({ action: "mcp.agent.create", target: name, details: { id: agent.id, level: agent.level } });
    return json({ agent, token: randomToken() });
  }),

  api.patch("/api/mcp/agents/:id", async ({ request, params }) => {
    const id = String(params.id);
    const inp = await body<{ name?: string; level?: Level }>(request);
    if (inp.name === undefined && inp.level === undefined) return badRequest("Nothing to change");
    const agent = state.get().agents.find((a) => a.id === id);
    if (!agent) return notFound("No such agent");
    let name: string | undefined;
    if (inp.name !== undefined) {
      const n = cleanName(inp.name);
      if (n instanceof Response) return n;
      name = n;
    }
    if (inp.level !== undefined && !LEVELS.includes(inp.level)) return badRequest("The level must be read, operate or admin");
    recordAudit({ action: "mcp.agent.update", target: agent.name, details: { id, ...(name ? { name } : {}), ...(inp.level ? { level: inp.level } : {}) } });
    state.update((s) => {
      const a = s.agents.find((x) => x.id === id)!;
      if (name) a.name = name;
      if (inp.level) a.level = inp.level;
    });
    refresh("notifications");
    return json({});
  }),

  api.del("/api/mcp/agents/:id", ({ params }) => {
    const id = String(params.id);
    const agent = state.get().agents.find((a) => a.id === id);
    if (!agent) return notFound("No such agent");
    // Revoking denies the agent's waiting requests too.
    const waiting = approvals().filter((p) => p.agentId === id && p.state === "pending");
    state.update((s) => {
      s.agents = s.agents.filter((a) => a.id !== id);
      for (const p of waiting) s.decided[p.id] = { state: "denied", at: Date.now() };
    });
    recordAudit({ action: "mcp.agent.revoke", target: agent.name, details: { id } });
    refresh("notifications");
    return json({});
  }),

  api.get("/api/mcp/approvals", () => json(approvals().map((p) => ({ ...p, running: running.has(p.id) || undefined })))),

  // One request on the shared approval API; other ids are Warden's (warden.ts).
  api.get("/api/approvals/:id", ({ params }) => {
    const p = approvals().find((x) => x.id === params.id);
    return p ? json(view(p)) : undefined;
  }),

  api.post("/api/approvals/:id/deny", ({ params }) => {
    const p = approvals().find((x) => x.id === params.id);
    if (!p) return undefined;
    const bad = undecidable(p);
    if (bad) return bad;
    if (running.has(p!.id)) return fail(409, "approval_in_progress", "This request is already being approved");
    decide(p!.id, { state: "denied", at: Date.now() });
    recordAudit({ action: "mcp.approval.denied", target: p!.summary, details: { id: p!.id, tool: p!.tool, agent: p!.agent.name } });
    return json(view(approvals().find((x) => x.id === p!.id)!));
  }),

  api.post("/api/approvals/:id/approve", async ({ request, params }) => {
    const p = approvals().find((x) => x.id === params.id);
    if (!p) return undefined;
    const bad = undecidable(p);
    if (bad) return bad;
    if (running.has(p!.id)) return fail(409, "approval_in_progress", "This request is already being approved");
    running.add(p!.id);
    let res: Response;
    try {
      // The exact request the agent asked for, with the owner's approval
      // (password or passkey) passed along when the action needs one.
      const elevation = request.headers.get("X-Wargo-Elevation");
      res = await fetch(p!.path, {
        method: p!.method,
        headers: { "Content-Type": "application/json", ...(elevation ? { "X-Wargo-Elevation": elevation } : {}) },
        body: p!.body !== undefined ? JSON.stringify(p!.body) : undefined,
      });
    } finally {
      running.delete(p!.id);
    }
    const text = await res.text();
    let result: unknown = undefined;
    try {
      result = text ? JSON.parse(text) : undefined;
    } catch {
      result = text;
    }
    const code = (result as { code?: string } | undefined)?.code;
    // Asked for the password: hand that to the app, which asks and approves again.
    if (res.status === 403 && (code === "elevation_required" || code === "elevation_canceled")) return new Response(text, { status: 403, headers: { "Content-Type": "application/json" } });
    const r = (result ?? {}) as { jobId?: string; id?: string; kind?: string };
    const jobId = r.jobId || (r.kind ? r.id : undefined);
    decide(p!.id, { state: "approved", status: res.status, result, ...(jobId ? { jobId } : {}), at: Date.now() });
    recordAudit({
      action: "mcp.approval.approved",
      target: p!.summary,
      ...(request.headers.get("X-Wargo-Elevation") ? { elevation: "sudo" } : {}),
      details: { id: p!.id, tool: p!.tool, agent: p!.agent.name, status: res.status },
    });
    return json(view(approvals().find((x) => x.id === p!.id)!));
  }),
];
