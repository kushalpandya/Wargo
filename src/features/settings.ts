// SPDX-License-Identifier: AGPL-3.0-only
// Settings endpoints not owned elsewhere: the audit log (GET /api/audit and
// one entry with its output, shown in System Monitor) and the accent colour
// (GET/PUT /api/appearance). Security, integrations, launcher and about
// live in auth.ts, integrations.ts, launcher.ts and system.ts.
import type { RequestHandler, WebSocketHandler } from "msw";
import type { AuditEntry, AuditOutput, AuditSource } from "@/features/system/Audit";
import { api, badRequest, body, fail, json, query } from "../core/http";
import { persisted } from "../core/store";
import { DAY, HOUR, MIN, pick, seeded } from "../core/rand";
import { CONTAINERS, HOME } from "./host";

// Who usually signs in (matches the sessions in auth.ts).
const LAPTOP_IP = "192.168.1.42";
const PHONE_IP = "100.101.42.7";
const LAPTOP_UA = "Mozilla/5.0 (X11; Linux x86_64; rv:132.0) Gecko/20100101 Firefox/132.0";
const PHONE_UA =
  "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1";
const BOT_UAS = [
  "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36",
  "python-requests/2.31.0",
  "Go-http-client/1.1",
  "curl/8.5.0",
];
// Documentation-range addresses (RFC 5737), never real hosts.
const BOT_IPS = ["198.51.100.23", "198.51.100.187", "203.0.113.77", "192.0.2.144", "203.0.113.9"];
const BAD_LOGIN = "error: Invalid username or password";
const WARGO = "/usr/local/bin/wargo";
const VERSION = __WARGO_DEMO_REF__;
// Session tags (the first 8 hex of the session id hash, as in auth.ts).
const LAPTOP_SESSION = "a1b2c3d4";
const PHONE_SESSION = "9f8e7d6c";

// The agents in mcp.ts, as audit entries name them.
const CLAUDE = { id: "3f9a1c7e20b4", name: "Claude Code on the laptop" };
const BRIEFING = { id: "a81d2e6b9c05", name: "Morning briefing" };
const BRIEFING_IP = "192.168.1.31";
const CLAUDE_UA = "claude-code/2.1.9";
const BRIEFING_UA = "python-httpx/0.28.1";

/** The route pattern each action is served on (internal/server's mux patterns). */
const ROUTES: Record<string, string> = {
  "auth.password": "POST /api/auth/login",
  "auth.second_factor": "POST /api/auth/second-factor",
  "auth.passkey_login": "POST /api/auth/passkey/login/finish",
  "auth.revoke_sessions": "POST /api/auth/sessions/revoke-others",
  "auth.recovery_regenerate": "POST /api/auth/recovery-codes",
  "containers.start": "POST /api/containers/{id}/{action}",
  "containers.stop": "POST /api/containers/{id}/{action}",
  "containers.restart": "POST /api/containers/{id}/{action}",
  "containers.update": "POST /api/containers/{id}/{action}",
  "containers.settings": "PUT /api/containers/settings",
  "files.upload": "POST /api/files/upload/{id}/complete",
  "files.mkdir": "POST /api/files/mkdir",
  "files.move": "POST /api/files/move",
  "files.write": "PUT /api/files/content",
  "files.create": "PUT /api/files/content",
  "files.trash": "POST /api/files/delete",
  "files.delete": "POST /api/files/delete",
  "files.rename": "POST /api/files/rename",
  "files.copy": "POST /api/files/copy",
  "files.archive": "POST /api/files/archive",
  "files.extract": "POST /api/files/extract",
  "files.chmod": "POST /api/files/chmod",
  "procs.signal": "POST /api/procs/{pid}/signal",
  "transmission.add": "POST /api/transmission/torrents",
  "transmission.remove": "DELETE /api/transmission/torrents/{id}",
  "transmission.settings": "PUT /api/transmission/settings",
  "launcher.tile_create": "POST /api/launcher/tiles",
  "launcher.tile_update": "PUT /api/launcher/tiles/{id}",
  "launcher.tile_reorder": "POST /api/launcher/tiles/reorder",
  "launcher.settings": "PUT /api/launcher/settings",
  "launcher.icon_fetch": "POST /api/launcher/icons/fetch",
  "pkg.refresh": "POST /api/pkg/check",
  "pkg.upgrade": "POST /api/pkg/upgrade",
  "pkg.settings": "PUT /api/pkg/settings",
  "integrations.transmission.update": "PUT /api/integrations/transmission",
  "integrations.prowlarr.import_key": "POST /api/integrations/prowlarr/import-key",
  "appearance.settings": "PUT /api/appearance",
  "mcp.settings": "PUT /api/mcp/settings",
  "mcp.agent.create": "POST /api/mcp/agents",
  "mcp.agent.update": "PATCH /api/mcp/agents/{id}",
  "mcp.agent.revoke": "DELETE /api/mcp/agents/{id}",
  "mcp.approval.approved": "POST /api/mcp/approvals/{id}/approve",
  "mcp.approval.denied": "POST /api/mcp/approvals/{id}/deny",
};
for (const n of ["prowlarr", "transmission", "plex", "jellyfin"]) {
  ROUTES[`integrations.${n}.enable`] = ROUTES[`integrations.${n}.disable`] = "PUT /api/integrations/{name}/enabled";
}
for (const n of ["plex", "jellyfin"]) ROUTES[`integrations.${n}.update`] = `PUT /api/integrations/${n}`;

