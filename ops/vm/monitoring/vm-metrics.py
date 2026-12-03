#!/usr/bin/env python3
"""Lightweight GCP Cloud Monitoring metrics pusher for the Gitslice production VM.

Designed to stay well within GCP Cloud Monitoring's free tier (150 MiB/month
chargeable metrics) and consume 0 MiB idle RAM by running as a periodic
systemd oneshot timer (every 2 minutes):

  - Fixed set of 20 zero-cardinality time series (~5-10 MiB/month total)
  - Zero external Python dependencies (stdlib + /usr/bin/openssl only)
  - Uses a scoped service account with ONLY roles/monitoring.metricWriter

Usage:
  /opt/gitslice/bin/vm-metrics.py [--dry-run]
"""

from __future__ import annotations

import base64
import datetime as dt
import json
import os
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from typing import Any

SA_KEY_PATH = os.environ.get("GOOGLE_APPLICATION_CREDENTIALS", "/etc/gitslice/gcp-monitoring-sa.json")
NODE_ID = os.environ.get("GITSLICE_MONITOR_NODE_ID", "prod-vm")
NAMESPACE = os.environ.get("GITSLICE_MONITOR_NAMESPACE", "gitslice")
LOCATION = os.environ.get("GITSLICE_MONITOR_LOCATION", "global")
READYZ_URL = os.environ.get("GITSLICE_READYZ_URL", "http://127.0.0.1:8080/readyz")
ACTIVE_SLOT_PATH = os.environ.get("GITSLICE_ACTIVE_SLOT_FILE", "/etc/gitslice/active-slot")
PG_DB = os.environ.get("GITSLICE_PG_DATABASE", "gitslice")
GIT_CACHE_DIR = os.environ.get("GITSLICE_GIT_CACHE_ROOT", "/var/lib/gitslice/git-cache")
DEPLOY_CACHE_DIR = os.environ.get("GITSLICE_DEPLOY_CACHE_DIR", "/var/lib/gitslice-deployer/.cache")
TOKEN_CACHE_PATH = os.environ.get("GITSLICE_MONITOR_TOKEN_CACHE", "/run/gitslice-monitor/token.json")

SERVICES = (
    "gitslice-server",
    "postgresql",
    "nginx",
    "cloudflared",
    "gitslice-automation-runner",
)

METRIC_PREFIX = "custom.googleapis.com/gitslice/vm/"


