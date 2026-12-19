// SPDX-License-Identifier: AGPL-3.0-only
// Settings → Integrations: the Prowlarr, Transmission, Plex and Jellyfin
// connections.
// Secrets are never stored or returned, only "a key is saved" flags. Each
// can be switched off from its card header, which keeps the address and
// secret but makes Wargo act as if it were not set up.
import { delay, type RequestHandler, type WebSocketHandler } from "msw";
import type {
  Discovery,
  IntegrationsStatus,
  MediaServerStatus,
  ProwlarrStatus,
  TestResult,
  TransmissionClientHint,
  TransmissionStatus,
} from "@/features/torrents/api";
import { api, badRequest, body, fail, json, notFound } from "../core/http";
import { refresh } from "../core/bus";
import { persisted } from "../core/store";
import { CONTAINERS, HOME } from "./host";
import { setMediaServers, type Provider } from "./media";
import { recordAudit } from "./settings";

export const PROWLARR_VERSION = "1.28.2.4885";
export const TRANSMISSION_VERSION = "4.0.6 (38c164933e)";
export const PLEX_VERSION = "1.41.3.9314-a0bfb8370";
export const JELLYFIN_VERSION = "10.10.3";

interface Saved {
  prowlarr: { url: string; hasKey: boolean; disabled?: boolean };
  transmission: { url: string; username: string; hasPassword: boolean; disabled?: boolean };
  plex?: MediaSaved;
  jellyfin?: MediaSaved;
}

interface MediaSaved {
  url: string;
  hasToken: boolean;
  disabled?: boolean;
}

const saved = persisted<Saved>("integrations", () => ({
  prowlarr: { url: "http://127.0.0.1:9696", hasKey: true },
  transmission: { url: "http://127.0.0.1:9091/transmission/rpc", username: "demo", hasPassword: true },
}));

/** Prowlarr's own Transmission download client (on the compose network). */
const CLIENT_HINT: TransmissionClientHint = {
  name: "Transmission",
  host: "transmission",
  port: 9091,
  useSsl: false,
  urlBase: "/transmission/",
  username: "demo",
};

const container = (name: string) => CONTAINERS.find((c) => c.name === name);

/** Hosts that reach the demo server itself. */
const LOCAL_HOSTS = new Set(["127.0.0.1", "localhost", "homelab", "homelab.local", "192.168.1.20", "100.84.12.31", "[::1]"]);

/** Whether a URL points at a running container of that name on its port. */
function reaches(raw: string, name: "prowlarr" | "transmission" | Provider): string | null {
  const c = container(name);
  let u: URL;
  try {
    u = new URL(raw);
  } catch {
    return "invalid URL";
  }
  const port = Number(u.port || (u.protocol === "https:" ? 443 : 80));
  const hostOk = LOCAL_HOSTS.has(u.hostname) || u.hostname === name;
  if (!hostOk) return `dial tcp ${u.hostname}:${port}: i/o timeout`;
  if (!c || c.state !== "running" || port !== c.port) return `dial tcp ${u.hostname}:${port}: connect: connection refused`;
  if (u.protocol === "https:") return "tls: first record does not look like a TLS handshake";
  if (name === "transmission" && !u.pathname.endsWith("/transmission/rpc")) return "Transmission answered 404 Not Found";
  return null;
}

/** Same rules as the server's normalizeURL. */
function normalizeURL(raw: string, rpcPath: string): string | null {
  raw = raw.trim();
  if (!raw) return "";
  if (!raw.includes("://")) raw = "http://" + raw;
  let u: URL;
  try {
    u = new URL(raw);
  } catch {
    return null;
  }
  if ((u.protocol !== "http:" && u.protocol !== "https:") || !u.host || u.username || u.password) return null;
  u.search = "";
  u.hash = "";
  if (rpcPath) {
    const p = u.pathname.replace(/\/+$/, "");
    u.pathname = p === "" ? rpcPath : p.endsWith("/rpc") ? p : p + "/rpc";
  } else {
    u.pathname = u.pathname.replace(/\/+$/, "");
  }
  return u.toString().replace(/\/$/, "");
}

const badURL = () => badRequest("URL must be an http(s) address like http://127.0.0.1:9696");

