// SPDX-License-Identifier: AGPL-3.0-only
import type { ReactNode } from "react";
import { Link, useParams } from "react-router";
import { BotMessageSquare, Check, SearchX, ShieldCheck, X } from "lucide-react";
import { ApiError } from "@/lib/api";
import { ago, bytes, datetime } from "@/lib/format";
import { useNow } from "@/lib/hooks";
import { Button } from "@/components/ui/button";
import { Card, CardBody, CardHeader } from "@/components/ui/card";
import { Badge, EmptyState, ErrorNote, Notice, OutputBlock, PageHeader, Skeleton, type Tone } from "@/components/ui/misc";
import type { Approval as AgentApproval } from "@/features/mcp/api";
import { approvalErrorMessage, prettyJSON, timeLeft } from "@/features/mcp/approval";
import { areaTitles, type Area } from "@/features/warden/api";
import { useApproval, useDecide, type AnyApproval, type ApprovalState, type WardenApproval } from "./api";

const stateBadge: Record<ApprovalState, { tone: Tone; label: string }> = {
  pending: { tone: "warn", label: "Waiting" },
  approved: { tone: "ok", label: "Approved" },
  denied: { tone: "neutral", label: "Denied" },
  expired: { tone: "neutral", label: "Expired" },
};


function Part({ title, hint, children }: { title: string; hint?: string; children: ReactNode }) {
  return (
    <div className="flex flex-col gap-1.5">
      <div>
        <h3 className="text-sm font-medium">{title}</h3>
        {hint && <p className="text-xs text-muted">{hint}</p>}
      </div>
      {children}
    </div>
  );
}

/** What came of an approved agent request: the handler's answer, or the job it started. */
function AgentOutcome({ p }: { p: AgentApproval }) {
  const failed = (p.status ?? 0) >= 400;
  const result = prettyJSON(p.result);
  return (
    <div className="flex flex-col gap-3">
      <Notice tone={failed ? "warn" : "ok"} icon={<Check />}>
        {failed ? "Approved, but the action failed." : "Approved. It ran as the agent asked."}
        {p.jobId && (
          <>
            {" "}
            It started a job; follow it on the{" "}
            <Link to="/updates" className="font-medium underline underline-offset-2">
              Updates page
            </Link>
            .
          </>
        )}
      </Notice>
      {result && (
        <Part title="Result">
          <OutputBlock label="Result">{result}</OutputBlock>
        </Part>
      )}
    </div>
  );
}

/** What came of an approved Warden fix. */
function WardenOutcome({ p }: { p: WardenApproval }) {
  return (
    <div className="flex flex-col gap-3">
      <Notice tone={p.failed ? "warn" : "ok"} icon={<Check />}>
        {p.failed ? "Approved, but the fix failed." : "Approved. Warden made the fix."}{" "}
        <Link to="/system/audit?source=warden" className="font-medium underline underline-offset-2">
          See it in the audit log
        </Link>
        .
      </Notice>
      {p.result && (
        <Part title="Result">
          <OutputBlock label="Result">{p.result}</OutputBlock>
        </Part>
      )}
    </div>
  );
}

function AgentDetails({ p, state }: { p: AgentApproval; state: ApprovalState }) {
  const reqBody = prettyJSON(p.body);
  const args = prettyJSON(p.args);
  return (
    <>
      <Part title="Summary" hint="Written when the agent asked; it may include the agent's own words. The request below is what runs.">
        <p className="text-sm [overflow-wrap:anywhere]">{p.summary}</p>
      </Part>
      <Part
        title={state === "pending" ? "Exactly what will run" : "The request"}
        hint={state === "pending" ? "This request runs unchanged, as the agent, if you approve." : undefined}
      >
        <OutputBlock label="Request">{`${p.method} ${p.path}${reqBody ? `\n\n${reqBody}` : ""}`}</OutputBlock>
      </Part>
      {args && (
        <details className="rounded-md border border-border">
          <summary className="cursor-pointer select-none rounded-md px-3 py-2 text-sm font-medium hover:bg-surface-2">The agent's arguments</summary>
          <div className="border-t border-border p-3">
            <OutputBlock label="Arguments">{args}</OutputBlock>
          </div>
        </details>
      )}
    </>
  );
}

function WardenDetails({ p, state }: { p: WardenApproval; state: ApprovalState }) {
  return (
    <>
      <Part title="Why">
        <p className="text-sm [overflow-wrap:anywhere]">{p.reason}</p>
      </Part>
      <Part
        title={state === "pending" ? "Exactly what will run" : "What ran"}
        hint={state === "pending" ? "These steps run with admin rights if you approve. Warden checks again what to act on when they run." : undefined}
      >
        <OutputBlock label="Steps">{p.steps.join("\n")}</OutputBlock>
      </Part>
    </>
  );
}