def b64url(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode("ascii")


def sign_rs256(signing_input: bytes, private_key_pem: str) -> bytes:
    """Sign JWT input with RS256 using /usr/bin/openssl (no external Python deps)."""
    with tempfile.NamedTemporaryFile("w", prefix="gsmon-", suffix=".pem", delete=False) as kf:
        os.chmod(kf.name, 0o600)
        kf.write(private_key_pem)
        key_path = kf.name
    try:
        proc = subprocess.run(
            ["openssl", "dgst", "-sha256", "-sign", key_path],
            input=signing_input,
            capture_output=True,
            check=True,
        )
        return proc.stdout
    finally:
        try:
            os.unlink(key_path)
        except OSError:
            pass


def get_access_token(sa: dict[str, Any]) -> str:
    now = int(time.time())
    try:
        with open(TOKEN_CACHE_PATH, "r", encoding="utf-8") as f:
            cached = json.load(f)
        if cached.get("client_email") == sa["client_email"] and int(cached.get("expires_at", 0)) > now + 120:
            return str(cached["access_token"])
    except (OSError, ValueError, KeyError):
        pass

    token_uri = sa.get("token_uri", "https://oauth2.googleapis.com/token")
    header = b64url(json.dumps({"alg": "RS256", "typ": "JWT"}, separators=(",", ":")).encode())
    claims = b64url(
        json.dumps(
            {
                "iss": sa["client_email"],
                "scope": "https://www.googleapis.com/auth/monitoring.write",
                "aud": token_uri,
                "iat": now,
                "exp": now + 3600,
            },
            separators=(",", ":"),
        ).encode()
    )
    signing_input = f"{header}.{claims}".encode("ascii")
    sig = b64url(sign_rs256(signing_input, sa["private_key"]))
    assertion = f"{header}.{claims}.{sig}"

    body = urllib.parse.urlencode(
        {
            "grant_type": "urn:ietf:params:oauth:grant-type:jwt-bearer",
            "assertion": assertion,
        }
    ).encode("ascii")
    req = urllib.request.Request(
        token_uri,
        data=body,
        headers={"Content-Type": "application/x-www-form-urlencoded"},
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=15) as resp:
        tok = json.loads(resp.read().decode("utf-8"))

    access_token = str(tok["access_token"])
    expires_in = int(tok.get("expires_in", 3600))
    try:
        os.makedirs(os.path.dirname(TOKEN_CACHE_PATH), mode=0o700, exist_ok=True)
        tmp = TOKEN_CACHE_PATH + ".tmp"
        with open(tmp, "w", encoding="utf-8") as f:
            os.chmod(tmp, 0o600)
            json.dump(
                {
                    "client_email": sa["client_email"],
                    "access_token": access_token,
                    "expires_at": now + expires_in,
                },
                f,
            )
        os.replace(tmp, TOKEN_CACHE_PATH)
    except OSError:
        pass
    return access_token


def read_cpu_utilization() -> float:
    def snap() -> tuple[int, int]:
        with open("/proc/stat", "r", encoding="utf-8") as f:
            parts = [int(x) for x in f.readline().split()[1:]]
        idle = parts[3] + (parts[4] if len(parts) > 4 else 0)
        return idle, sum(parts)

    idle1, total1 = snap()
    time.sleep(1.0)
    idle2, total2 = snap()
    dt_total = max(total2 - total1, 1)
    dt_idle = max(idle2 - idle1, 0)
    return round(100.0 * (1.0 - dt_idle / dt_total), 2)


def read_memory() -> tuple[float, float, float]:
    info: dict[str, int] = {}
    with open("/proc/meminfo", "r", encoding="utf-8") as f:
        for line in f:
            parts = line.split()
            if len(parts) >= 2:
                info[parts[0].rstrip(":")] = int(parts[1])
    mem_total = max(info.get("MemTotal", 1), 1)
    mem_avail = info.get("MemAvailable", info.get("MemFree", 0))
    mem_used_pct = round(100.0 * (mem_total - mem_avail) / mem_total, 2)
    mem_avail_mib = round(mem_avail / 1024.0, 2)
    swap_total = info.get("SwapTotal", 0)
    swap_free = info.get("SwapFree", 0)
    swap_used_pct = round(100.0 * (swap_total - swap_free) / swap_total, 2) if swap_total > 0 else 0.0
    return mem_used_pct, mem_avail_mib, swap_used_pct


def read_disk_root() -> tuple[float, float]:
    usage = shutil.disk_usage("/")
    used_pct = round(100.0 * usage.used / max(usage.total, 1), 2)
    avail_gib = round(usage.free / (1024.0 ** 3), 2)
    return used_pct, avail_gib


def dir_size_gib(path: str) -> float:
    if not os.path.isdir(path):
        return 0.0
    try:
        out = subprocess.check_output(["du", "-sb", path], text=True, timeout=15)
        nbytes = int(out.split()[0])
        return round(nbytes / (1024.0 ** 3), 3)
    except (subprocess.SubprocessError, ValueError, IndexError):
        return 0.0


def service_is_active(unit: str) -> int:
    target = unit
    if unit == "gitslice-server":
        try:
            with open(ACTIVE_SLOT_PATH, "r", encoding="utf-8") as f:
                slot = f.read().strip()
            if slot in ("8081", "8082"):
                target = f"gitslice-server@{slot}.service"
        except OSError:
            pass
    proc = subprocess.run(["systemctl", "is-active", "--quiet", target], check=False)
    return 1 if proc.returncode == 0 else 0


def check_readyz() -> int:
    try:
        with urllib.request.urlopen(READYZ_URL, timeout=5) as resp:
            return 1 if resp.status == 200 else 0
    except Exception:
        return 0


def read_postgres_stats() -> tuple[int, float]:
    sql = (
        f"SELECT count(*), round(pg_database_size('{PG_DB}') / 1048576.0, 2) "
        f"FROM pg_stat_activity WHERE datname = '{PG_DB}';"
    )
    try:
        out = subprocess.check_output(
            ["runuser", "-u", "postgres", "--", "psql", "-d", PG_DB, "-tAc", sql],
            text=True,
            stderr=subprocess.DEVNULL,
            timeout=10,
        ).strip()
        conns_s, size_s = out.split("|")
        return int(conns_s), float(size_s)
    except Exception:
        return -1, 0.0


def read_backup_status() -> tuple[int, float]:
    try:
        out = subprocess.check_output(
            [
                "systemctl",
                "show",
                "gitslice-db-backup.service",
                "--timestamp=unix",
                "-p",
                "Result",
                "-p",
                "ExecMainStatus",
                "-p",
                "ExecMainExitTimestamp",
            ],
            text=True,
            timeout=5,
        )
        props: dict[str, str] = {}
        for line in out.splitlines():
            if "=" in line:
                k, v = line.split("=", 1)
                props[k.strip()] = v.strip()
        ok = 1 if props.get("Result") == "success" and props.get("ExecMainStatus") == "0" else 0
        ts_raw = props.get("ExecMainExitTimestamp", "").lstrip("@").strip()
        if ts_raw and ts_raw.isdigit() and int(ts_raw) > 0:
            age_hours = round(max(time.time() - int(ts_raw), 0.0) / 3600.0, 2)
        else:
            age_hours = 999.0
        return ok, age_hours
    except Exception:
        return 0, 999.0


def read_recent_oom_kills() -> int:
    try:
        out = subprocess.check_output(
            [
                "journalctl",
                "-k",
                "--since",
                "5 minutes ago",
                "--no-pager",
                "-q",
                "-g",
                "Out of memory: Killed process|oom-kill:constraint=",
            ],
            text=True,
            stderr=subprocess.DEVNULL,
            timeout=5,
        )
        return sum(1 for line in out.splitlines() if line.strip())
    except subprocess.CalledProcessError:
        return 0
    except Exception:
        return 0


def build_series(project_id: str) -> list[dict[str, Any]]:
    cpu_pct = read_cpu_utilization()
    load_1m = round(os.getloadavg()[0], 2)
    mem_used_pct, mem_avail_mib, swap_used_pct = read_memory()
    disk_used_pct, disk_avail_gib = read_disk_root()
    git_cache = dir_size_gib(GIT_CACHE_DIR)
    deploy_cache = dir_size_gib(DEPLOY_CACHE_DIR)
    readyz = check_readyz()
    pg_conns, pg_size_mib = read_postgres_stats()
    backup_ok, backup_age_h = read_backup_status()
    oom_kills = read_recent_oom_kills()

    now_iso = dt.datetime.now(dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    resource = {
        "type": "generic_node",
        "labels": {
            "project_id": project_id,
            "location": LOCATION,
            "namespace": NAMESPACE,
            "node_id": NODE_ID,
        },
    }

    def point(name: str, val: float | int, labels: dict[str, str] | None = None) -> dict[str, Any]:
        is_int = isinstance(val, int) and not isinstance(val, bool)
        value_obj = {"int64Value": str(val)} if is_int else {"doubleValue": float(val)}
        metric: dict[str, Any] = {"type": METRIC_PREFIX + name}
        if labels:
            metric["labels"] = labels
        return {
            "metric": metric,
            "resource": resource,
            "metricKind": "GAUGE",
            "valueType": "INT64" if is_int else "DOUBLE",
            "points": [{"interval": {"endTime": now_iso}, "value": value_obj}],
        }

    series = [
        point("cpu_utilization", cpu_pct),
        point("load_avg_1m", load_1m),
        point("memory_used_percent", mem_used_pct),
        point("memory_available_mib", mem_avail_mib),
        point("swap_used_percent", swap_used_pct),
        point("disk_used_percent", disk_used_pct),
        point("disk_available_gib", disk_avail_gib),
        point("git_cache_gib", git_cache),
        point("deploy_cache_gib", deploy_cache),
        point("readyz_up", readyz),
        point("pg_connections", pg_conns),
        point("pg_db_size_mib", pg_size_mib),
        point("backup_ok", backup_ok),
        point("backup_age_hours", backup_age_h),
        point("oom_kills_recent", oom_kills),
    ]
    for svc in SERVICES:
        series.append(point("service_up", service_is_active(svc), {"service": svc}))
    return series


def main() -> int:
    dry_run = "--dry-run" in sys.argv[1:]
    if dry_run and not os.path.exists(SA_KEY_PATH):
        project_id = os.environ.get("GCP_PROJECT_ID", "unified-surfer-486904-i6")
        series = build_series(project_id)
        print(json.dumps({"node": socket.gethostname(), "count": len(series), "timeSeries": series}, indent=2))
        return 0

    with open(SA_KEY_PATH, "r", encoding="utf-8") as f:
        sa = json.load(f)
    project_id = os.environ.get("GCP_PROJECT_ID") or sa["project_id"]
    series = build_series(project_id)

    if dry_run:
        print(json.dumps({"project": project_id, "count": len(series), "timeSeries": series}, indent=2))
        return 0

    token = get_access_token(sa)
    url = f"https://monitoring.googleapis.com/v3/projects/{project_id}/timeSeries"
    payload = json.dumps({"timeSeries": series}).encode("utf-8")
    req = urllib.request.Request(
        url,
        data=payload,
        headers={
            "Authorization": f"Bearer {token}",
            "Content-Type": "application/json",
        },
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=20) as resp:
            if resp.status not in (200, 204):
                print(f"unexpected HTTP {resp.status}", file=sys.stderr)
                return 1
    except urllib.error.HTTPError as e:
        err_body = e.read().decode("utf-8", errors="replace")
        print(f"Cloud Monitoring API HTTP {e.code}: {err_body}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
