import type { AgentDaemon } from "../api/types";

// The name a daemon is shown by: what it was renamed to, else the name it
// registered with (gs agent start --name), else its id.
export function daemonName(daemon: AgentDaemon | undefined, fallback = ""): string {
  return daemon?.displayName || daemon?.name || daemon?.id || fallback;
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

export function formatRunnerSpec(
  metadata: AgentDaemon["metadata"] | undefined,
  options?: { compact?: boolean }
): string {
  if (!metadata) {
    return "";
  }
  const compact = Boolean(options?.compact);
  const parts: string[] = [];
  const osLabel = metadata.osVersion?.trim() || metadata.os?.trim() || "";
  if (osLabel) {
    parts.push(osLabel);
  }
  const arch = metadata.arch?.trim() || "";
  if (arch && !osLabel.toLowerCase().includes(arch.toLowerCase())) {
    parts.push(arch);
  }
  const cores = Number(metadata.cpuCores ?? 0);
  const ram = formatByteSize(metadata.memoryBytes);
  if (compact) {
    const hw = [cores > 0 ? `${cores}c` : "", ram].filter(Boolean).join(" / ");
    if (hw) {
      parts.push(hw);
    }
  } else {
    if (cores > 0) {
      parts.push(`${cores} CPU`);
    }
    if (ram) {
      parts.push(`${ram} RAM`);
    }
    const disk = formatByteSize(metadata.diskFreeBytes);
    if (disk) {
      parts.push(`${disk} free`);
    }
  }
  const runtimes = (metadata.containerRuntimes ?? []).filter(Boolean);
  if (runtimes.length > 0) {
    parts.push(runtimes.join(", "));
  } else if (metadata.allowHostExec) {
    parts.push("host exec");
  }
  if (!compact && Number(metadata.checkConcurrency ?? 0) > 0) {
    parts.push(`concurrency ${metadata.checkConcurrency}`);
  }
  return parts.join(" · ");
}

export function runnerLabels(daemon: AgentDaemon | undefined): string[] {
  return (daemon?.metadata?.labels ?? []).filter(Boolean);
}
