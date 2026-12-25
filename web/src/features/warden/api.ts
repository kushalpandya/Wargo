// SPDX-License-Identifier: AGPL-3.0-only
// Warden (internal/warden, internal/netwatch): settings, the network's
// state and permission, and the findings it leaves to the owner.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import type { Capabilities } from "@/app/session";
import { useSettingsSave } from "@/features/settings/save";

export type Area = NonNullable<Capabilities["warden"]>["areas"][number];

export const areaTitles: Record<Area, string> = {
  containers: "Containers",
  processes: "Processes",
  disk: "Disk cleanup",
  network: "Network",
  security: "Security",
};

/** How known vulnerabilities in containers are found (off by default). */
export type CVEScanner = "off" | "osv" | "trivy";

export interface WardenSettings {
  enabled: boolean;
  containers: boolean;
  processes: boolean;
  disk: boolean;
  network: boolean;
  security: boolean;
  cve: CVEScanner;
  /** Containers Warden leaves alone (the switch on a container's page). */
  containersOff: string[];
}

export interface NetworkPermission {
  /** This host needs the one-time permission for network fixes (Linux). */
  needed: boolean;
  granted: boolean;
}

export interface Outage {
  start: number;
  end?: number;
  step: "link" | "router" | "dns" | "internet";
  interface?: string;
  fixes?: string[];
  fixedBy?: string;
}

export interface NetworkStatus {
  last?: { ok: boolean; step?: string; interface?: string; gateway?: string; detail?: string; at: number };
  current?: Outage;
  outages: Outage[];
  permission: NetworkPermission;
  vpn?: { checks: { container: string; state: "protected" | "exposed" | "unknown"; checkedAt: number }[] };
}

export const wardenSettingsKey = ["warden", "settings"] as const;
export const wardenNetworkKey = ["warden", "network"] as const;
export const wardenFindingsKey = ["warden", "findings"] as const;

export type Severity = "critical" | "high" | "medium" | "low" | "info";

/** Something Warden found and left to you, open until its check no longer finds it. */
export interface Finding {
  key: string;
  area: Area;
  severity: Severity;
  action: string;
  target: string;
  title: string;
  body?: string;
  /** What you can do about it. */
  fix?: string;
  /** Where in Wargo to look. */
  link?: string;
  details?: Record<string, unknown>;
  since: string;
  seen: string;
}

export function useWardenSettings(enabled = true) {
  return useQuery({ queryKey: wardenSettingsKey, queryFn: () => api.get<WardenSettings>("/api/warden/settings"), enabled });
}

/** Saves changes to Warden's settings, shown at once (see useSettingsSave). */
export function useSaveWardenSettings() {
  const qc = useQueryClient();
  return useSettingsSave<WardenSettings>({
    queryKey: wardenSettingsKey,
    scope: "warden-settings",
    put: (s) => api.put<WardenSettings>("/api/warden/settings", s),
    onSaved: () => qc.invalidateQueries({ queryKey: ["capabilities"] }),
  });
}

export function useWardenNetwork(enabled: boolean) {
  return useQuery({ queryKey: wardenNetworkKey, queryFn: () => api.get<NetworkStatus>("/api/warden/network"), enabled, refetchInterval: 30_000 });
}

/** Grants or withdraws the network permission (asks for admin approval). */
export async function setNetworkPermission(on: boolean) {
  return on ? api.put<NetworkPermission>("/api/warden/network/permission") : api.del<NetworkPermission>("/api/warden/network/permission");
}

/** Open findings, most severe first. Invalidate wardenFindingsKey on the "warden" topic to keep them live. */
export function useWardenFindings(enabled: boolean) {
  return useQuery({
    queryKey: wardenFindingsKey,
    queryFn: () => api.get<Finding[]>("/api/warden/findings"),
    enabled,
    refetchInterval: 5 * 60_000,
  });
}

/** Leaves container name alone (on: false) or looks after it again. */
export async function setContainerWarden(name: string, on: boolean) {
  return api.put<WardenSettings>(`/api/warden/containers/${encodeURIComponent(name)}`, { on });
}
