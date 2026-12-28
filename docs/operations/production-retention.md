# Production retention

`scripts/ops/knowhub_retention.py` is a root-operated, Python-standard-library
retention job. The production systemd timer runs daily at **03:30 Asia/Shanghai**,
with up to ten minutes of randomized delay. The host timezone need not change.
The existing five-minute `knowhub-capacity.timer` remains independent.

## Policy

- Keep the live application/frontend pair and the **two most recently successful
  complete rollback pairs**, selected from `deploy-status.json` receipts and
  verified against available image revision labels. Failed builds, incomplete
  pairs and automatically rolled-back deployments cannot displace them.
- Keep current/container-referenced images. DocReader/MCP retain their current
  version and up to two prior healthy versions recorded in component history.
  Unknown builds, infrastructure and compatibility/sandbox images are not
  automatically removed. A newly published component should be observed by the
  job or registered in its history before another component deployment.
- Retain archives newer than **30 days**. Also retain current/rollback archives,
  mounted files, hard links, symlinks, open files, process/config references and
  files created within the 48-hour staging grace period. This job does not create
  new backups or claim to verify their full restorability.
- Scan only configured KnowHub operational release, backup, recovery and staging
  directories under `/home/aqyfzx` and `/mnt/sata0`, to a bounded depth. Delete
  only regular archive files with recognized archive/dump signatures; preserve
  all Compose, environment and release metadata files. Live data directories and
  mounts are excluded. Unrecognized names/formats require separate review.
- No container deletion, volume cleanup, database changes, service restarts,
  recursive deletion, `docker system prune` or forced image deletion.

Missing current release evidence, fewer than two available rollback pairs,
unhealthy services, open deployment leases, container/config changes, altered
archive identities or excessive batch sizes stop the job without bypassing the
checks. Already completed deletions remain recorded if a later check fails.

Deployment receipts may identify the complete pair using either
`runtime.app.image` / `runtime.frontend.image`, or `images.app` /
`images.frontend`. If both forms are present, they must agree. Both images must
exist and carry the receipt's source revision; a receipt still requires
`passed: true`, a finished timestamp and no automatic rollback.
`receipt_directory_hints` additionally discovers deployment receipts in the
historical evidence and attribution operation directories. These additional
directories are scanned for receipts only, without making their archives
eligible for deletion. New release tooling must publish a qualifying receipt
in a configured operation directory before its first retention run.

## Installation safety

Deploy the main script and its companion module from one verified revision.
Sites with a derived pin must retain their independently reviewed private
adapter in the main script. The generic entry refuses such a pin on its own.
Pause the timer and let the service finish before installing under the shared
state-directory execution.lock. Deployment, archive writers and cleanup must
honor the same lock. Keep apply disabled if this cannot be guaranteed. Release
the installer lock before the updater or dry run takes it. Review the complete
protection union and original receipts before resuming the timer. Tagged images
remain on hold. See [component admission and maintenance](../../scripts/ops/README-retention-components.md).

## Installed locations

| Item | Path |
|---|---|
| Program | `/opt/knowhub-retention/knowhub_retention.py` |
| Companion | `/opt/knowhub-retention/knowhub_retention_components.py` |
| Policy | `/etc/knowhub/retention.json` |
| Service/timer | `/etc/systemd/system/knowhub-retention.{service,timer}` |
| Last run | `/var/lib/knowhub-retention/last-run.json` |
| Run history | `/var/lib/knowhub-retention/history/` |
| Other component history | `/var/lib/knowhub-retention/component-history.json` |

State/config files are private to root. Each run records its plan before
deletion, deleted paths/image IDs, protected versions, health and free space.
The cleanup unit invokes `knowhub-retention-alert@.service` through `OnFailure`,
including nonzero exits and systemd timeouts. A separate five-minute watchdog
retries delivery, detects a disabled cleanup timer or 26 hours without a completed
apply run, sends recovery notices and reminds about persistent incidents daily.
Successful deliveries are deduplicated. Pending notifications persist across
restarts in `/var/lib/knowhub-retention-alert/state.json`. Raw logs, webhook URLs,
headers and secrets are never included in notifications or delivery error logs.

External delivery requires a root-only `/etc/knowhub/retention-alert.json`:

Production uses the **文档小助手(CSBU知识库)** application bot and the approved
文档小助手 group ending in `f384`. This sends application messages directly from
the production host, obtaining a fresh tenant token for each delivery. It does
not depend on the Windows workstation remaining online. The selected app secret
was read from its Windows DPAPI entry in memory and transferred through pinned
SSH stdin into the root-owned mode-0600 configuration, never through argv or repository
files. Synchronize this private configuration after an application-secret rotation.

Application bot configuration (placeholders only):

```json
{
  "provider": "feishu_app",
  "app_id": "cli_REPLACE_ME",
  "app_secret": "REPLACE_WITH_PRIVATE_APP_SECRET",
  "receive_id_type": "chat_id",
  "receive_id": "oc_REPLACE_WITH_APPROVED_GROUP"
}
```

The app must have message-send permission and be a member of the selected group.
Both token and message API responses are checked, the returned message ID is
recorded, and retries use an idempotency key. See the official
[application message API](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/im-v1/message/create?lang=en-US).
An isolated production systemd failure probe delivered and was independently
read back from the `f384` group on 2026-12-13; it did not invoke cleanup or restart
application services. The probe unit was removed after verification.

