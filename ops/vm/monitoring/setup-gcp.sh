#!/usr/bin/env bash
# Idempotent GCP Cloud Monitoring setup for the Gitslice production VM.
# Stays strictly inside GCP Cloud Monitoring's free tier:
#   - 2 Uptime Checks: ~311k executions/month (free tier: 1,000,000/month)
#   - 20 curated custom VM metrics every 2 min: ~5-10 MiB/month (free tier: 150 MiB/month)
#   - Alerting policies + Dashboard + Notification channel: free
#   - Zero Cloud Logging ingestion from the VM
#
# Usage:
#   ./ops/vm/monitoring/setup-gcp.sh [--install-sa-key]
#
# Env overrides:
#   GCP_PROJECT=unified-surfer-486904-i6
#   ALERT_EMAIL=nicholas.zhaoyu@gmail.com
#   SA_KEY_OUT=/etc/gitslice/gcp-monitoring-sa.json
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT="${GCP_PROJECT:-unified-surfer-486904-i6}"
ALERT_EMAIL="${ALERT_EMAIL:-nicholas.zhaoyu@gmail.com}"
SA_NAME="gitslice-vm-monitor"
SA_EMAIL="${SA_NAME}@${PROJECT}.iam.gserviceaccount.com"
SA_KEY_OUT="${SA_KEY_OUT:-/etc/gitslice/gcp-monitoring-sa.json}"
INSTALL_SA_KEY=0
for arg in "$@"; do
  case "$arg" in
    --install-sa-key) INSTALL_SA_KEY=1 ;;
    *) echo "unknown arg: $arg" >&2; exit 2 ;;
  esac
done

step() { printf '\n==> %s\n' "$*"; }

step "Enabling Cloud Monitoring API on $PROJECT"
gcloud services enable monitoring.googleapis.com --project="$PROJECT" --quiet

step "Ensuring scoped service account $SA_EMAIL (roles/monitoring.metricWriter only)"
if ! gcloud iam service-accounts describe "$SA_EMAIL" --project="$PROJECT" >/dev/null 2>&1; then
  gcloud iam service-accounts create "$SA_NAME" \
    --project="$PROJECT" \
    --display-name="Gitslice Production VM Metrics Writer"
fi
gcloud projects add-iam-policy-binding "$PROJECT" \
  --member="serviceAccount:${SA_EMAIL}" \
  --role="roles/monitoring.metricWriter" \
  --condition=None \
  --quiet >/dev/null

if [ "$INSTALL_SA_KEY" = "1" ]; then
  if [ -s "$SA_KEY_OUT" ]; then
    echo "Service account key already exists at $SA_KEY_OUT (leaving untouched)."
  else
    step "Creating service account key at $SA_KEY_OUT (0600 root:root)"
    install -d -o root -g root -m 0750 "$(dirname "$SA_KEY_OUT")"
    gcloud iam service-accounts keys create "$SA_KEY_OUT" \
      --iam-account="$SA_EMAIL" \
      --project="$PROJECT"
    chown root:root "$SA_KEY_OUT"
    chmod 0600 "$SA_KEY_OUT"
  fi
fi

step "Ensuring email notification channel for $ALERT_EMAIL"
CHANNEL_NAME="$(
  gcloud beta monitoring channels list \
    --project="$PROJECT" \
    --filter="type=\"email\" AND labels.email_address=\"${ALERT_EMAIL}\"" \
    --format="value(name)" | head -n1
)"
if [ -z "$CHANNEL_NAME" ]; then
  CHANNEL_NAME="$(
    gcloud beta monitoring channels create \
      --project="$PROJECT" \
      --display-name="Gitslice Ops Email (${ALERT_EMAIL})" \
      --type=email \
      --channel-labels="email_address=${ALERT_EMAIL}" \
      --format="value(name)"
  )"
fi
echo "Notification channel: $CHANNEL_NAME"

