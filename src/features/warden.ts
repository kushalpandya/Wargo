// SPDX-License-Identifier: AGPL-3.0-only
// Warden (Settings → Maintenance → Warden): its settings, the network's state
// and the one-time permission, its open findings (Home), and a cleanup waiting
// for approval. Its past
// activity is seeded in the audit log (settings.ts). Also serves the shared
// approval list (/api/approvals), merging the agents' requests (mcp.ts).
import type { RequestHandler } from "msw";
import type { ApprovalItem, WardenApproval } from "@/features/approvals/api";
import type { Item } from "@/features/notifications/api";
import type { CVEScanner, Finding, NetworkStatus, WardenSettings } from "@/features/warden/api";
import { api, badRequest, body, fail, json } from "../core/http";
import { refresh } from "../core/bus";
import { persisted } from "../core/store";
import { requireApproval } from "../core/elevation";
import { DAY, HOUR, MIN } from "../core/rand";
import { agentItems } from "./mcp";
import { recordAudit } from "./settings";

interface State {
  settings: WardenSettings;
  /** The network permission (a polkit rule on a real server). */
  granted: boolean;
  /** The seeded request's decision, by id. */
  decided: Record<string, { state: "approved" | "denied"; result?: string; at: number }>;
}

const state = persisted<State>("warden", () => ({
  // Off on a real server until the owner turns it on; on here to show it.
  settings: { enabled: true, containers: true, processes: true, disk: true, network: true, security: true, cve: "osv", containersOff: [] },
  granted: false,
  decided: {},
}));

const iso = (ms: number) => new Date(ms).toISOString();
const loadedAt = Date.now();
/** A fresh request on every visit, like the agents' (mcp.ts). */
const requestId = "w-apt-" + loadedAt.toString(36).slice(-6);

export const wardenEnabled = () => state.get().settings.enabled;

/** What Warden found and left to the owner, as a server like the demo's would show. */
function findings(): Finding[] {
  const s = state.get().settings;
  if (!s.enabled) return [];
  const now = Date.now();
  const f = (x: Omit<Finding, "since" | "seen"> & { ago: number }): Finding => {
    const { ago, ...rest } = x;
    return { ...rest, since: iso(now - ago), seen: iso(now - 4 * MIN) };
  };
  const list: Finding[] = [];
  if (s.security && s.cve !== "off") {
    list.push(
      f({
        key: "security:cve",
        area: "security",
        severity: "high",
        action: "warden.security.cve",
        target: "Container images",
        title: "3 container images have known vulnerabilities",
        body: "Vulnerabilities with a fix released, by image: ghcr.io/flaresolverr/flaresolverr:latest (2 critical, 31 high); jellyfin/jellyfin:10.10.3 (9 high, update waiting); qmcgaw/gluetun:latest (1 high).",
        fix: "Update the containers with an update waiting (Updates › Containers). For the others, the image's maintainer has not rebuilt it with the fixes yet: check its project for a newer tag.",
        link: "/updates/containers",
        ago: 2 * DAY,
      }),
    );
  }
  if (s.security) {
    list.push(
      f({
        key: "security:ssh-passwords",
        area: "security",
        severity: "medium",
        action: "warden.security.ssh",
        target: "SSH",
        title: "SSH accepts passwords",
        body: "Passwords can be guessed; keys can't. Bots try common passwords on any SSH server they can reach.",
        fix: "Add your public key to ~/.ssh/authorized_keys, check you can sign in with it, then set PasswordAuthentication no in /etc/ssh/sshd_config and restart the SSH server.",
        ago: 5 * DAY,
      }),
      f({
        key: "security:containers",
        area: "security",
        severity: "medium",
        action: "warden.security.containers",
        target: "Containers",
        title: "1 container can take over this server",
        body: "Each of these is as good as root on the host, so if one is broken into, so is the server: portainer (the Docker socket).",
        fix: "Keep these only where the app needs them (Portainer and Watchtower need the socket). A socket proxy such as tecnativa/docker-socket-proxy limits what a container can ask Docker to do.",
        link: "/containers",
        ago: 5 * DAY,
      }),
      f({
        key: "security:firewall",
        area: "security",
        severity: "low",
        action: "warden.security.firewall",
        target: "Firewall",
        title: "No firewall is on",
        body: "Behind a home router that is common, but anything listening on this server is reachable by every device on the network, and from the internet if a port is forwarded to it.",
        fix: "Allow SSH first so you keep access, then turn the firewall on, for example: sudo ufw allow ssh && sudo ufw enable.",
        ago: 5 * DAY,
      }),
    );
  }
  if (s.disk) {
    list.push(
      f({
        key: "logs:unlimited",
        area: "disk",
        severity: "low",
        action: "warden.disk.logs",
        target: "Container logs",
        title: "4 containers keep logs without a size limit",
        body: "Their logs grow until the disk is full.",
        fix: 'Set a limit for all containers in /etc/docker/daemon.json, for example {"log-driver": "json-file", "log-opts": {"max-size": "10m", "max-file": "3"}}, then recreate them.',
        ago: 3 * DAY,
      }),
    );
  }
  const rank = { critical: 0, high: 1, medium: 2, low: 3, info: 4 };
  return list.sort((a, b) => rank[a.severity] - rank[b.severity] || Date.parse(b.since) - Date.parse(a.since));
}

function request(): WardenApproval | null {
  const s = state.get();
  if (!s.settings.enabled || !s.settings.disk) return null;
  const d = s.decided[requestId];
  const created = loadedAt - 25 * MIN;
  const expires = created + 12 * HOUR;
  return {
    id: requestId,
    source: "warden",
    summary: "Clear old apt packages",
    created: iso(created),
    expires: iso(expires),
    state: d ? d.state : Date.now() >= expires ? "expired" : "pending",
    area: "disk",
    action: "warden.disk.packages",
    target: "apt cache",
    reason: "Cleanup (weekly): apt keeps 1.4 GB of downloaded packages in /var/cache/apt/archives.",
    steps: ["apt-get autoclean"],
    frees: 1_503_238_553,
    ...(d?.result ? { result: d.result } : {}),
  };
}