Alternatively, a custom group webhook can use:

```json
{
  "provider": "feishu",
  "webhook_url": "https://open.feishu.cn/open-apis/bot/v2/hook/REPLACE_ME",
  "signing_secret": "OPTIONAL_ROBOT_SIGNING_SECRET"
}
```

Use mode 0600. `provider: "webhook"` supports an existing HTTPS receiver with
JSON fields `service`, `message`, `timestamp` and optional private `headers`.
Feishu delivery checks the bot response code as well as HTTP status and supports
the [official custom-bot signing protocol](https://open.feishu.cn/document/client-docs/bot-v3/add-custom-bot?lang=zh-CN).
Do not install placeholder credentials as an active configuration.

Without a destination, a failure is queued as `DestinationNotConfigured` and
**is not considered delivered**. Verify actual delivery with an isolated probe
before declaring alerting complete. Inspect `health.json` in the alert state
directory for transport/delivery status. Systemd journal failures remain visible
even when the remote destination is unavailable. Batch limits and staging grace
are explicit in the policy file.

## Operation

```sh
# Preview, with the same protection checks and no artifact deletion.
sudo python3 /opt/knowhub-retention/knowhub_retention.py

# Execute once through the installed service.
sudo systemctl start knowhub-retention.service
sudo systemctl status knowhub-retention.service --no-pager
sudo systemctl list-timers knowhub-retention.timer --all
sudo journalctl -u knowhub-retention.service --since today --no-pager
sudo cat /var/lib/knowhub-retention/last-run.json
sudo cat /var/lib/knowhub-retention-alert/health.json
sudo journalctl -u knowhub-retention-watch.service --since today --no-pager

# Pause future scheduling; no application service is affected.
sudo systemctl disable --now knowhub-retention.timer
# For an intentional maintenance pause, also pause watchdog notifications.
sudo systemctl disable --now knowhub-retention-watch.timer
```

The retention service takes an exclusive lock, so manual and timer runs cannot
overlap. Production installation must validate systemd units, run the tests and
preview the actual host plan before enabling the timer. Do not alter the host
timezone or existing capacity monitoring. Deployments using a different receipt
format must adapt the evidence parser before image retirement is enabled.

Run regression tests with:

```sh
python3 -m unittest discover -s scripts/ops -p 'test_knowhub_retention*.py' -v
```

## Disk-space notifications

`knowhub-capacity-alert.timer` checks every five minutes and sends through the
same application bot to the approved `f384` group. It imports the existing
`/opt/knowhub-capacity/capacity_monitor.py` disk measurement function, preserving
its thresholds. The existing observation service, timer and release gates are
unchanged. Disk checks do not query the database or delete files.

| Filesystem | Warning below | Critical below | Recovery at or above |
|---|---:|---:|---:|
| `/` | 8 GiB | 6 GiB | 9 GiB |
| `/mnt/sata0` | 20 GiB | 10 GiB | 21 GiB |

Each filesystem has independent incident/delivery state. Critical escalation
sends immediately; partial improvement does not declare recovery. A one-GiB
recovery margin avoids threshold flapping. Pending messages retry after five
minutes, persistent incidents remind daily, and recovery sends once. Failed
measurements raise a separate notification and cannot clear a disk incident.
If a warning could not be delivered before recovery, the recovery message
explicitly mentions the undelivered warning.

Program: `/opt/knowhub-retention/knowhub_capacity_alert.py`.
State: `/var/lib/knowhub-capacity-alert/{state,health}.json`.
Units: `knowhub-capacity-alert.{service,timer}`. These are independent of the
cleanup failure notifier, so a delivery error in that notifier does not prevent
disk checks. They share the root-only credential file, sender and transport.

A separate `probe` mode sends a message explicitly labelled as a drill, with
real free space and thresholds. It never fills a filesystem, alters actual
monitor samples or runs cleanup. Each probe state directory sends once; for a
new authorized drill, use a fresh private `--state-dir`. The 2026-12-13 production
drill was read back from the approved group, sender identity verified, and its
temporary systemd unit removed.

```sh
sudo systemctl status knowhub-capacity-alert.timer --no-pager
sudo cat /var/lib/knowhub-capacity-alert/health.json
sudo journalctl -u knowhub-capacity-alert.service --since today --no-pager
python3 -m unittest discover -s scripts/ops -p 'test_knowhub_*.py' -v
```

## Configuration templates and CI

`scripts/ops/knowhub-retention.example.json` contains the non-secret production
policy defaults. Copy and review it for the host before installing it as
`/etc/knowhub/retention.json`. Seed `initial_component_history` with any verified
available DocReader/MCP rollback image IDs when starting from an empty state.
The empty lists in the example do not authorize removal of unknown images.

`scripts/ops/knowhub-retention-alert.example.json` is a placeholder-only template.
Provision the real application secret and the approved recipient through a
private channel into the root-owned mode-0600 configuration. Never commit an
installed credential file or replace it with the example. Repository updates
to the program and units do not rotate or overwrite host credentials or state.

The `Production retention and alert safety` workflow runs the retention/alert
regressions, existing capacity-monitor tests, JSON validation and systemd unit
verification. It performs no host installation, notification or real cleanup.
