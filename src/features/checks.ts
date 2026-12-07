// SPDX-License-Identifier: AGPL-3.0-only
// How often updates are looked for in the background (Settings → General →
// Updates): one setting shared by OS packages, Homebrew and container
// images, with an on/off switch that keeps the frequency. All three routes
// read and write the same value, like internal/schedule. Registered before
// the container handlers so /api/containers/settings is not taken for a
// container id.
import type { RequestHandler } from "msw";
import { api, badRequest, body, json } from "../core/http";
import { persisted } from "../core/store";
import { HOUR } from "../core/rand";
import { recordAudit } from "./settings";

interface UpdateSettings {
  enabled: boolean;
  checkHours: number;
}

/** Frequencies the server accepts (0 on PUT means "off, keep the frequency"). */
const ALLOWED = [6, 12, 24, 72, 168];

const saved = persisted<UpdateSettings>("updates.settings", () => ({ enabled: true, checkHours: 24 }));

/** The background check interval in ms, 0 while switched off. */
export function updateIntervalMs(): number {
  const s = saved.get();
  return s.enabled ? s.checkHours * HOUR : 0;
}

function routes(path: string, action: string): RequestHandler[] {
  return [
    api.get(path, () => json(saved.get())),
    api.put(path, async ({ request }) => {
      const inp = await body<{ enabled?: boolean; checkHours?: number }>(request);
      const next = { ...saved.get() };
      if (inp.checkHours !== undefined) {
        if (inp.checkHours === 0) next.enabled = false;
        else if (ALLOWED.includes(inp.checkHours)) next.checkHours = inp.checkHours;
        else return badRequest(`checkHours must be one of 0, ${ALLOWED.join(", ")}`);
      }
      if (inp.enabled !== undefined) next.enabled = !!inp.enabled;
      recordAudit({ action, target: next.enabled ? `check every ${next.checkHours}h` : "off", details: next });
      return json(saved.set(next));
    }),
  ];
}

export const handlers: RequestHandler[] = [
  ...routes("/api/pkg/settings", "pkg.settings"),
  ...routes("/api/brew/settings", "brew.settings"),
  ...routes("/api/containers/settings", "containers.settings"),
];
