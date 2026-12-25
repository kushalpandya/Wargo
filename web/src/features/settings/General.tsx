// SPDX-License-Identifier: AGPL-3.0-only
import { AgentsCard, PendingCard } from "./AgentsCard";
import { NotificationsCard } from "./NotificationsCard";
import { SettingsStack } from "./shared";

export default function General() {
  return (
    <SettingsStack>
      <AgentsCard />
      <PendingCard />
      <NotificationsCard />
    </SettingsStack>
  );
}