/** An entry being made up: `key` names it so others can point at it with `refKey`. */
type Draft = Omit<AuditEntry, "id" | "ts" | "source"> & { t: number; source?: AuditSource; key?: string; refKey?: string };

/** The previous OS upgrade, as updates.ts starts its history (to the minute, so both agree). */
export const prevUpgradeStart = (now: number) => Math.floor((now - 11 * DAY - 23 * HOUR) / MIN) * MIN;

/** A run id like the server's (local time, YYYYMMDD-HHMMSS). */
export function upgradeRunId(ms: number) {
  const d = new Date(ms);
  const p = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}${p(d.getMonth() + 1)}${p(d.getDate())}-${p(d.getHours())}${p(d.getMinutes())}${p(d.getSeconds())}`;
}

/** About 150 entries over the last two weeks, oldest first. */
function generate(): AuditEntry[] {
  const r = seeded(4207);
  const out: Draft[] = [];
  const now = Date.now();
  const add = (t: number, e: Omit<Draft, "t">) => out.push({ t, ...e });
  const laptop = { ip: LAPTOP_IP, ua: LAPTOP_UA };
  const phone = { ip: PHONE_IP, ua: PHONE_UA };
  const ok = "ok";

  const signIn = (t: number, who: typeof laptop) => {
    if (who === phone) {
      add(t, { ...who, action: "auth.passkey_login", target: "homelab.lan", result: ok });
    } else {
      add(t, { ...who, action: "auth.password", target: "demo", result: ok });
      add(t + 9_000 + r() * 12_000, { ...who, action: "auth.second_factor", target: "totp", result: ok });
    }
  };

  const running = CONTAINERS.filter((c) => c.state === "running").map((c) => c.name);
  const torrents = [
    "debian-12.8.0-amd64-netinst.iso",
    "ubuntu-24.04.1-live-server-amd64.iso",
    "archlinux-2024.12.01-x86_64.iso",
    "Fedora-Server-dvd-x86_64-41-1.4.iso",
    "proxmox-ve_8.3-1.iso",
    "Big Buck Bunny (2008) [1080p]",
    "Sintel (2010) [2160p]",
    "kali-linux-2024.4-installer-amd64.iso",
  ];
  const files = [
    { action: "files.upload", target: `${HOME}/Documents/taxes-2024.pdf` },
    { action: "files.mkdir", target: "/DATA/media/movies/Sintel (2010)" },
    { action: "files.move", target: "/DATA/downloads/complete/Sintel (2010) [2160p]" },
    { action: "files.write", target: `${HOME}/stacks/immich/.env` },
    { action: "files.write", target: `${HOME}/stacks/media/compose.yaml` },
    { action: "files.trash", target: "/DATA/downloads/complete/old-sample.mkv" },
    { action: "files.rename", target: `${HOME}/Pictures/IMG_2041.HEIC` },
    { action: "files.copy", target: "/mnt/backup/photos/2024" },
    { action: "files.archive", target: `${HOME}/stacks.tar.gz` },
    { action: "files.extract", target: `${HOME}/Downloads/hass-backup.tar` },
    { action: "files.delete", target: "/DATA/downloads/incomplete/ubuntu-24.04.1.part" },
    { action: "files.create", target: `${HOME}/notes/todo.md` },
    { action: "files.chmod", target: `${HOME}/scripts/backup.sh` },
  ];
  const tiles = ["Jellyfin", "Immich", "Home Assistant", "Grafana", "Paperless", "Uptime Kuma", "Router"];

  for (let d = 13; d >= 0; d--) {
    const day = now - d * DAY;
    // Midnight-ish base for this day, then hour offsets.
    const base = day - (day % DAY) - 1 * HOUR;
    const at = (h: number) => {
      const t = base + h * HOUR + r() * 40 * MIN;
      return Math.min(t, now - (5 + r() * 20) * MIN);
    };

    // Evening session on the laptop most days.
    if (r() < 0.85) {
      let t = at(18 + r() * 3);
      signIn(t, laptop);
      t += 2 * MIN;
      const n = 4 + Math.floor(r() * 7);
      for (let i = 0; i < n; i++) {
        t += (1 + r() * 9) * MIN;
        const k = r();
        if (k < 0.3) {
          const name = pick(running, r);
          add(t, { ...laptop, action: "containers." + pick(["restart", "restart", "stop", "start"], r), target: name, result: ok, details: { id: hex(r, 64) } });
        } else if (k < 0.55) {
          const f = pick(files, r);
          add(t, { ...laptop, ...f, result: r() < 0.06 ? "error: Permission denied" : ok });
        } else if (k < 0.7) {
          const tgt = r() < 0.65 ? "host" : "container:" + pick(running, r);
          const id = hex(r, 12);
          add(t, { ...laptop, action: "term.open", target: tgt, result: ok, details: { id, kind: tgt === "host" ? "host" : "container", tmux: tgt === "host" && r() < 0.5 } });
          t += (2 + r() * 14) * MIN;
          add(t, { ...laptop, action: "term.close", target: tgt, result: ok, details: { id, kind: tgt === "host" ? "host" : "container" } });
        } else if (k < 0.82) {
          const name = pick(torrents, r);
          add(t, { ...laptop, action: "transmission.add", target: name, result: ok, details: { id: 1 + Math.floor(r() * 90), name, duplicate: false } });
        } else if (k < 0.92) {
          const tile = pick(tiles, r);
          const a = pick(["launcher.tile_update", "launcher.tile_update", "launcher.tile_create", "launcher.tile_reorder"], r);
          add(t, {
            ...laptop,
            action: a,
            target: a === "launcher.tile_reorder" ? "" : tile,
            result: ok,
            details: a === "launcher.tile_reorder" ? undefined : { url: `http://192.168.1.20:${8000 + Math.floor(r() * 999)}` },
          });
        } else {
          const pid = 2000 + Math.floor(r() * 60000);
          add(t, { ...laptop, action: "procs.signal", target: `ffmpeg (${pid})`, result: ok, elevation: "sudo", details: { pid, signal: "SIGTERM" } });
        }
      }
    }

    // Quick look from the phone over Tailscale.
    if (r() < 0.6) {
      const t = at(7 + r() * 5);
      signIn(t, phone);
      if (r() < 0.5) add(t + 3 * MIN, { ...phone, action: "transmission.add", target: pick(torrents, r), result: ok });
      if (r() < 0.3) add(t + 5 * MIN, { ...phone, action: "containers.restart", target: pick(running, r), result: ok, details: { id: hex(r, 64) } });
    }

    // Password guessing from the internet now and then.
    if (r() < 0.45) {
      const ip = pick(BOT_IPS, r);
      const ua = pick(BOT_UAS, r);
      let t = at(r() * 22);
      const n = 1 + Math.floor(r() * 4);
      for (let i = 0; i < n; i++) {
        t += (5 + r() * 40) * 1000;
        add(t, { ip, ua, action: "auth.password", target: pick(["admin", "root", "admin", "demo", "user", "pi"], r), result: BAD_LOGIN });
      }
    }
  }

  // A few notable one-offs.
  const plain = (daysAgo: number, h: number) => now - daysAgo * DAY + h * HOUR;
  add(plain(12, 2.1), { ...laptop, action: "auth.password", target: "demo", result: BAD_LOGIN });
  // The previous upgrade: started from the laptop, finished by its job
  // (which points back at it and keeps where its log is).
  const prevStart = prevUpgradeStart(now);
  const runId = upgradeRunId(prevStart);
  const unit = `wargo-upgrade-${runId}`;
  add(prevStart - 40_000, { ...laptop, action: "pkg.refresh", target: "Refresh package databases", result: ok, elevation: "sudo", details: { argv: [WARGO, "helper", "pkg-run", "--", "apt-get", "-q", "update"] } });
  add(prevStart, {
    ...laptop,
    key: "prev-upgrade",
    action: "pkg.upgrade",
    target: "Install 19 updates with apt",
    result: ok,
    elevation: "sudo",
    details: { argv: ["systemd-run", `--unit=${unit}`, "--collect", "--", WARGO, "helper", "pkg-run", "--", "apt-get", "-y", "-q", "full-upgrade"] },
  });
  add(prevStart + 3 * MIN + 12_000, {
    ip: "local",
    ua: "",
    source: "job",
    refKey: "prev-upgrade",
    action: "pkg.upgrade.finished",
    target: unit,
    result: ok,
    durationMs: 3 * MIN + 12_000,
    hasOutput: true,
    output: { log: `/var/lib/wargo/pkg/${runId}.log` },
    details: { backend: "apt", packages: 19, upgraded: 19 },
  });
  for (const [name, days] of [["sonarr", 9], ["vaultwarden", 6], ["uptime-kuma", 6], ["home-assistant", 3]] as const) {
    const image = CONTAINERS.find((c) => c.name === name)?.image;
    add(plain(days, 0.5), {
      ...laptop,
      action: "containers.update",
      target: name,
      result: ok,
      durationMs: Math.round(14_000 + r() * 50_000),
      details: { id: hex(r, 64), strategy: "compose", ...(image ? { image } : {}), job: "j" + hex(r, 6) },
    });
  }
  add(plain(8, 0.3), { ...laptop, action: "integrations.transmission.update", target: "http://192.168.1.20:9091/transmission/rpc", result: ok, details: { username: "demo", passwordChanged: true } });
  add(plain(8, 0.32), { ...laptop, action: "integrations.prowlarr.import_key", target: "prowlarr", result: ok, details: { container: "prowlarr" } });
  add(plain(5, 0.2), { ...laptop, action: "launcher.settings", target: "small", result: ok });
  add(plain(4, 0.1), { ...laptop, action: "launcher.icon_fetch", target: "paperless-ngx", result: ok });
  add(plain(2, 0.4), { ...laptop, action: "auth.revoke_sessions", target: "2", result: ok });
  add(plain(2, 0.1), { ...laptop, action: "auth.recovery_regenerate", target: "", result: ok });
  add(plain(1, 0.2), {
    ...laptop,
    action: "containers.update",
    target: "pihole",
    result: "error: pull pihole/pihole:2024.07.0: toomanyrequests: You have reached your pull rate limit",
    durationMs: 4_870,
    hasOutput: true,
    output: {
      lines: [
        "Pulling pihole/pihole:2024.07.0",
        "Error response from daemon: toomanyrequests: You have reached your pull rate limit. You may increase the limit by authenticating and upgrading: https://www.docker.com/increase-rate-limit",
        "Update failed, the old container keeps running",
      ],
    },
    details: { id: hex(r, 64), strategy: "recreate" },
  });

  agentActivity(now, r, add);
  wardenActivity(now, add);

  out.sort((a, b) => a.t - b.t);
  const kept = out.filter((e) => e.t < now);
  const ids = new Map<string, number>();
  kept.forEach((e, i) => e.key && ids.set(e.key, 1000 + i * 3));
  return kept.map(({ t, key: _key, refKey, ...e }, i) => {
    const source: AuditSource = e.source ?? (e.ip === "local" ? "system" : "user");
    const fromBrowser = source === "user" && (e.ip === LAPTOP_IP || e.ip === PHONE_IP) && !e.action.startsWith("auth.");
    const ref = refKey ? ids.get(refKey) : undefined;
    return {
      id: 1000 + i * 3,
      ts: new Date(Math.floor(t / 1000) * 1000).toISOString(),
      ...e,
      source,
      ...(ref ? { ref } : {}),
      ...(fromBrowser ? { session: e.ip === PHONE_IP ? PHONE_SESSION : LAPTOP_SESSION } : {}),
      ...(source === "user" || source === "agent" ? { request: hex(r, 16) } : {}),
      ...(ROUTES[e.action] && (source === "user" || source === "agent") ? { route: ROUTES[e.action] } : {}),
      version: VERSION,
    };
  });
}

