import clsx from "clsx";
import { Cpu } from "lucide-react";
import { type AgentRef, type Resource, useResource } from "../lib/api";

/** The node agent's FirmwareStatus resource (ADR-0017). */
const statusRef: Resource = { layer: 1, api_version: "node.blueprint.dev/v1alpha1", kind: "FirmwareStatus", namespace: "", name: "firmware", version: "", updated_at: "" };

export interface FirmwareStatusBody {
  state: "available" | "not-available" | "degraded" | string;
  reason?: string;
  message?: string;
  vendor?: string;
  model?: string;
  componentCount?: number;
  bmc?: { model?: string; firmwareVersion?: string };
  link?: { state: string; interface?: string; manager?: string };
}

/** What each reason means, in words, and what to do about it. */
const reasons: Record<string, string> = {
  "no-bmc": "this machine has no BMC",
  "helper-not-installed": "the BMC helper isn't installed on this server",
  disabled: "turned off in the agent's settings",
  "relay-not-implemented": "reaching the BMC through the site relay isn't available yet",
  "no-credentials": "no BMC account has been set up for Blueprint",
  "auth-failed": "the BMC refused Blueprint's account",
  "host-interface-down": "the BMC's private link (Redfish Host Interface) isn't reachable",
  "host-interface-managed-elsewhere": "another network manager looks after the BMC's link and it has no address",
  "host-interface-config-failed": "the BMC's private link couldn't be set up",
  "tls-verify-failed": "the BMC's certificate didn't match the configured one",
  "bmc-error": "the BMC answered with an error; it's tried again next time",
};

/** The firmware layer's status for a node agent, if it reports one. */
export function FirmwareStatusLine({ agent }: { agent: AgentRef }) {
  const q = useResource(agent, statusRef);
  if (!q.data) return null; // agents that don't report firmware yet: nothing to say
  return <FirmwareStatusView status={q.data.body as FirmwareStatusBody} />;
}

export function FirmwareStatusView({ status }: { status: FirmwareStatusBody }) {
  const why = status.reason ? (reasons[status.reason] ?? status.reason) : "";
  let text: string;
  if (status.state === "available") {
    const model = status.bmc?.model ?? "";
    const fw = status.bmc?.firmwareVersion ?? "";
    const bmc = model && fw.startsWith(model) ? fw : fw && `BMC ${fw}`; // iLO puts its name in the version
    text = [[status.vendor, status.model].filter(Boolean).join(" "), bmc, `${status.componentCount ?? 0} firmware components`].filter(Boolean).join(" · ");
  } else if (status.state === "not-available") {
    text = `Firmware not available: ${why}`;
  } else {
    text = `Firmware couldn't be read: ${why}`;
  }
  return (
    <div
      role="status"
      data-state={status.state}
      className={clsx(
        "flex items-start gap-2 rounded-lg px-3 py-2 text-sm ring-1",
        status.state === "available" && "bg-white/[0.03] text-slate-300 ring-white/5",
        status.state === "not-available" && "bg-white/[0.02] text-slate-500 ring-white/5",
        status.state !== "available" && status.state !== "not-available" && "bg-amber-400/10 text-amber-200 ring-amber-400/20",
      )}
    >
      <Cpu className="mt-0.5 h-4 w-4 shrink-0" />
      <div>
        <div>{text}</div>
        {status.state === "degraded" && status.message && <div className="mt-0.5 break-all text-xs opacity-80">{status.message}</div>}
      </div>
    </div>
  );
}
