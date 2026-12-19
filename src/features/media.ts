// SPDX-License-Identifier: AGPL-3.0-only
// Media servers (Home feed, Settings → Integrations): who is watching, what
// was watched and what was added, on a made-up Plex server and, once it is
// connected, a made-up Jellyfin server. Like Wargo's media API, both are
// merged into one view with keys namespaced "<provider>:<key>". Posters are
// drawn here.
import type { RequestHandler } from "msw";
import { HttpResponse } from "msw";
import type { MediaActivity, MediaItem, MediaSession } from "@/features/media/api";
import { api, badRequest, fail, json, query } from "../core/http";

const MIN = 60;
const HOUR = 60 * MIN;
const DAY = 24 * HOUR;
const now = () => Math.floor(Date.now() / 1000);

export type Provider = "plex" | "jellyfin";
/** Display order, Plex first. */
const PROVIDERS: Provider[] = ["plex", "jellyfin"];
const NAMES: Record<Provider, string> = { plex: "Plex", jellyfin: "Jellyfin" };

/** A media server as Settings → Integrations has it. */
export interface ServerState {
  /** Set up and switched on. */
  configured: boolean;
  available: boolean;
  url: string;
  error?: string;
}

let servers: () => Record<Provider, ServerState> = () => ({
  plex: { configured: true, available: true, url: "" },
  jellyfin: { configured: false, available: false, url: "" },
});
/** integrations.ts tells this module how each server is set up. */
export function setMediaServers(fn: () => Record<Provider, ServerState>) {
  servers = fn;
}

// --- posters ---

type Poster = [string, string, string];

/** Plex poster colours per library item (rating key). */
const PLEX_POSTERS: Record<string, Poster> = {
  101: ["Severance", "#2b4f6e", "#9cc3d9"],
  102: ["The Bear", "#6e3b2b", "#e7b08c"],
  103: ["Slow Horses", "#3e4a2e", "#c2cf9a"],
  104: ["Andor", "#4a2e2e", "#d9a38c"],
  105: ["Dune: Part Two", "#6b4a1f", "#f0c987"],
  106: ["Past Lives", "#3b3360", "#c7bdf0"],
  107: ["Silo", "#2e3a40", "#a9c2cc"],
  108: ["Perfect Days", "#2f5a4e", "#a8dccb"],
  109: ["Arrival", "#33363d", "#c9ccd6"],
  110: ["Blue Eye Samurai", "#23304f", "#8fa6e0"],
};
const plexThumb = (key: number) => `/library/metadata/${key}/thumb/1730000000`;
const PLEX_THUMB_RE = /^\/library\/metadata\/(\d{1,12})\/thumb(\/\d{1,20})?$/;

/** A Jellyfin item id: 32 lower case hex digits. */
const jid = (n: number) => n.toString(16).padStart(4, "0").repeat(8);
const J = {
  severance: jid(0x5e01),
  severanceEp: jid(0x5e23),
  penguin: jid(0x9e01),
  penguinEp: jid(0x9e14),
  oppenheimer: jid(0x0b01),
  fallout: jid(0xfa01),
  falloutEp: jid(0xfa18),
  shrinking: jid(0x5401),
  civilWar: jid(0xc101),
  jordan: jid(0x1001),
  demo: jid(0x1002),
  appleTv: jid(0xa77e),
};
const JELLYFIN_POSTERS: Record<string, Poster> = {
  [J.severance]: ["Severance", "#1f3d57", "#7fb0cc"],
  [J.penguin]: ["The Penguin", "#2a2533", "#a99bc2"],
  [J.oppenheimer]: ["Oppenheimer", "#5a2a14", "#f2a65a"],
  [J.fallout]: ["Fallout", "#3d4a1f", "#e0d27a"],
  [J.shrinking]: ["Shrinking", "#1f4f5a", "#9fe0e0"],
  [J.civilWar]: ["Civil War", "#4a1f1f", "#d98c8c"],
};
const jellyfinThumb = (id: string) => `/Items/${id}/Images/Primary`;
const JELLYFIN_THUMB_RE = /^\/Items\/([0-9a-f]{32})\/Images\/Primary$/;

