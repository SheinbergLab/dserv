# Moving the registry server (dserv.net) to a new VPS

dserv.net is a single `dserv-agent --server` process. Its state is files on
disk, and every client (rigs, dservctl, the ESS web pages, extio setup
scripts) reaches it by the name `dserv.net`, never by IP. So a move is:
build the new box, copy the files, stop the old agent, copy again, change
DNS.

Recorded 2026-12-20 from the running server (RackNerd, Debian 12,
1 vCPU / 457 MB RAM / 29 GB disk, `192.227.137.207`).

## What the server holds

| What | Where | Notes |
|---|---|---|
| Registry DB | `/usr/local/dserv/db/ess.db` (+ `-wal`, `-shm`) | ~37 MB. Scripts, libs, configs, users, resource names and history, workgroup tokens (hashed) |
| Resource blobs | `/usr/local/dserv/db/resources/sha256/` | Immutable files named by hash. Must travel with `ess.db` |
| DB backups | `/usr/local/dserv/db/backups/` | 12-hourly `VACUUM INTO` copies; optional to move |
| Firmware shelf | `/usr/local/dserv/firmware/` | ~104 MB |
| Rest of the dserv tree | `/usr/local/dserv/{www,config,lib,ssl,...}` | Small. `ssl/` holds symlinks into `/etc/letsencrypt` |
| Secrets | `/etc/dserv-agent/env` (root, 0600) | `GITHUB_TOKEN`, `DSERV_AGENT_FIRMWARE_TOKEN`, any `ESS_RESOURCE_*` limits |
| Service | `/etc/systemd/system/dserv-agent.service`, `/usr/local/bin/dserv-agent` | ExecStart below |
| TLS | `/etc/letsencrypt/` | Let's Encrypt cert for `dserv.net`, renewed by `certbot.timer` |

Only ports 22, 80 (redirect to HTTPS) and 443 are open; nothing else runs.
Mesh heartbeat state is in memory and rebuilds within one heartbeat.

The unit's ExecStart, as deployed:

```
/usr/local/bin/dserv-agent --server --landing-page --listen :443 \
  --ess-registry /usr/local/dserv/db/ess.db --backup-interval 12h \
  --workgroup brown-sheinberg --firmware-dir /usr/local/dserv/firmware
```

Resources default to `resources/` beside `--ess-registry`, so they need no
flag as long as the DB path stays the same. Keep every path the same on the
new box and nothing else changes.

## Sizing

The agent itself is small (about 22 MB RSS; uploads stream to disk, so
memory does not grow with file size). Size for several labs syncing at
once and for resources on disk: 2 vCPU, 2-4 GB RAM, 80 GB+ SSD. Media
resources (`kind=media`) would push the disk figure up.

## Before the day

**1. Lower the DNS TTL, at least 12 hours ahead.** The authoritative TTL
(managedns.org, `5308.dns1.managedns.org`) is 43200 s: a resolver can keep
the old address for 12 hours after the change. Set the `dserv.net` A record
TTL to 300 and wait out the old 12 hours.

```bash
dig +noall +answer dserv.net A @5308.dns1.managedns.org.   # shows the TTL
```

**2. Check how certbot renews.** It needs a way to answer Let's Encrypt's
challenge while dserv-agent holds port 80. On the old box:

```bash
sudo cat /etc/letsencrypt/renewal/dserv.net.conf    # authenticator = standalone | webroot ...
sudo ls /etc/letsencrypt/renewal-hooks/*/            # pre/post hooks (stop/start dserv-agent?)
sudo certbot renew --dry-run
```

Whatever made renewal work (it did: the current cert was issued
2026-10-26, valid to 2027-01-24) must exist on the new box too. Copying all
of `/etc/letsencrypt` brings the config and hooks with it.

## Build the new box

On the new VPS, as root. Use Debian 13: the old box runs Debian 12, whose
regular security support ended in mid-2026. The release binary (0.62.17)
needs glibc 2.34 or newer, which both have.

```bash
apt-get update && apt-get install -y rsync certbot sqlite3

# binary: the bare release asset (or build from dserv-agent/ with CGO_ENABLED=1).
# Not the dserv-agent .deb: that is what rigs install; if you use it, make
# sure its unit file does not replace the server's.
curl -fsSL -o /usr/local/bin/dserv-agent \
  https://github.com/SheinbergLab/dserv/releases/download/0.62.17/dserv-agent_linux_amd64
chmod 755 /usr/local/bin/dserv-agent
```