ensure_uptime_check() {
  local display="$1" host="$2" path="$3" period="$4"
  local existing
  existing="$(
    gcloud monitoring uptime list-configs \
      --project="$PROJECT" \
      --filter="displayName=\"${display}\"" \
      --format="value(name)" | head -n1
  )"
  if [ -n "$existing" ]; then
    echo "Uptime check exists: $display ($existing)" >&2
    printf '%s\n' "${existing##*/}"
    return 0
  fi
  local created
  created="$(
    gcloud monitoring uptime create "$display" \
      --project="$PROJECT" \
      --resource-type=uptime-url \
      --resource-labels="host=${host},project_id=${PROJECT}" \
      --protocol=https \
      --path="$path" \
      --period="$period" \
      --timeout=10 \
      --status-classes=2xx \
      --format="value(name)"
  )"
  echo "Created uptime check: $display ($created)" >&2
  printf '%s\n' "${created##*/}"
}

step "Ensuring free-tier HTTPS uptime checks"
API_CHECK_ID="$(ensure_uptime_check "Gitslice API readyz" "api.gitslice.io" "/readyz" "1")"
WEB_CHECK_ID="$(ensure_uptime_check "Gitslice Web home" "gitslice.io" "/" "5")"
echo "API check_id=$API_CHECK_ID, Web check_id=$WEB_CHECK_ID"

upsert_policy() {
  local display="$1" json_file="$2"
  local existing
  existing="$(
    gcloud monitoring policies list \
      --project="$PROJECT" \
      --filter="displayName=\"${display}\"" \
      --format="value(name)" | head -n1
  )"
  if [ -n "$existing" ]; then
    gcloud monitoring policies update "$existing" \
      --project="$PROJECT" \
      --policy-from-file="$json_file" \
      --quiet >/dev/null
    echo "Updated policy: $display"
  else
    gcloud monitoring policies create \
      --project="$PROJECT" \
      --policy-from-file="$json_file" \
      --quiet >/dev/null
    echo "Created policy: $display"
  fi
}

if [ -r "$SA_KEY_OUT" ] && [ -x "$SCRIPT_DIR/vm-metrics.py" ]; then
  step "Pushing an initial metrics batch so custom metric descriptors exist"
  GOOGLE_APPLICATION_CREDENTIALS="$SA_KEY_OUT" "$SCRIPT_DIR/vm-metrics.py"
  sleep 5
fi

step "Creating/updating Cloud Monitoring alert policies"
TMPDIR_POL="$(mktemp -d)"
trap 'rm -rf "$TMPDIR_POL"' EXIT

python3 - "$TMPDIR_POL" "$CHANNEL_NAME" "$API_CHECK_ID" "$WEB_CHECK_ID" <<'PY'
import json, os, sys

outdir, channel, api_check_id, web_check_id = sys.argv[1:5]

def threshold_policy(name, doc, filter_str, comparison, threshold, duration, alignment="120s", aligner="ALIGN_MEAN", reducer=None, group_by=None, trigger_count=1):
    agg = {"alignmentPeriod": alignment, "perSeriesAligner": aligner}
    if reducer:
        agg["crossSeriesReducer"] = reducer
    if group_by:
        agg["groupByFields"] = group_by
    return {
        "displayName": name,
        "documentation": {"content": doc, "mimeType": "text/markdown"},
        "combiner": "OR",
        "enabled": True,
        "notificationChannels": [channel],
        "alertStrategy": {"autoClose": "1800s"},
        "conditions": [
            {
                "displayName": name,
                "conditionThreshold": {
                    "filter": filter_str,
                    "aggregations": [agg],
                    "comparison": comparison,
                    "thresholdValue": threshold,
                    "duration": duration,
                    "trigger": {"count": trigger_count},
                },
            }
        ],
    }