const esc = (s: string) => s.replace(/[&<>"]/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;" })[c]!);

/** A simple poster: the title on a two-tone gradient. */
function poster([title, a, b]: Poster): string {
  const words = title.split(" ");
  const lines = words.length > 2 ? [words.slice(0, Math.ceil(words.length / 2)).join(" "), words.slice(Math.ceil(words.length / 2)).join(" ")] : [title];
  return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 200 300"><defs><linearGradient id="g" x1="0" y1="0" x2="0" y2="1"><stop offset="0" stop-color="${a}"/><stop offset="1" stop-color="${b}"/></linearGradient></defs><rect width="200" height="300" fill="url(#g)"/><circle cx="150" cy="70" r="46" fill="#fff" opacity="0.12"/>${lines
    .map((l, i) => `<text x="100" y="${220 + i * 30}" text-anchor="middle" font-family="sans-serif" font-weight="700" font-size="24" fill="#fff">${esc(l)}</text>`)
    .join("")}</svg>`;
}

// --- activity ---

interface Activity {
  sessions: MediaSession[];
  history: MediaItem[];
  recent: MediaItem[];
}

/** Plex: plays in progress (moving forward in real time), history and additions. */
function plexActivity(): Activity {
  const t = Date.now();
  const n = now();
  const ep = 52 * 60_000;
  const movie = 166 * 60_000;
  const sessions: MediaSession[] = [
    {
      provider: "plex",
      sessionKey: "plex:41",
      itemKey: "plex:1017",
      showKey: "plex:101",
      type: "episode",
      title: "Woe's Hollow",
      grandparentTitle: "Severance",
      parentIndex: 1,
      index: 7,
      viewOffset: (t / 3) % ep,
      duration: ep,
      user: "alex",
      player: "Living Room TV",
      product: "Plex for Android TV",
      state: "playing",
      local: true,
      decision: "transcode",
      thumb: plexThumb(101),
    },
    {
      provider: "plex",
      sessionKey: "plex:42",
      itemKey: "plex:105",
      type: "movie",
      title: "Dune: Part Two",
      year: 2024,
      viewOffset: 71 * 60_000,
      duration: movie,
      user: "sam",
      player: "Sam's iPhone",
      product: "Plex for iOS",
      state: "paused",
      local: false,
      decision: "directplay",
      thumb: plexThumb(105),
    },
  ];
  const item = (key: string, o: Omit<MediaItem, "provider" | "key" | "at">, ago: number): MediaItem => ({ provider: "plex", key: `plex:${key}`, at: n - ago, ...o });
  const history = [
    item("h9", { type: "episode", title: "Half Loop", grandparentTitle: "Severance", parentIndex: 1, index: 3, user: "alex" }, 3 * HOUR),
    item("h8", { type: "episode", title: "In Perpetuity", grandparentTitle: "Severance", parentIndex: 1, index: 2, user: "alex" }, 4 * HOUR),
    item("h7", { type: "episode", title: "Good News About Hell", grandparentTitle: "Severance", parentIndex: 1, index: 1, user: "alex" }, 5 * HOUR),
    item("h6", { type: "movie", title: "Perfect Days", year: 2023, user: "demo", thumb: plexThumb(108) }, 1 * DAY + 2 * HOUR),
    item("h5", { type: "episode", title: "Fishes", grandparentTitle: "The Bear", parentIndex: 2, index: 6, user: "sam" }, 2 * DAY),
    item("h4", { type: "movie", title: "Arrival", year: 2016, user: "demo", thumb: plexThumb(109) }, 3 * DAY),
    item("h3", { type: "episode", title: "Failure's Bastards", grandparentTitle: "Slow Horses", parentIndex: 1, index: 1, user: "demo" }, 4 * DAY),
    item("h2", { type: "episode", title: "Kassa", grandparentTitle: "Andor", parentIndex: 1, index: 1, user: "sam" }, 5 * DAY),
  ];
  const recent = [
    item("1102", { type: "season", title: "Season 2", parentTitle: "Blue Eye Samurai", leafCount: 8, thumb: plexThumb(110) }, 6 * HOUR),
    item("106", { type: "movie", title: "Past Lives", year: 2023, thumb: plexThumb(106) }, 1 * DAY),
    item("1074", { type: "episode", title: "The Getaway", grandparentTitle: "Silo", parentIndex: 2, index: 4, thumb: plexThumb(107) }, 2 * DAY),
    item("1034", { type: "season", title: "Season 4", parentTitle: "Slow Horses", leafCount: 6, thumb: plexThumb(103) }, 3 * DAY),
    item("105", { type: "movie", title: "Dune: Part Two", year: 2024, thumb: plexThumb(105) }, 6 * DAY),
  ];
  return { sessions, history, recent };
}

/** Jellyfin: the transcode processes.ts shows, a few plays and additions. */
function jellyfinActivity(): Activity {
  const t = Date.now();
  const n = now();
  const ep = 57 * 60_000;
  const sessions: MediaSession[] = [
    {
      provider: "jellyfin",
      sessionKey: `jellyfin:${J.appleTv}:${J.severanceEp}`,
      itemKey: `jellyfin:${J.severanceEp}`,
      showKey: `jellyfin:${J.severance}`,
      type: "episode",
      title: "Who Is Alive?",
      parentTitle: "Season 2",
      grandparentTitle: "Severance",
      parentIndex: 2,
      index: 3,
      viewOffset: (8 * 60_000 + t / 4) % ep,
      duration: ep,
      user: "jordan",
      player: "Bedroom Apple TV",
      product: "Swiftfin",
      state: "playing",
      local: true,
      decision: "transcode",
      thumb: jellyfinThumb(J.severance),
    },
  ];
  const item = (o: Omit<MediaItem, "provider" | "at">, ago: number): MediaItem => ({ provider: "jellyfin", at: n - ago, ...o });
  // A play's key joins the user and the item, as Wargo's does.
  const play = (user: string, uid: string, id: string) => ({ key: `jellyfin:${uid}:${id}`, user });
  const history = [
    item({ ...play("jordan", J.jordan, J.penguinEp), type: "episode", title: "Cent'Anni", parentTitle: "Season 1", grandparentTitle: "The Penguin", parentIndex: 1, index: 4, thumb: jellyfinThumb(J.penguin) }, 2 * HOUR),
    item({ ...play("demo", J.demo, J.oppenheimer), type: "movie", title: "Oppenheimer", year: 2023, thumb: jellyfinThumb(J.oppenheimer) }, 1 * DAY + 5 * HOUR),
    item({ ...play("jordan", J.jordan, J.falloutEp), type: "episode", title: "The Radio", parentTitle: "Season 1", grandparentTitle: "Fallout", parentIndex: 1, index: 8, thumb: jellyfinThumb(J.fallout) }, 2 * DAY + 3 * HOUR),
  ];
  const recent = [
    // Episodes of one show added together are grouped, counting the new ones.
    item({ key: `jellyfin:${J.shrinking}`, type: "show", title: "Shrinking", year: 2023, leafCount: 3, thumb: jellyfinThumb(J.shrinking) }, 3 * HOUR),
    item({ key: `jellyfin:${J.civilWar}`, type: "movie", title: "Civil War", year: 2024, thumb: jellyfinThumb(J.civilWar) }, 2 * DAY + 6 * HOUR),
  ];
  return { sessions, history, recent };
}

const ACTIVITY: Record<Provider, () => Activity> = { plex: plexActivity, jellyfin: jellyfinActivity };

/** Plays in progress for the notifications panel, from every server that answers. */
export function currentSessions(): MediaSession[] {
  const st = servers();
  return PROVIDERS.filter((p) => st[p].configured && st[p].available).flatMap((p) => ACTIVITY[p]().sessions);
}

/** Like Wargo's webURL: the server's web app, except for loopback addresses. */
function webURL(base: string): string {
  let u: URL;
  try {
    u = new URL(base);
  } catch {
    return "";
  }
  const h = u.hostname.replace(/^\[|\]$/g, "");
  if (h.toLowerCase() === "localhost" || /^127\./.test(h) || h === "::1") return "";
  return base.replace(/\/+$/, "") + "/web/index.html";
}

const PAGE_N = 8;
const MAX_N = 50;
const RFC3339 = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$/i;

export const handlers: RequestHandler[] = [
  // Every configured server merged, or provider= alone; limit, from and to
  // ask for a window of plays and additions.
  api.get("/api/media/activity", ({ request }) => {
    const q = query(request);
    let n = PAGE_N;
    let from = -Infinity;
    let to = Infinity;
    const limit = q.get("limit");
    if (limit) {
      const v = /^[+-]?\d+$/.test(limit) ? Number(limit) : NaN;
      if (!(v >= 1 && v <= MAX_N)) return badRequest(`limit must be 1 to ${MAX_N}`);
      n = v;
    }
    for (const key of ["from", "to"] as const) {
      const v = q.get(key);
      if (!v) continue;
      const ms = RFC3339.test(v) ? Date.parse(v) : NaN;
      if (Number.isNaN(ms)) return badRequest(`${key} must be an RFC 3339 time`);
      if (key === "from") from = ms / 1000;
      else to = ms / 1000;
    }
    if (from > to) return badRequest("from must not be after to");

    const st = servers();
    const id = q.get("provider") ?? "";
    let ps: Provider[];
    if (id) {
      if (!(PROVIDERS as string[]).includes(id)) return badRequest(`unknown provider ${JSON.stringify(id)}`);
      const p = id as Provider;
      if (!st[p].configured) return fail(409, "not_configured", `${NAMES[p]} is not configured`);
      ps = [p];
    } else {
      ps = PROVIDERS.filter((p) => st[p].configured);
      if (!ps.length) return fail(409, "not_configured", "No media server is configured");
    }

    const out: MediaActivity = { sessions: [], history: [], recent: [], updatedAt: new Date().toISOString() };
    const errors: Record<string, string> = {};
    const webUrls: Record<string, string> = {};
    let firstErr = "";
    for (const p of ps) {
      if (!st[p].available) {
        const msg = st[p].error || `${NAMES[p]} did not answer`;
        firstErr ||= msg;
        for (const sec of ["sessions", "history", "recent"]) errors[`${p}.${sec}`] = msg;
        continue;
      }
      const a = ACTIVITY[p]();
      const inWindow = (i: MediaItem) => i.at >= from && i.at <= to;
      out.sessions.push(...a.sessions);
      out.history.push(...a.history.filter(inWindow));
      out.recent.push(...a.recent.filter(inWindow));
      const w = webURL(st[p].url);
      if (w) webUrls[p] = w;
    }
    if (ps.every((p) => !st[p].available)) return fail(502, "upstream", firstErr);
    // playing before paused or buffering
    out.sessions.sort((a, b) => Number(b.state === "playing") - Number(a.state === "playing"));
    out.history = out.history.sort((a, b) => b.at - a.at).slice(0, n);
    out.recent = out.recent.sort((a, b) => b.at - a.at).slice(0, n);
    if (Object.keys(errors).length) out.errors = errors;
    if (Object.keys(webUrls).length) out.webUrls = webUrls;
    return json(out);
  }),

  api.get("/api/media/thumb", ({ request }) => {
    const q = query(request);
    const id = q.get("provider") ?? "";
    if (!(PROVIDERS as string[]).includes(id)) return badRequest("unknown provider");
    const p = id as Provider;
    if (!servers()[p].configured) return fail(409, "not_configured", `${NAMES[p]} is not configured`);
    const path = q.get("path") ?? "";
    const m = (p === "plex" ? PLEX_THUMB_RE : JELLYFIN_THUMB_RE).exec(path);
    if (!m) return badRequest("invalid image path");
    const w = q.get("w");
    if (w && !/^[+-]?\d+$/.test(w)) return badRequest("invalid width");
    const art = (p === "plex" ? PLEX_POSTERS : JELLYFIN_POSTERS)[m[1]] ?? ["", "#333", "#999"];
    return new HttpResponse(poster(art), { headers: { "Content-Type": "image/svg+xml", "Cache-Control": "private, max-age=86400" } });
  }),
];
