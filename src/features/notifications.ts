// SPDX-License-Identifier: AGPL-3.0-only
// Notifications (the bell): Active is built from the demo's own torrents and
// media servers' sessions as they are right now; Recent starts with a few made-up
// problems and finds, plus the agent requests waiting for approval (mcp.ts).
// Clearing and the per-category settings are kept in this browser. Push
// needs a real server, so the demo says it isn't available.
import type { RequestHandler } from "msw";
import type { Active, Category, Item, Mode, Snapshot } from "@/features/notifications/api";
import { api, body, json, notInDemo } from "../core/http";
import { refresh, topic } from "../core/bus";
import { persisted } from "../core/store";
import { HOUR, MIN } from "../core/rand";
import { CONTAINERS } from "./host";
import { currentTorrents } from "./torrents";
import { currentSessions } from "./media";
import { approvalItems } from "./mcp";
import { wardenNotifications } from "./warden";

const DEFAULTS: Record<Category, Mode> = {
  "download.started": "push",
  "download.finished": "push",
  "stream.started": "push",
  "container.unhealthy": "push",
  "container.failed": "push",
  "updates.found": "push",
  "download.error": "push",
  "disk.full": "push",
  "agent.approval": "push",
  "warden.fixed": "app",
  "warden.problem": "push",
  "warden.approval": "push",
};

interface State {
  /** When each seeded item was cleared (ms), by id. */
  cleared: Record<string, number>;
  settings: Record<Category, Mode>;
  /** When the demo first ran in this browser, so seeded times stay put. */
  epoch: number;
}

const state = persisted<State>("notifications", () => ({ cleared: {}, settings: { ...DEFAULTS }, epoch: Date.now() }));

/** Settings saved before a category existed get its default. */
const settings = (): Record<Category, Mode> => ({ ...DEFAULTS, ...state.get().settings });

const iso = (ms: number) => new Date(ms).toISOString();

function seeded(): Item[] {
  const t0 = state.get().epoch;
  const item = (id: string, category: Category, title: string, body: string, link: string, ago: number): Item => ({
    id,
    category,
    key: id,
    title,
    body,
    link,
    createdAt: iso(t0 - ago),
    resolvedAt: null,
    clearedAt: null,
  });
  const updates = CONTAINERS.filter((c) => c.update).length;
  const errored = currentTorrents().find((t) => t.error === 2 || t.error === 3);
  return [
    item("n-unhealthy", "container.unhealthy", "jellyfin is unhealthy", "", "/containers/jellyfin", 95 * MIN),
    item("n-failed", "container.failed", "nextcloud-cron stopped with an error", "", "/containers/nextcloud-cron", 3 * HOUR),
    item("n-updates", "updates.found", `${updates + 6} updates available`, `Containers ${updates} · System 6`, "/updates", 2 * HOUR + 14 * MIN),
    ...(errored
      ? [item("n-dlerror", "download.error", "Download error", `${errored.name}: ${errored.errorString}`, "/torrents?tab=downloads", 6 * HOUR)]
      : []),
    item("n-volumes", "warden.problem", "2 Docker volumes are not used by any container", "Warden never removes volumes: one may hold a stopped project's data.", "/system/audit?source=warden", 3 * 24 * HOUR - 2 * MIN),
    item("n-finished", "download.finished", "Download finished", "archlinux-2024.11.01-x86_64.iso", "/torrents?tab=downloads", 2 * 24 * HOUR),
  ];
}

const pct = (n: number) => `${Math.floor(Math.min(1, Math.max(0, n)) * 100)}%`;

function rate(bps: number) {
  const units = ["B/s", "KB/s", "MB/s", "GB/s"];
  let i = 0;
  while (bps >= 1000 && i < units.length - 1) {
    bps /= 1000;
    i++;
  }
  return `${bps >= 10 || i === 0 ? Math.round(bps) : bps.toFixed(1)} ${units[i]}`;
}

function eta(s: number) {
  if (s < 60) return `${s}s left`;
  if (s < 3600) return `${Math.round(s / 60)}m left`;
  return `${Math.floor(s / 3600)}h ${Math.round((s % 3600) / 60)}m left`;
}

/** Every item Recent can show: the seeded ones and the agents' and Warden's requests. */
const allItems = (): Item[] => [...seeded(), ...approvalItems(), ...wardenNotifications()];

function active(): Active[] {
  const s = settings();
  const rows: Active[] = [];
  if (s["download.started"] !== "off") {
    for (const t of currentTorrents()) {
      if (t.status !== "downloading" || t.error === 2 || t.error === 3) continue;
      const parts = [pct(t.percentDone)];
      if (t.rateDownload > 0) parts.push(rate(t.rateDownload));
      if (t.eta > 0) parts.push(eta(t.eta));
      rows.push({
        id: `dl:${t.hash}`,
        category: "download.started",
        title: t.name,
        detail: parts.join(" · "),
        progress: t.percentDone,
        startedAt: iso(t.addedDate * 1000),
        link: "/torrents?tab=downloads",
      });
    }
  }
  if (s["stream.started"] !== "off") {
    const cap = (w: string) => w[0].toUpperCase() + w.slice(1);
    for (const p of currentSessions()) {
      const what = p.type === "episode" ? `${p.grandparentTitle} S${p.parentIndex} E${p.index}` : `${p.title} (${p.year})`;
      rows.push({
        id: `st:${p.sessionKey}`,
        category: "stream.started",
        title: `${p.user} is watching ${what}`,
        // "Plex · Living Room TV · Playing": the server, the player and the state.
        detail: [cap(p.provider), p.player, cap(p.state)].filter(Boolean).join(" · "),
        progress: p.duration ? p.viewOffset / p.duration : 0,
        startedAt: iso(Date.now() - p.viewOffset),
        link: "/",
      });
    }
  }
  return rows;
}

function snapshot(): Snapshot {
  const s = state.get();
  const modes = settings();
  const recent = allItems()
    .filter((i) => !s.cleared[i.id] && modes[i.category] !== "off")
    .sort((a, b) => b.createdAt.localeCompare(a.createdAt));
  return { active: active(), recent, badge: recent.length, settings: modes };
}

topic("notifications", { snapshot, tick: snapshot, every: 3000 });

export const handlers: RequestHandler[] = [
  api.get("/api/notifications", () => json(snapshot())),
  api.post("/api/notifications/clear", async ({ request }) => {
    const b = await body<{ id?: string; all?: boolean }>(request);
    const now = Date.now();
    state.update((s) => {
      for (const i of allItems()) if (b.all || i.id === b.id) s.cleared[i.id] = now;
    });
    refresh("notifications");
    return json(snapshot());
  }),
  api.put("/api/notifications/settings", async ({ request }) => {
    const next = await body<Partial<Record<Category, Mode>>>(request);
    state.update((s) => {
      s.settings = settings();
      for (const k of Object.keys(DEFAULTS) as Category[]) {
        const m = next[k];
        if (m === "off" || m === "app" || m === "push") s.settings[k] = m;
      }
    });
    refresh("notifications");
    return json(state.get().settings);
  }),
  api.get("/api/notifications/push", () => notInDemo("Push to your phone")),
  api.post("/api/notifications/push", () => notInDemo("Push to your phone")),
  api.del("/api/notifications/push", () => notInDemo("Push to your phone")),
];