function decideError(e: unknown, source: "agent" | "warden"): string | null {
  if (e instanceof ApiError) return approvalErrorMessage(e, source);
  return e instanceof Error ? e.message : String(e);
}

/** The approval page an agent's admin request or Warden's fix links to: what will run, then Approve or Deny. */
export default function Approve() {
  const id = useParams().id ?? "";
  const q = useApproval(id);
  const decide = useDecide(id);
  const p: AnyApproval | undefined = q.data;
  const now = useNow(1000, p?.state === "pending");
  const left = p ? timeLeft(p.expires, now) : null;
  // The countdown can reach zero before the server's sweep marks it
  // expired; a request already running does not expire.
  const state: ApprovalState = p ? (p.state === "pending" && !left && !p.running ? "expired" : p.state) : "pending";
  const source = p?.source ?? "agent";
  const err = decide.error ? decideError(decide.error, source) : null;
  const run = (d: "approve" | "deny") => decide.mutate(d, { onError: () => q.refetch() });

  let body: ReactNode;
  if (q.isLoading) {
    body = <Skeleton className="h-80" />;
  } else if (!p) {
    body =
      q.error instanceof ApiError && q.error.status === 404 ? (
        <Card>
          <EmptyState icon={<SearchX />} title="Request not found">
            {approvalErrorMessage(q.error)}
          </EmptyState>
        </Card>
      ) : (
        <ErrorNote error={q.error} />
      );
  } else {
    const running = state === "pending" && !!p.running;
    const badge = running ? { tone: "accent" as Tone, label: "Running" } : stateBadge[state];
    const warden = p.source === "warden";
    body = (
      <Card>
        {warden ? (
          <CardHeader title="Warden" icon={<ShieldCheck />} tint="mint" meta={areaTitles[p.area as Area] ?? p.area} actions={<Badge tone={badge.tone}>{badge.label}</Badge>} />
        ) : (
          <CardHeader title={p.agent.name} icon={<BotMessageSquare />} tint="sky" meta={p.tool} actions={<Badge tone={badge.tone}>{badge.label}</Badge>} />
        )}
        <CardBody className="flex flex-col gap-5">
          <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1.5 text-sm">
            {warden ? (
              <>
                <dt className="text-muted">Fix</dt>
                <dd className="min-w-0 [overflow-wrap:anywhere]">{p.summary}</dd>
                {p.frees ? (
                  <>
                    <dt className="text-muted">Frees about</dt>
                    <dd className="num">{bytes(p.frees)}</dd>
                  </>
                ) : null}
              </>
            ) : (
              <>
                <dt className="text-muted">Agent</dt>
                <dd className="min-w-0 [overflow-wrap:anywhere]">{p.agent.name}</dd>
                <dt className="text-muted">Tool</dt>
                <dd className="num min-w-0 [overflow-wrap:anywhere]">{p.tool}</dd>
              </>
            )}
            <dt className="text-muted">Asked</dt>
            <dd title={datetime(p.created)}>{ago(p.created)}</dd>
            {state === "pending" && (
              <>
                <dt className="text-muted">Time left</dt>
                <dd className="num" aria-live="off">
                  {left}
                </dd>
              </>
            )}
          </dl>
          {warden ? <WardenDetails p={p} state={state} /> : <AgentDetails p={p} state={state} />}
          {err && <ErrorNote error={err} />}
          {state === "approved" && (warden ? <WardenOutcome p={p} /> : <AgentOutcome p={p} />)}
          {state === "denied" && <Notice tone="neutral" icon={<X />}>Denied. Nothing ran.</Notice>}
          {state === "expired" && (
            <Notice tone="neutral">
              {warden
                ? "This request expired before it was decided, so nothing ran. Warden asks again if the fix is still needed."
                : "This request expired before it was decided, so nothing ran. The agent can ask again."}
            </Notice>
          )}
          {running && <Notice>Approved and running now. This page updates when it finishes.</Notice>}
          {state === "pending" && (
            <div className="flex flex-wrap justify-end gap-2">
              <Button
                variant="outline-danger"
                icon={<X />}
                loading={decide.isPending && decide.variables === "deny"}
                disabled={decide.isPending || running}
                onClick={() => run("deny")}
              >
                Deny
              </Button>
              <Button
                variant="primary"
                icon={<Check />}
                loading={decide.isPending && decide.variables === "approve"}
                disabled={decide.isPending || running}
                onClick={() => run("approve")}
              >
                Approve
              </Button>
            </div>
          )}
        </CardBody>
      </Card>
    );
  }

  return (
    <div className="mx-auto w-full max-w-2xl min-w-0">
      <PageHeader title={p?.source === "warden" ? "Warden request" : "Agent request"} parent={{ label: "Settings", to: "/settings/general" }} />
      {body}
    </div>
  );
}