policies = [
    (
        "01-api-down.json",
        threshold_policy(
            "[Gitslice] API Down (api.gitslice.io/readyz)",
            "Global uptime probes to `https://api.gitslice.io/readyz` are failing from multiple regions. Check `gitslice-server`, `nginx`, `cloudflared`, and VM health.",
            f'metric.type="monitoring.googleapis.com/uptime_check/check_passed" resource.type="uptime_url" metric.label."check_id"="{api_check_id}"',
            "COMPARISON_GT",
            1,
            "120s",
            alignment="60s",
            aligner="ALIGN_NEXT_OLDER",
            reducer="REDUCE_COUNT_FALSE",
            group_by=["resource.label.host"],
        ),
    ),
    (
        "02-web-down.json",
        threshold_policy(
            "[Gitslice] Web Down (gitslice.io)",
            "Global uptime probes to `https://gitslice.io/` are failing from multiple regions. Check the Cloudflare Worker `gitslice-web-production` and DNS.",
            f'metric.type="monitoring.googleapis.com/uptime_check/check_passed" resource.type="uptime_url" metric.label."check_id"="{web_check_id}"',
            "COMPARISON_GT",
            1,
            "300s",
            alignment="300s",
            aligner="ALIGN_NEXT_OLDER",
            reducer="REDUCE_COUNT_FALSE",
            group_by=["resource.label.host"],
        ),
    ),
    (
        "03-vm-heartbeat-missing.json",
        {
            "displayName": "[Gitslice] VM Metrics Heartbeat Missing",
            "documentation": {
                "content": "No metrics received from `gitslice-vm-metrics.timer` for 10 minutes. The VM may be down, unreachable, or `gitslice-vm-metrics.timer` stopped.",
                "mimeType": "text/markdown",
            },
            "combiner": "OR",
            "enabled": True,
            "notificationChannels": [channel],
            "alertStrategy": {"autoClose": "1800s"},
            "conditions": [
                {
                    "displayName": "VM readyz_up metric absent for 10m",
                    "conditionAbsent": {
                        "filter": 'metric.type="custom.googleapis.com/gitslice/vm/readyz_up" resource.type="generic_node"',
                        "duration": "600s",
                        "aggregations": [{"alignmentPeriod": "120s", "perSeriesAligner": "ALIGN_MEAN"}],
                        "trigger": {"count": 1},
                    },
                }
            ],
        },
    ),
    (
        "04-service-down.json",
        {
            "displayName": "[Gitslice] Critical VM Service Down",
            "documentation": {
                "content": "One or more critical systemd services (`gitslice-server`, `postgresql`, `nginx`, `cloudflared`, `gitslice-automation-runner`) or `/readyz` reported down on the production VM.",
                "mimeType": "text/markdown",
            },
            "combiner": "OR",
            "enabled": True,
            "notificationChannels": [channel],
            "alertStrategy": {"autoClose": "1800s"},
            "conditions": [
                {
                    "displayName": "systemd service_up < 1",
                    "conditionThreshold": {
                        "filter": 'metric.type="custom.googleapis.com/gitslice/vm/service_up" resource.type="generic_node"',
                        "aggregations": [{"alignmentPeriod": "120s", "perSeriesAligner": "ALIGN_MIN"}],
                        "comparison": "COMPARISON_LT",
                        "thresholdValue": 1,
                        "duration": "240s",
                        "trigger": {"count": 1},
                    },
                },
                {
                    "displayName": "local /readyz < 1",
                    "conditionThreshold": {
                        "filter": 'metric.type="custom.googleapis.com/gitslice/vm/readyz_up" resource.type="generic_node"',
                        "aggregations": [{"alignmentPeriod": "120s", "perSeriesAligner": "ALIGN_MIN"}],
                        "comparison": "COMPARISON_LT",
                        "thresholdValue": 1,
                        "duration": "240s",
                        "trigger": {"count": 1},
                    },
                },
            ],
        },
    ),
    (
        "05-disk-high.json",
        threshold_policy(
            "[Gitslice] VM Disk Usage > 75%",
            "Root filesystem usage on the production VM exceeded 75%. Check `/var/lib/gitslice/git-cache`, `/var/lib/gitslice-deployer/.cache`, `/opt/gitslice/releases`, and `journalctl --disk-usage`.",
            'metric.type="custom.googleapis.com/gitslice/vm/disk_used_percent" resource.type="generic_node"',
            "COMPARISON_GT",
            75,
            "360s",
            aligner="ALIGN_MAX",
        ),
    ),
    (
        "06-mem-low.json",
        threshold_policy(
            "[Gitslice] VM Low Available Memory (< 400 MiB)",
            "Available RAM on the 3.8 GiB production VM dropped below 400 MiB for 6+ minutes. Check `gitslice-server`, PostgreSQL, and active deploy builds.",
            'metric.type="custom.googleapis.com/gitslice/vm/memory_available_mib" resource.type="generic_node"',
            "COMPARISON_LT",
            400,
            "360s",
            aligner="ALIGN_MIN",
        ),
    ),
    (
        "07-backup-stale.json",
        {
            "displayName": "[Gitslice] DB Backup Failed or Stale (> 3h)",
            "documentation": {
                "content": "Hourly PostgreSQL R2 backup (`gitslice-db-backup.service`) either failed (`backup_ok < 1`) or has not completed in over 3 hours. Run `journalctl -u gitslice-db-backup.service -n 50`.",
                "mimeType": "text/markdown",
            },
            "combiner": "OR",
            "enabled": True,
            "notificationChannels": [channel],
            "alertStrategy": {"autoClose": "1800s"},
            "conditions": [
                {
                    "displayName": "backup_ok < 1",
                    "conditionThreshold": {
                        "filter": 'metric.type="custom.googleapis.com/gitslice/vm/backup_ok" resource.type="generic_node"',
                        "aggregations": [{"alignmentPeriod": "120s", "perSeriesAligner": "ALIGN_MIN"}],
                        "comparison": "COMPARISON_LT",
                        "thresholdValue": 1,
                        "duration": "360s",
                        "trigger": {"count": 1},
                    },
                },
                {
                    "displayName": "backup_age_hours > 3",
                    "conditionThreshold": {
                        "filter": 'metric.type="custom.googleapis.com/gitslice/vm/backup_age_hours" resource.type="generic_node"',
                        "aggregations": [{"alignmentPeriod": "120s", "perSeriesAligner": "ALIGN_MAX"}],
                        "comparison": "COMPARISON_GT",
                        "thresholdValue": 3,
                        "duration": "360s",
                        "trigger": {"count": 1},
                    },
                },
            ],
        },
    ),
    (
        "08-oom-kill.json",
        threshold_policy(
            "[Gitslice] VM OOM Kill Detected",
            "The Linux OOM killer terminated a process on the production VM. Inspect `journalctl -k -g oom-kill -n 50`.",
            'metric.type="custom.googleapis.com/gitslice/vm/oom_kills_recent" resource.type="generic_node"',
            "COMPARISON_GT",
            0,
            "0s",
            aligner="ALIGN_MAX",
        ),
    ),
]