/**
 * What Warden (warden.ts) did on its own over the last days: a container
 * restart, a cleanup, a network outage it fixed, and
 * what it found and left to the owner.
 */
function wardenActivity(now: number, add: (t: number, e: Omit<Draft, "t">) => void) {
  const w = { ip: "local", ua: "", source: "warden" as const };
  add(now - 6 * DAY, { ip: LAPTOP_IP, ua: LAPTOP_UA, action: "warden.settings", target: "", result: "ok", details: { enabled: true, containers: true, processes: true, disk: true, network: true } });
  add(now - 4 * DAY - 3 * HOUR, {
    ...w,
    action: "warden.containers.restart",
    target: "jellyfin",
    result: "ok",
    durationMs: 8400,
    details: { attempt: 1, of: 3, reason: "Its health check failed 3 times in a row.", result: "Restarted jellyfin; healthy again" },
  });
  add(now - 3 * DAY, {
    ...w,
    action: "warden.disk.images",
    target: "Docker images",
    result: "ok",
    durationMs: 12_300,
    details: { reason: "Cleanup (weekly): images no container uses, beyond one older release per image to roll back to.", freed: 4_830_000_000, result: "Removed 9 Docker images, freeing 4.5 GB", removed: ["nextcloud:29", "postgres:15", "redis:7.2", "lscr.io/linuxserver/radarr (3f2a9c1d)"] },
  });
  add(now - 3 * DAY + MIN, { ...w, action: "warden.disk.builds", target: "Docker build cache", result: "ok", details: { freed: 812_000_000, result: "Cleared Docker's build cache, freeing 774.4 MB" } });
  add(now - 3 * DAY + 2 * MIN, {
    ...w,
    action: "warden.disk.volumes",
    target: "Docker volumes",
    result: "found: 2 Docker volumes are not used by any container",
    details: { volumes: ["old-nextcloud_db", "test_data"], count: 1 },
  });
  add(now - 30 * HOUR, { ...w, action: "warden.network.outage", target: "eth0", result: "started: the network connection dropped", details: { step: "link", gateway: "192.168.1.1" } });
  add(now - 30 * HOUR + 70_000, { ...w, action: "warden.network.reconnect", target: "eth0", result: "ok", details: { step: "link", attempt: 1, of: 2, result: "Reconnect eth0" } });
  add(now - 30 * HOUR + 95_000, {
    ...w,
    action: "warden.network.outage",
    target: "eth0",
    result: "ended: The network was down for 1 min (the network connection dropped); back after Warden's fix: Reconnect eth0",
    durationMs: 95_000,
    details: { step: "link", fixes: ["Reconnect eth0"], fixedBy: "Reconnect eth0" },
  });
}

