import type { AgentDaemon } from "../api/types";

export interface RunnerSpecChip {
  key: string;
  label: string;
  title?: string;
}

// The name a daemon is shown by: what it was renamed to, else the name it
// registered with (gs runner start --name), else its id.
export function daemonName(daemon: AgentDaemon | undefined, fallback = ""): string {
  return daemon?.displayName || daemon?.name || daemon?.id || fallback;
}

export function formatDaemonVersion(version?: string | null): string {
  const trimmed = version?.trim() ?? "";
  if (!trimmed) {
    return "";
  }
  if (/^dev$/i.test(trimmed)) {
    return "dev";
  }
  return `v${trimmed.replace(/^v/i, "")}`;
}

export function shortDaemonId(id?: string | null): string {
  const trimmed = id?.trim() ?? "";
  if (trimmed.length <= 18) {
    return trimmed;
  }
  return `${trimmed.slice(0, 10)}…${trimmed.slice(-4)}`;
}

export function isPoolEligibleDaemon(daemon: AgentDaemon | undefined): boolean {
  return daemon?.runtime?.toLowerCase() !== "runner";
}

export function sortDaemonsOnlineFirst(daemons: AgentDaemon[]): AgentDaemon[] {
  return [...daemons].sort((a, b) => {
    const aOnline = a.status === "online" ? 1 : 0;
    const bOnline = b.status === "online" ? 1 : 0;
    if (aOnline !== bOnline) {
      return bOnline - aOnline;
    }
    const aSeen = a.lastSeenAt ? Date.parse(a.lastSeenAt) : 0;
    const bSeen = b.lastSeenAt ? Date.parse(b.lastSeenAt) : 0;
    if (aSeen !== bSeen) {
      return bSeen - aSeen;
    }
    return daemonName(a).localeCompare(daemonName(b));
  });
}

export function formatByteSize(raw: number | string | bigint | undefined | null): string {
  if (raw === undefined || raw === null || raw === "") {
    return "";
  }
  const bytes = typeof raw === "bigint" ? Number(raw) : Number(raw);
  if (!Number.isFinite(bytes) || bytes <= 0) {
    return "";
  }
  const kib = 1024;
  const mib = kib * 1024;
  const gib = mib * 1024;
  const tib = gib * 1024;
  const fmt = (value: number, unit: string) =>
    value >= 10 || Math.abs(value - Math.round(value)) < 0.05
      ? `${Math.round(value)} ${unit}`
      : `${value.toFixed(1)} ${unit}`;
  if (bytes >= tib) return fmt(bytes / tib, "TiB");
  if (bytes >= gib) return fmt(bytes / gib, "GiB");
  if (bytes >= mib) return fmt(bytes / mib, "MiB");
  if (bytes >= kib) return fmt(bytes / kib, "KiB");
  return `${Math.round(bytes)} B`;
}

export function runnerSpecChips(
  metadata: AgentDaemon["metadata"] | undefined,
  options?: { compact?: boolean }
): RunnerSpecChip[] {
  if (!metadata) {
    return [];
  }
  const compact = Boolean(options?.compact);
  const chips: RunnerSpecChip[] = [];

  const osLabel = metadata.osVersion?.trim() || metadata.os?.trim() || "";
  const arch = metadata.arch?.trim() || "";
  const platform = [
    osLabel,
    arch && !osLabel.toLowerCase().includes(arch.toLowerCase()) ? arch : ""
  ]
    .filter(Boolean)
    .join(" · ");
  if (platform) {
    chips.push({ key: "platform", label: platform });
  }

  const cores = Number(metadata.cpuCores ?? 0);
  const ram = formatByteSize(metadata.memoryBytes);
  const hw = [cores > 0 ? `${cores} CPU` : "", ram].filter(Boolean).join(" · ");
  if (hw) {
    chips.push({
      key: "hardware",
      label: hw,
      title: metadata.cpuModel?.trim() || undefined
    });
  }

  if (!compact) {
    const disk = formatByteSize(metadata.diskFreeBytes);
    if (disk) {
      chips.push({ key: "disk", label: `${disk} free` });
    }
  }

  const runtimes = (metadata.containerRuntimes ?? []).filter(Boolean);
  if (runtimes.length > 0) {
    chips.push({
      key: "runtime",
      label: runtimes.map((rt) => rt.charAt(0).toUpperCase() + rt.slice(1)).join(", ")
    });
  } else if (metadata.allowHostExec) {
    chips.push({ key: "runtime", label: "Host exec" });
  }

  if (!compact && Number(metadata.checkConcurrency ?? 0) > 1) {
    chips.push({ key: "concurrency", label: `${metadata.checkConcurrency} parallel` });
  }

  return chips;
}

export function formatRunnerSpec(
  metadata: AgentDaemon["metadata"] | undefined,
  options?: { compact?: boolean }
): string {
  return runnerSpecChips(metadata, options)
    .map((chip) => chip.label)
    .join(" · ");
}

export function runnerLabels(daemon: AgentDaemon | undefined): string[] {
  if (!daemon) {
    return [];
  }
  const osTag = daemon.metadata?.os?.trim().toLowerCase() ?? "";
  const archTag = daemon.metadata?.arch?.trim().toLowerCase() ?? "";
  const seen = new Set<string>();
  const out: string[] = [];
  const push = (raw: string | undefined) => {
    const v = raw?.trim().toLowerCase() ?? "";
    if (!v || seen.has(v)) {
      return;
    }
    seen.add(v);
    out.push(v);
  };
  for (const label of daemon.labels ?? []) {
    push(label);
  }
  for (const label of daemon.metadata?.labels ?? []) {
    const norm = label.trim().toLowerCase();
    if (!norm || norm === osTag || norm === archTag) {
      continue;
    }
    push(norm);
  }
  return out;
}

export function runnerGroups(daemon: AgentDaemon | undefined): string[] {
  return (daemon?.groups ?? []).filter(Boolean);
}

export function isStandaloneJobRunner(daemon: AgentDaemon | undefined): boolean {
  return daemon?.runtime?.toLowerCase() === "runner";
}

export function isInAnyPool(daemon: AgentDaemon | undefined): boolean {
  return (daemon?.ciAccounts?.length ?? 0) > 0 || (daemon?.ciSlices?.length ?? 0) > 0;
}