export function prowlarrStatus(): ProwlarrStatus {
  const p = saved.get().prowlarr;
  const out: ProwlarrStatus = { url: p.url, enabled: !p.disabled, hasApiKey: p.hasKey, configured: !!p.url && p.hasKey, available: false, hasTransmissionClient: false };
  if (!out.configured || !out.enabled) return out;
  const err = reaches(p.url, "prowlarr");
  if (err) return { ...out, error: err };
  return { ...out, available: true, version: PROWLARR_VERSION, hasTransmissionClient: true, transmissionClient: CLIENT_HINT };
}

export function transmissionStatus(): TransmissionStatus {
  const t = saved.get().transmission;
  const out: TransmissionStatus = { url: t.url, enabled: !t.disabled, username: t.username, hasPassword: t.hasPassword, configured: !!t.url, available: false };
  if (!out.configured || !out.enabled) return out;
  const err = reaches(t.url, "transmission");
  if (err) return { ...out, error: err };
  return { ...out, available: true, version: TRANSMISSION_VERSION };
}

/** Plex starts out connected; Jellyfin starts out not set up. */
const MEDIA_DEFAULTS: Record<Provider, MediaSaved> = {
  plex: { url: "http://127.0.0.1:32400", hasToken: true },
  jellyfin: { url: "", hasToken: false },
};
const MEDIA: Record<Provider, { name: string; secret: string; secretRe: RegExp; version: string; example: string }> = {
  plex: { name: "Plex", secret: "token", secretRe: /^[A-Za-z0-9_-]{16,64}$/, version: PLEX_VERSION, example: "http://127.0.0.1:32400" },
  jellyfin: { name: "Jellyfin", secret: "API key", secretRe: /^[A-Za-z0-9]{16,128}$/, version: JELLYFIN_VERSION, example: "http://127.0.0.1:8096" },
};
const isMedia = (name: string): name is Provider => name === "plex" || name === "jellyfin";
const mediaSaved = (p: Provider): MediaSaved => saved.get()[p] ?? MEDIA_DEFAULTS[p];

export function mediaStatus(p: Provider): MediaServerStatus {
  const m = mediaSaved(p);
  const out: MediaServerStatus = { url: m.url, enabled: !m.disabled, hasToken: m.hasToken, configured: !!m.url && m.hasToken, available: false };
  if (!out.configured || !out.enabled) return out;
  const err = reaches(m.url, p);
  if (err) return { ...out, error: err };
  return { ...out, available: true, version: MEDIA[p].version };
}
export const plexStatus = () => mediaStatus("plex");
export const jellyfinStatus = () => mediaStatus("jellyfin");

setMediaServers(() => {
  const one = (p: Provider) => {
    const s = mediaStatus(p);
    return { configured: s.configured && s.enabled, available: s.available, url: s.url, error: s.error };
  };
  return { plex: one("plex"), jellyfin: one("jellyfin") };
});

const status = (): IntegrationsStatus => ({ prowlarr: prowlarrStatus(), transmission: transmissionStatus(), plex: plexStatus(), jellyfin: jellyfinStatus() });

const PLEX_PREFS = `${HOME}/stacks/media/plex/config/Library/Application Support/Plex Media Server/Preferences.xml`;
/** A Plex Media Server package left installed from before the container (its service is stopped). */
const NATIVE_PLEX_PREFS = "/var/lib/plexmediaserver/Library/Application Support/Plex Media Server/Preferences.xml";

const CONFIG_PATH = `${HOME}/stacks/media/prowlarr/config.xml`;