/**
 * What the agents in mcp.ts did: connected by the owner, then the briefing
 * reads every morning and Claude Code looks around (folded into one
 * mcp.read entry per tool, with a count) and once restarted a container
 * and had an update check approved.
 */
function agentActivity(now: number, r: () => number, add: (t: number, e: Omit<Draft, "t">) => void) {
  const laptop = { ip: LAPTOP_IP, ua: LAPTOP_UA };
  const claude = { ip: LAPTOP_IP, ua: CLAUDE_UA, source: "agent" as const };
  const briefing = { ip: BRIEFING_IP, ua: BRIEFING_UA, source: "agent" as const };
  const read = (t: number, who: typeof claude, agent: typeof CLAUDE, tool: string, count: number) =>
    add(t, { ...who, agent: { ...agent, tool }, action: "mcp.read", target: tool, result: "ok", details: { count } });

  add(now - 12 * DAY, { ...laptop, action: "mcp.settings", target: "", result: "ok", details: { enabled: true, network: "local", approvalMinutes: 15 } });
  add(now - 12 * DAY + 2 * MIN, { ...laptop, action: "mcp.agent.create", target: CLAUDE.name, result: "ok", details: { id: CLAUDE.id, level: "admin" } });
  add(now - 9 * DAY, { ...laptop, action: "mcp.agent.create", target: BRIEFING.name, result: "ok", details: { id: BRIEFING.id, level: "read" } });
  add(now - 2 * DAY, { ...laptop, action: "mcp.agent.create", target: "Media helper", result: "ok", details: { id: "5c0e7b3d91fa", level: "operate" } });

  // The briefing, each morning since it was connected.
  for (let d = 8; d >= 0; d--) {
    const base = now - d * DAY;
    const t = base - (base % DAY) + 5 * HOUR + 30 * MIN + r() * 4 * MIN;
    if (t > now - 5 * HOUR) continue;
    read(t, briefing, BRIEFING, "system_overview", 1);
    read(t + 1_500, briefing, BRIEFING, "updates_status", 1);
    read(t + 2_800, briefing, BRIEFING, "storage", 1);
    if (r() < 0.6) read(t + 4_000, briefing, BRIEFING, "media_activity", 1);
  }

  // Claude Code, on some evenings.
  const running = CONTAINERS.filter((c) => c.state === "running").map((c) => c.name);
  for (let d = 11; d >= 0; d--) {
    if (r() < 0.45 && d !== 0 && d !== 3 && d !== 4) continue;
    const base = now - d * DAY;
    let t = d === 0 ? now - 9 * MIN : base - (base % DAY) + 19 * HOUR + r() * 3 * HOUR;
    read(t, claude, CLAUDE, "list_containers", 1 + Math.floor(r() * 4));
    t += (1 + r() * 4) * MIN;
    read(t, claude, CLAUDE, "container_logs", 2 + Math.floor(r() * 9));
    t += (1 + r() * 3) * MIN;
    if (r() < 0.5) read(t, claude, CLAUDE, "recent_events", 1 + Math.floor(r() * 3));
    if (d === 4) {
      const name = pick(running, r);
      add(t + MIN, { ...claude, agent: { ...CLAUDE, tool: "container_action" }, action: "containers.restart", target: name, result: "ok", details: { id: hex(r, 64) } });
    }
    if (d === 3) {
      // An update check, which needs admin rights: asked for, approved from the phone, run.
      const summary = "Refresh package databases and check for OS updates";
      const reqId = "Lw2ZpX7cQe9KmT4a";
      add(t + MIN, {
        ...claude,
        key: "approval-req",
        agent: { ...CLAUDE, tool: "check_updates" },
        action: "mcp.approval.requested",
        target: summary,
        result: "ok",
        details: { id: reqId, tool: "check_updates", method: "POST", path: "/api/pkg/check", args: {}, expires: new Date(t + 16 * MIN).toISOString() },
      });
      add(t + 3 * MIN, { ip: PHONE_IP, ua: PHONE_UA, refKey: "approval-req", action: "mcp.approval.approved", target: summary, result: "ok", elevation: "sudo", details: { id: reqId, tool: "check_updates", status: 200 } });
      add(t + 3 * MIN + 2_000, {
        ...claude,
        refKey: "approval-req",
        agent: { ...CLAUDE, tool: "check_updates" },
        action: "pkg.refresh",
        target: "Refresh package databases",
        result: "ok",
        elevation: "sudo",
        details: { argv: [WARGO, "helper", "pkg-run", "--", "apt-get", "-q", "update"] },
      });
    }
  }
}

