// SPDX-License-Identifier: AGPL-3.0-only
// The shared approval API (internal/approvals): agents' admin requests and
// Warden's fixes that need admin rights, on one page.
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import type { Approval as AgentApproval, ApprovalState } from "@/features/mcp/api";

export type { ApprovalState };

/** A fix Warden wants to make that needs admin rights (internal/warden Request). */
export interface WardenApproval {
  id: string;
  source: "warden";
  /** What Warden wants to do, in plain words. */
  summary: string;
  created: string;
  expires: string;
  state: ApprovalState;
  /** The Warden area: "containers", "processes", "disk" or "network". */
  area: string;
  /** The audit action it is recorded under, e.g. "warden.disk.packages". */
  action: string;
  target: string;
  /** Why Warden wants it: what it found. */
  reason: string;
  /** Exactly what runs on approval, one step per line. */
  steps: string[];
  /** Bytes it expects to free, for cleanups. */
  frees?: number;
  /** What came of it once approved. */
  result?: string;
  failed?: boolean;
  /** Set while the approved fix is running (state is still pending). */
  running?: boolean;
}

export type AnyApproval = (AgentApproval & { source: "agent" }) | WardenApproval;

/** One request as the list shows it, whatever its source. */
export interface ApprovalItem {
  id: string;
  source: "agent" | "warden";
  /** Who asks: the agent's name, or "Warden". */
  who: string;
  summary: string;
  created: string;
  expires: string;
  state: ApprovalState;
}

export const approvalsKey = ["approvals"] as const;

export function useAllApprovals(enabled = true) {
  return useQuery({ queryKey: approvalsKey, queryFn: () => api.get<ApprovalItem[]>("/api/approvals"), refetchInterval: 10_000, enabled });
}

export function useApproval(id: string) {
  return useQuery({
    queryKey: [...approvalsKey, id],
    queryFn: () => api.get<AnyApproval>(`/api/approvals/${encodeURIComponent(id)}`),
    retry: false,
    // Another tab or device may decide it; look again while it waits.
    refetchInterval: (q) => (q.state.data?.state === "pending" ? 5_000 : false),
  });
}

/** Approve or deny request id; the answer is the request as it now is. */
export function useDecide(id: string) {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (decision: "approve" | "deny") => api.post<AnyApproval>(`/api/approvals/${encodeURIComponent(id)}/${decision}`),
    onSuccess: (p) => qc.setQueryData([...approvalsKey, id], p),
    onSettled: () => qc.invalidateQueries({ queryKey: approvalsKey }),
  });
}