From the old box, copy the configuration (preserving symlinks and modes).
Run these on the old box, where `NEW` is the new IP. They assume root can
ssh to the new box with a key (`sudo rsync` uses root's ssh setup); if
not, rsync as your user to a staging folder and move things into place
with sudo on the new box.

```bash
NEW=<new IP>
sudo rsync -aH /etc/dserv-agent/ root@$NEW:/etc/dserv-agent/
sudo rsync -aH /etc/systemd/system/dserv-agent.service root@$NEW:/etc/systemd/system/
sudo rsync -aH /etc/letsencrypt/ root@$NEW:/etc/letsencrypt/
```

First pass of the data, while the old server keeps running (most of the
bytes; the final pass after the stop is small):

```bash
sudo rsync -aH --exclude db/backups/ /usr/local/dserv/ root@$NEW:/usr/local/dserv/
```

Do not start the service yet: it would open its own copy of a DB that is
still changing on the old box.

## Cutover (a few minutes of downtime)

Tell the labs first: pushes, config saves and resource publishes made
during the window fail and must be redone.

On the old box:

```bash
sudo systemctl stop dserv-agent
sudo systemctl disable dserv-agent     # so a reboot does not bring it back
# final pass: ess.db, its WAL, any new resource blobs, firmware published since
sudo rsync -aH --delete --exclude db/backups/ /usr/local/dserv/ root@$NEW:/usr/local/dserv/
```

Stopping first matters: SQLite folds the WAL into `ess.db` on a clean
close, and nothing can write between the last copy and the switch.

On the new box:

```bash
systemctl daemon-reload
systemctl enable --now dserv-agent
systemctl status dserv-agent --no-pager
journalctl -u dserv-agent -n 30 --no-pager      # "ESS Registry", "ESS Resources", "TLS: enabled"
```

Check it before DNS points at it. `--resolve` sends `dserv.net` to the new
IP with the real certificate, from any machine (bash or zsh):

```bash
NEW=<new IP>
c() { curl -s --resolve "dserv.net:443:$NEW" "$@"; }
U=https://dserv.net/api/v1/ess
c "$U/systems?workgroup=brown-sheinberg" | head -c 200; echo
c -o /dev/null -w "sync planko: %{http_code} %{size_download}B\n" \
  -X POST -d '{"checksums":{},"version":"main"}' "$U/sync/brown-sheinberg/planko"
c "$U/resources/brown-sheinberg" | head -c 300; echo
c -o /dev/null -w "firmware: %{http_code}\n" https://dserv.net/api/firmware/extio
c -o /dev/null -w "upload without token (want 401): %{http_code}\n" \
  -X PUT --data-binary '' "$U/resource/brown-sheinberg/planko/_/probe"
```

Every published resource should still download and match its hash:

```bash
c "$U/resources/brown-sheinberg" | python3 -c '
import json,sys; [print(r["sha256"]) for r in json.load(sys.stdin)["resources"]]' |
while read h; do
  got=$(c "$U/blob/$h" | shasum -a 256 | cut -c1-64)
  [ "$got" = "$h" ] && echo "ok  $h" || echo "BAD $h"
done
```

Then change the `dserv.net` A record to the new IP. With the TTL at 300,
clients follow within minutes:

```bash
dig +short dserv.net @5308.dns1.managedns.org.   # new IP straight away
dig +short dserv.net                             # your resolver, within the TTL
```

Clients that still have the old address cached find nothing listening
there and retry, rather than writing to an abandoned database. That is why
the old agent stays stopped.

## After

- Rig check: on one rig, `essctrl -s ess -c 'send ess {ess::sync_system planko}'`
  (or let its next startup sync run) and look for errors in `ess/errorInfo`.
- Firmware: `curl -fsSL https://dserv.net/extio/setup | head` from a bench machine.
- Certificate renewal on the new box: `certbot renew --dry-run`, and
  `systemctl list-timers certbot.timer` shows it scheduled.
- Raise the DNS TTL back (e.g. 3600) once everything is on the new box.
- Update the `dserv-registry` `HostName` in `~/.ssh/config`.
- Off-box backup from day one: a nightly rsync of `db/resources/` (blobs
  never change, so it is incremental) and `db/backups/` to a machine that is
  not the VPS, e.g. the lab Synology:

  ```bash
  # /etc/cron.d/dserv-offbox  (on the new box; key-based ssh to the target)
  30 3 * * * root rsync -a --exclude tmp/ /usr/local/dserv/db/resources/ /usr/local/dserv/db/backups/ \
      backup@<target>:dserv-net/ >/var/log/dserv-offbox.log 2>&1
  ```

  (Two sources into one target folder: `resources/` brings its `sha256/`
  tree; backups are `ess-registry-*.db` files. Use two lines with
  separate targets if you prefer them apart.)
- Keep the old VPS, stopped, for a week before cancelling it.

## Rolling back

Until anyone writes to the new server, rollback is just: point the A record
back and `systemctl enable --now dserv-agent` on the old box. After writes
have landed on the new box, copy `db/` back the same way (stop the new
agent, rsync, start the old one) before pointing DNS back, or those writes
are lost.