function hex(r: () => number, n: number) {
  let s = "";
  for (let i = 0; i < n; i++) s += Math.floor(r() * 16).toString(16);
  return s;
}

// Version 4: entries say who made them (browser, Wargo, job or agent) and
// carry the request, session, duration and output fields.
const log = persisted<AuditEntry[]>("audit", generate, 5);

/** Reads the log file an entry's output names (updates.ts provides it), or null when it is no longer kept. */
let readLog: (path: string) => string[] | null = () => null;
export function provideLogs(fn: (path: string) => string[] | null) {
  readLog = fn;
}

const ACCENTS = ["periwinkle", "lilac", "sky", "mint", "rose", "peach", "mono"];
const appearance = persisted<{ accent: string }>("appearance", () => ({ accent: "periwinkle" }));

const requestId = () => Array.from(crypto.getRandomValues(new Uint8Array(8)), (x) => x.toString(16).padStart(2, "0")).join("");

/**
 * Adds an entry for something the visitor did, or (system) Wargo did on its
 * own, or (job) a job started earlier finished; returns its id so a later
 * entry can point at it with ref. Other demo modules call this.
 */
export function recordAudit(e: {
  action: string;
  target: string;
  result?: string;
  elevation?: string;
  details?: unknown;
  system?: boolean;
  job?: boolean;
  /** Done by Warden (warden.ts). */
  warden?: boolean;
  ref?: number;
  durationMs?: number;
  output?: AuditOutput;
}): number {
  const source: AuditSource = e.job ? "job" : e.warden ? "warden" : e.system ? "system" : "user";
  const user = source === "user";
  let id = 0;
  log.update((l) => {
    const last = l[l.length - 1];
    id = (last?.id ?? 1000) + 1;
    l.push({
      id,
      ts: new Date().toISOString(),
      ip: user ? LAPTOP_IP : "local",
      ua: user ? navigator.userAgent : "",
      action: e.action,
      target: e.target,
      result: e.result ?? "ok",
      source,
      ...(e.elevation ? { elevation: e.elevation } : {}),
      ...(e.details !== undefined ? { details: e.details } : {}),
      ...(e.ref ? { ref: e.ref } : {}),
      ...(e.durationMs ? { durationMs: Math.round(e.durationMs) } : {}),
      ...(e.output ? { output: e.output, hasOutput: true } : {}),
      ...(user ? { session: LAPTOP_SESSION, request: requestId(), ...(ROUTES[e.action] ? { route: ROUTES[e.action] } : {}) } : {}),
      version: VERSION,
    });
  });
  return id;
}