function discovery(): Discovery {
  const pw = container("prowlarr");
  const tr = container("transmission");
  const px = container("plex");
  const jf = container("jellyfin");
  const d: Discovery = { docker: { available: true }, prowlarr: [], transmission: [], plex: [], jellyfin: [] };
  // Plex runs on the host network: no published ports, so 127.0.0.1.
  if (px) d.plex.push({ source: "container", container: px.name, image: px.image, state: px.state, url: `http://127.0.0.1:${px.port}`, configPath: PLEX_PREFS, configReadable: true });
  // Found by its config file, owned by the plex user, so Wargo can't read it.
  d.plex.push({ source: "native", container: "Native install", image: "", state: "", note: "Installed, but not answering on its default port", configPath: NATIVE_PLEX_PREFS, configReadable: false });
  // Jellyfin publishes 8096; there is no secret to import.
  if (jf) d.jellyfin.push({ source: "container", container: jf.name, image: jf.image, state: jf.state, url: `http://127.0.0.1:${jf.port}` });
  if (pw)
    d.prowlarr.push({
      source: "container",
      container: pw.name,
      image: pw.image,
      state: pw.state,
      url: `http://127.0.0.1:${pw.port}`,
      configPath: CONFIG_PATH,
      configReadable: true,
    });
  if (tr) d.transmission.push({ source: "container", container: tr.name, image: tr.image, state: tr.state, url: `http://127.0.0.1:${tr.port}/transmission/rpc` });
  if (prowlarrStatus().available)
    d.transmissionFromProwlarr = {
      name: CLIENT_HINT.name,
      url: "http://transmission:9091/transmission/rpc",
      host: CLIENT_HINT.host,
      port: CLIENT_HINT.port,
      username: CLIENT_HINT.username,
    };
  return d;
}

interface ProwlarrInput {
  url?: string;
  apiKey?: string | null;
}
interface MediaInput {
  url?: string;
  token?: string | null;
}
interface TransmissionInput {
  url?: string;
  username?: string;
  password?: string | null;
}