const wardenItems = (): ApprovalItem[] => {
  const r = request();
  return r ? [{ id: r.id, source: "warden", who: "Warden", summary: r.summary, created: r.created, expires: r.expires, state: r.state }] : [];
};

/** The waiting request as a notification (Warden approvals), resolved once decided. */
export function wardenNotifications(): Item[] {
  const r = request();
  if (!r) return [];
  const d = state.get().decided[r.id];
  return [
    {
      id: "n-warden-" + r.id,
      category: "warden.approval",
      key: r.id,
      title: "Warden needs approval",
      body: r.summary,
      link: "/approve/" + r.id,
      createdAt: r.created,
      resolvedAt: r.state === "pending" ? null : d ? iso(d.at) : r.expires,
      clearedAt: null,
    },
  ];
}

function network(): NetworkStatus {
  const now = Date.now();
  return {
    last: { ok: true, interface: "eth0", gateway: "192.168.1.1", at: now - 20_000 },
    outages: [
      { start: now - 30 * HOUR, end: now - 30 * HOUR + 95_000, step: "link", interface: "eth0", fixes: ["Reconnect eth0"], fixedBy: "Reconnect eth0" },
      { start: now - 5 * DAY, end: now - 5 * DAY + 14 * MIN, step: "internet", interface: "eth0" },
    ],
    permission: { needed: true, granted: state.get().granted },
  };
}

function decide(id: string, d: State["decided"][string]) {
  state.update((s) => {
    s.decided[id] = d;
  });
  refresh("notifications");
}

export const handlers: RequestHandler[] = [
  api.get("/api/warden/settings", () => json(state.get().settings)),

  api.put("/api/warden/settings", async ({ request: req }) => {
    const inp = await body<Partial<WardenSettings>>(req);
    const next: WardenSettings = {
      enabled: !!inp.enabled,
      containers: !!inp.containers,
      processes: !!inp.processes,
      disk: !!inp.disk,
      network: !!inp.network,
      security: !!inp.security,
      cve: (["off", "osv", "trivy"] as CVEScanner[]).includes(inp.cve as CVEScanner) ? (inp.cve as CVEScanner) : "off",
      containersOff: [...new Set((inp.containersOff ?? []).map((n) => String(n).trim()).filter(Boolean))].sort(),
    };
    state.update((s) => {
      s.settings = next;
    });
    recordAudit({ action: "warden.settings", target: "", details: next });
    refresh("notifications");
    return json(next);
  }),

  api.put("/api/warden/containers/:name", async ({ request: req, params }) => {
    const name = String(params.name);
    const { on } = await body<{ on?: boolean }>(req);
    if (typeof on !== "boolean") return badRequest("on must be true or false");
    state.update((s) => {
      const off = new Set(s.settings.containersOff);
      if (on) off.delete(name);
      else off.add(name);
      s.settings.containersOff = [...off].sort();
    });
    recordAudit({ action: "warden.container", target: name, details: { on } });
    return json(state.get().settings);
  }),

  api.get("/api/warden/network", () => json(network())),

  api.get("/api/warden/findings", () => json(findings())),

  api.put("/api/warden/network/permission", ({ request: req }) => {
    const ask = requireApproval(req, "warden.network.permission", "Allow Warden to fix the network");
    if (ask) return ask;
    state.update((s) => {
      s.granted = true;
    });
    recordAudit({ action: "warden.network.permission", target: "grant", elevation: "sudo" });
    return json(network().permission);
  }),

  api.del("/api/warden/network/permission", ({ request: req }) => {
    const ask = requireApproval(req, "warden.network.permission", "Stop Warden fixing the network");
    if (ask) return ask;
    state.update((s) => {
      s.granted = false;
    });
    recordAudit({ action: "warden.network.permission", target: "revoke", elevation: "sudo" });
    return json(network().permission);
  }),

  // The shared list: the agents' requests and Warden's, newest first.
  api.get("/api/approvals", () => json([...agentItems(), ...wardenItems()].sort((a, b) => Date.parse(b.created) - Date.parse(a.created)))),

  // Warden's requests; the agents' are answered by mcp.ts first.
  api.get("/api/approvals/:id", ({ params }) => {
    const r = request();
    return r && r.id === params.id ? json(r) : fail(404, "not_found", "No such request");
  }),

  api.post("/api/approvals/:id/:decision", ({ request: req, params }) => {
    const r = request();
    if (!r || r.id !== params.id) return fail(404, "not_found", "No such request");
    if (r.state === "approved") return fail(409, "already_approved", "This request was already approved");
    if (r.state === "denied") return fail(409, "already_denied", "This request was already denied");
    if (r.state === "expired") return fail(410, "expired", "This request has expired");
    if (params.decision === "deny") {
      decide(r.id, { state: "denied", at: Date.now() });
      recordAudit({ action: "warden.approval.denied", target: r.summary, details: { id: r.id } });
      return json(request());
    }
    if (params.decision !== "approve") return fail(404, "not_found", "Not found");
    const ask = requireApproval(req, r.action, r.target);
    if (ask) return ask;
    const result = "Cleared 1.4 GB of old apt packages";
    decide(r.id, { state: "approved", result, at: Date.now() });
    recordAudit({ action: r.action, target: r.target, warden: true, elevation: "sudo", durationMs: 2300, details: { reason: r.reason, freed: r.frees, result } });
    return json(request());
  }),
];
