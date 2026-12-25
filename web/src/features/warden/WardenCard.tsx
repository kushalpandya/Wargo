// SPDX-License-Identifier: AGPL-3.0-only
import { useState } from "react";
import { Link } from "react-router";
import { useQueryClient } from "@tanstack/react-query";
import { ShieldCheck } from "lucide-react";
import { useCapabilities } from "@/app/session";
import { ago } from "@/lib/format";
import { Button } from "@/components/ui/button";
import { Card, CardBody, CardHeader } from "@/components/ui/card";
import { Segmented, Switch } from "@/components/ui/form";
import { ErrorNote, Notice } from "@/components/ui/misc";
import { toast } from "@/components/ui/toast";
import { enabledToggle } from "@/features/settings/save";
import { SettingRow, SettingsList } from "@/features/settings/shared";
import {
  setContainerWarden,
  setNetworkPermission,
  useSaveWardenSettings,
  useWardenNetwork,
  useWardenSettings,
  wardenNetworkKey,
  wardenSettingsKey,
  areaTitles,
  type Area,
  type CVEScanner,
  type NetworkStatus,
} from "./api";

const descriptions: Record<Area, string> = {
  containers: "Restarts containers whose health check fails or whose web page stops answering, and the containers sharing their network after they restart.",
  processes: "Restarts containers piling up zombie processes. Asks you before stopping a process that keeps a core busy.",
  disk:
    "Weekly, and when a disk passes 90%: removes Docker images no container uses (keeping one older release), build caches and old build files. Asks you before clearing package caches. Never touches volumes.",
  network: "Checks the connection every minute, records outages and reconnects after them. Tells you if a VPN container leaks your home address.",
  security:
    "Checks the firewall, SSH settings and failed logins, container ports open past the firewall, and containers that can take over the server. Only reports, on Home: it never changes a firewall or blocks anyone.",
};

const scanners: { value: CVEScanner; label: string }[] = [
  { value: "off", label: "Off" },
  { value: "osv", label: "OSV.dev" },
  { value: "trivy", label: "Trivy" },
];

const scannerText: Record<CVEScanner, string> = {
  off: "Pick a scanner to look up known vulnerabilities in running containers' images, once a day.",
  osv: "Sends the names and versions of the packages in Debian, Ubuntu and Alpine images to OSV.dev, Google's open vulnerability database. Nothing runs in your containers.",
  trivy: "Runs Trivy (aquasec/trivy) in a container, which downloads its database and each image from its registry and scans everything in it. Thorough but heavier: its cache can take a few GB of disk.",
};

/** Settings › Maintenance: Warden's switches, the network permission and the vulnerability scanner. */
export function WardenCard() {
  const { data: caps } = useCapabilities();
  const offered = caps?.warden?.areas ?? [];
  const { data: v, error } = useWardenSettings(!!caps?.warden);
  const update = useSaveWardenSettings();
  if (!caps?.warden) return null;
  const on = !!v?.enabled;
  return (
    <Card>
      <CardHeader
        title="Warden"
        icon={<ShieldCheck />}
        tint="iris"
        toggle={enabledToggle("Let Warden look after this server", v, update, error)}
      />
      {error && !v ? (
        <CardBody>
          <ErrorNote error={error} />
        </CardBody>
      ) : (
        // The area switches show while Warden is off too, so the owner
        // can pick areas before turning it on.
        v && (
          <CardBody>
            <SettingsList>
              {offered.map((a) => (
                <SettingRow key={a} title={areaTitles[a]} description={descriptions[a]}>
                  <Switch aria-label={areaTitles[a]} checked={v[a]} onCheckedChange={(x) => update({ [a]: x })} />
                </SettingRow>
              ))}
              {on && offered.includes("network") && v.network && <NetworkRows />}
              {offered.includes("security") && v.security && offered.includes("containers") && (
                <SettingRow title="Known vulnerabilities" description={scannerText[v.cve] ?? scannerText.off}>
                  <Segmented label="Vulnerability scanner" size="sm" value={v.cve ?? "off"} onChange={(cve) => update({ cve })} options={scanners} />
                </SettingRow>
              )}
              {v.containersOff.length > 0 && (
                <SettingRow
                  title="Containers left alone"
                  description={`${v.containersOff.join(", ")}. Change this on each container's page.`}
                />
              )}
              <SettingRow title="Warden's log" description="What Warden found and left to you shows on Home. Everything it does is in the audit log.">
                <Button asChild size="xs" variant="ghost">
                  <Link to="/system/audit?source=warden">Open audit log</Link>
                </Button>
              </SettingRow>
            </SettingsList>
          </CardBody>
        )
      )}
    </Card>
  );
}

function NetworkRows() {
  const qc = useQueryClient();
  const { data: net } = useWardenNetwork(true);
  const [busy, setBusy] = useState(false);
  const perm = net?.permission;
  const toggle = async (granted: boolean) => {
    setBusy(true);
    try {
      const p = await setNetworkPermission(granted);
      qc.setQueryData<NetworkStatus>(wardenNetworkKey, (old) => old && { ...old, permission: p });
    } catch (e) {
      toast.error(granted ? "Could not allow network fixes" : "Could not withdraw the permission", e);
    } finally {
      setBusy(false);
    }
  };
  const leak = net?.vpn?.checks.filter((c) => c.state === "exposed") ?? [];
  return (
    <>
      {perm?.needed && (
        <SettingRow
          title="Allow Warden to fix the network"
          description="An outage cuts off your approval, so this is asked once: it lets Wargo reconnect the network and restart the network service, and nothing else. Needs admin approval."
        >
          <Switch aria-label="Allow Warden to fix the network" checked={perm.granted} disabled={busy} onCheckedChange={toggle} />
        </SettingRow>
      )}
      {net?.current && (
        <div className="py-3">
          <Notice tone="crit">Network down since {ago(net.current.start)}.</Notice>
        </div>
      )}
      {leak.length > 0 && (
        <div className="py-3">
          <Notice tone="crit">{leak.map((c) => c.container).join(", ")}: traffic leaves through your home address, not the VPN.</Notice>
        </div>
      )}
    </>
  );
}

/** The switch on a container's page: whether Warden looks after it. */
export function ContainerWardenSwitch({ name }: { name: string }) {
  const { data: caps } = useCapabilities();
  const shown = !!caps?.warden?.enabled && caps.warden.areas.includes("containers");
  const { data: v } = useWardenSettings(shown);
  const qc = useQueryClient();
  const [busy, setBusy] = useState(false);
  if (!shown || !v?.containers) return null;
  const on = !v.containersOff.includes(name);
  const change = async (x: boolean) => {
    setBusy(true);
    try {
      qc.setQueryData(wardenSettingsKey, await setContainerWarden(name, x));
    } catch (e) {
      toast.error("Could not save", e);
    } finally {
      setBusy(false);
    }
  };
  return (
    <span className="ml-auto" title="Warden restarts this container when its health check fails or its web page stops answering">
      <Switch label="Warden" checked={on} disabled={busy} onCheckedChange={change} />
    </span>
  );
}