export const handlers: (RequestHandler | WebSocketHandler)[] = [
  api.get("/api/integrations", () => json(status())),

  api.get("/api/integrations/discover", async () => json(discovery())),

  api.put("/api/integrations/prowlarr", async ({ request }) => {
    const inp = await body<ProwlarrInput>(request);
    const u = normalizeURL(inp.url ?? "", "");
    if (u === null) return badURL();
    saved.update((s) => {
      s.prowlarr = u ? { url: u, hasKey: s.prowlarr.hasKey || !!inp.apiKey?.trim(), disabled: s.prowlarr.disabled } : { url: "", hasKey: false };
    });
    return json(prowlarrStatus());
  }),

  api.put("/api/integrations/transmission", async ({ request }) => {
    const inp = await body<TransmissionInput>(request);
    const u = normalizeURL(inp.url ?? "", "/transmission/rpc");
    if (u === null) return badURL();
    saved.update((s) => {
      s.transmission = u
        ? { url: u, username: (inp.username ?? "").trim(), hasPassword: s.transmission.hasPassword || !!inp.password, disabled: s.transmission.disabled }
        : { url: "", username: "", hasPassword: false };
    });
    return json(transmissionStatus());
  }),

  ...(["plex", "jellyfin"] as const).map((p) =>
    api.put(`/api/integrations/${p}`, async ({ request }) => {
      const inp = await body<MediaInput>(request);
      const u = normalizeURL(inp.url ?? "", "");
      if (u === null) return badRequest(`URL must be an http(s) address like ${MEDIA[p].example}`);
      const tok = inp.token?.trim() ?? "";
      if (tok && !MEDIA[p].secretRe.test(tok)) return badRequest(`That does not look like a ${MEDIA[p].name} ${MEDIA[p].secret}`);
      const cur = mediaSaved(p);
      saved.update((s) => {
        // A new address forgets the saved secret, as Wargo does.
        s[p] = u ? { url: u, hasToken: !!tok || (cur.hasToken && cur.url === u), disabled: cur.url ? cur.disabled : false } : { url: "", hasToken: false };
      });
      recordAudit({ action: `integrations.${p}.update`, target: u ?? "", details: { tokenChanged: !!tok } });
      return json(mediaStatus(p));
    }),
  ),

  api.post("/api/integrations/plex/import-token", async ({ request }) => {
    const inp = await body<{ configPath?: string; url?: string }>(request);
    if (inp.configPath !== PLEX_PREFS) return fail(403, "not_detected", "That path is not the Preferences.xml of a detected Plex container");
    const u = normalizeURL(inp.url?.trim() || mediaSaved("plex").url || "http://127.0.0.1:32400", "");
    if (u === null) return badURL();
    saved.update((s) => {
      s.plex = { url: u, hasToken: true, disabled: mediaSaved("plex").disabled };
    });
    return json(plexStatus());
  }),

  api.put("/api/integrations/:name/enabled", async ({ request, params }) => {
    const name = String(params.name);
    const labels: Record<string, string> = { prowlarr: "Prowlarr", transmission: "Transmission", plex: "Plex", jellyfin: "Jellyfin" };
    if (!labels[name]) return notFound();
    const inp = await body<{ enabled?: boolean }>(request);
    if (typeof inp.enabled !== "boolean") return badRequest("enabled is required");
    const on = inp.enabled;
    const statusOf = () => (name === "prowlarr" ? prowlarrStatus() : name === "transmission" ? transmissionStatus() : mediaStatus(name as Provider));
    const cur = isMedia(name) ? mediaSaved(name) : saved.get()[name as "prowlarr" | "transmission"];
    if (!cur.url) {
      if (!on) return fail(409, "not_configured", `${labels[name]} is not set up`);
      return json(statusOf());
    }
    if (!cur.disabled === on) return json(statusOf());
    saved.update((s) => {
      if (isMedia(name)) s[name] = { ...mediaSaved(name), disabled: !on };
      else s[name as "prowlarr" | "transmission"].disabled = !on;
    });
    recordAudit({ action: `integrations.${name}.${on ? "enable" : "disable"}`, target: cur.url });
    // Open Torrents pages stop (or start) showing the list.
    if (name === "transmission") refresh("transmission");
    return json(statusOf());
  }),

  api.post("/api/integrations/:name/test", async ({ request, params }) => {
    // A real round trip to the service takes a moment.
    await delay(400 + Math.random() * 500);
    const s = saved.get();
    if (params.name === "prowlarr") {
      const inp = await body<ProwlarrInput>(request);
      const u = inp.url ? normalizeURL(inp.url, "") : s.prowlarr.url;
      if (u === null) return badURL();
      if (!u || !(inp.apiKey || s.prowlarr.hasKey)) return badRequest("URL and API key are required");
      const err = reaches(u, "prowlarr");
      const res: TestResult = err ? { ok: false, error: err, url: u } : { ok: true, version: PROWLARR_VERSION, hasTransmissionClient: true, transmissionClient: CLIENT_HINT, url: u };
      return json(res);
    }
    if (params.name === "transmission") {
      const inp = await body<TransmissionInput>(request);
      const u = inp.url ? normalizeURL(inp.url, "/transmission/rpc") : s.transmission.url;
      if (u === null) return badURL();
      if (!u) return badRequest("URL is required");
      const err = reaches(u, "transmission");
      const res: TestResult = err ? { ok: false, error: err, url: u } : { ok: true, version: TRANSMISSION_VERSION, url: u };
      return json(res);
    }
    const name = String(params.name);
    if (isMedia(name)) {
      const inp = await body<MediaInput>(request);
      const cur = mediaSaved(name);
      const u = inp.url ? normalizeURL(inp.url, "") : cur.url;
      if (u === null) return badURL();
      const tok = inp.token?.trim() ?? "";
      if (!tok && cur.hasToken && u !== cur.url) return badRequest(`Enter the ${MEDIA[name].secret} to test a different address`);
      if (!u || !(tok || cur.hasToken)) return badRequest(`URL and ${MEDIA[name].secret} are required`);
      if (tok && !MEDIA[name].secretRe.test(tok)) return badRequest(`That does not look like a ${MEDIA[name].name} ${MEDIA[name].secret}`);
      const err = reaches(u, name);
      const res: TestResult = err ? { ok: false, error: err, url: u } : { ok: true, version: MEDIA[name].version, url: u };
      return json(res);
    }
    return notFound();
  }),

  api.post("/api/integrations/prowlarr/import-key", async ({ request }) => {
    const inp = await body<{ configPath?: string; url?: string }>(request);
    if (inp.configPath !== CONFIG_PATH) return fail(403, "not_detected", "That path is not the /config mount of a detected Prowlarr container");
    const u = normalizeURL(inp.url?.trim() || saved.get().prowlarr.url || "http://127.0.0.1:9696", "");
    if (u === null) return badURL();
    saved.update((s) => {
      s.prowlarr = { url: u, hasKey: true, disabled: s.prowlarr.disabled };
    });
    return json(prowlarrStatus());
  }),
];