/** An entry as the list shows it: without its output, which only GET /api/audit/{id} sends. */
const listed = ({ output: _output, ...e }: AuditEntry): AuditEntry => e;

export const handlers: (RequestHandler | WebSocketHandler)[] = [
  api.get("/api/audit", ({ request }) => {
    const q = query(request);
    const limit = Math.min(Math.max(Number(q.get("limit")) || 100, 1), 500);
    const before = Number(q.get("before")) || 0;
    const prefix = q.get("prefix") ?? "";
    // Repeatable exact matches, like the server (Home's Activity card).
    const actions = q.getAll("action");
    if (actions.length > 10) return badRequest("too many actions");
    const source = q.get("source") ?? "";
    if (source && !["user", "system", "job", "agent", "warden"].includes(source)) return badRequest("invalid source");
    const agent = q.get("agent") ?? "";
    const ref = Number(q.get("ref")) || 0;
    const rows: AuditEntry[] = [];
    const all = log.get();
    for (let i = all.length - 1; i >= 0 && rows.length < limit; i--) {
      const e = all[i];
      if (before > 0 && e.id >= before) continue;
      if (prefix && !e.action.startsWith(prefix)) continue;
      if (actions.length && !actions.includes(e.action)) continue;
      if (source && e.source !== source) continue;
      if (agent && e.agent?.id !== agent) continue;
      if (ref && e.ref !== ref) continue;
      rows.push(listed(e));
    }
    return json(rows);
  }),

  api.get("/api/audit/:id", ({ params }) => {
    const id = Number(params.id);
    if (!Number.isInteger(id) || id <= 0) return badRequest("invalid id");
    const all = log.get();
    const entry = all.find((e) => e.id === id);
    if (!entry) return fail(404, "not_found", "Not found");
    // The entry it points at and the ones pointing at it.
    const related = all.filter((e) => e.id === entry.ref || e.ref === id).slice(0, 20).map(listed);
    return json({ entry, related });
  }),

  api.get("/api/audit/:id/log", ({ params }) => {
    const entry = log.get().find((e) => e.id === Number(params.id));
    if (!entry) return fail(404, "not_found", "Not found");
    if (!entry.output?.log) return fail(404, "no_log", "This entry has no log file");
    const lines = readLog(entry.output.log);
    if (!lines) return fail(404, "log_gone", "This log is no longer kept");
    return json({ path: entry.output.log, lines, truncated: false });
  }),

  api.get("/api/appearance", () => json(appearance.get())),

  api.put("/api/appearance", async ({ request }) => {
    const { accent } = await body<{ accent?: string }>(request);
    if (!accent || !ACCENTS.includes(accent)) return badRequest("unknown accent colour");
    recordAudit({ action: "appearance.settings", target: accent });
    return json(appearance.set({ accent }));
  }),
];