for fname, pol in policies:
    with open(os.path.join(outdir, fname), "w", encoding="utf-8") as f:
        json.dump(pol, f, indent=2)
PY

for f in "$TMPDIR_POL"/*.json; do
  display="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["displayName"])' "$f")"
  upsert_policy "$display" "$f"
done

step "Creating/updating GCP Cloud Monitoring dashboard"
DASH_DISPLAY="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["displayName"])' "$SCRIPT_DIR/dashboard.json")"
EXISTING_DASH="$(
  gcloud monitoring dashboards list \
    --project="$PROJECT" \
    --filter="displayName=\"${DASH_DISPLAY}\"" \
    --format="value(name)" | head -n1
)"
if [ -n "$EXISTING_DASH" ]; then
  ETAG="$(gcloud monitoring dashboards describe "$EXISTING_DASH" --project="$PROJECT" --format="value(etag)")"
  PATCH_JSON="$TMPDIR_POL/dashboard-update.json"
  python3 - "$SCRIPT_DIR/dashboard.json" "$ETAG" "$PATCH_JSON" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
d["etag"] = sys.argv[2]
json.dump(d, open(sys.argv[3], "w"))
PY
  gcloud monitoring dashboards update "$EXISTING_DASH" \
    --project="$PROJECT" \
    --config-from-file="$PATCH_JSON" \
    --quiet >/dev/null
  echo "Updated dashboard: $DASH_DISPLAY ($EXISTING_DASH)"
else
  CREATED_DASH="$(
    gcloud monitoring dashboards create \
      --project="$PROJECT" \
      --config-from-file="$SCRIPT_DIR/dashboard.json" \
      --format="value(name)"
  )"
  echo "Created dashboard: $DASH_DISPLAY ($CREATED_DASH)"
fi

echo
echo "GCP Cloud Monitoring setup complete for $PROJECT (alerts -> $ALERT_EMAIL)."
