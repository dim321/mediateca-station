# mediateca-station

Station process for one location. It plays playlists that the Broadcast Hub
already built. It does not create playlists, orders, or `.ts` files.

The mini-PC polls `GET /api/agent/v1/commands` about once a minute and runs
the station commands the hub returns. `sync_package` downloads the hub
package (`GET /api/agent/v3/package`) and screen list
(`GET /api/agent/v1/config`). The station joins the v3 catalog into the
runtime media fields used for cache and playback. Until the first successful
v3 promote, a disk snapshot from `GET /api/agent/v2/package` stays on air.
Stations that have not updated the binary still fetch v2. Video in either
package is already MPEG-TS. Proof of play is `POST /api/agent/v1/play_events`,
sent when the hub issues `flush_play_events`.

**Lab (VLC):** serve clips over HTTP and open them in VLC via ADB — see
[Television](#television) and [Mini-PC](#mini-pc).

**Production:** in-process MPEG-TS HTTP streamer (`stream_backend: builtin`)
feeds each TV’s Voxel APK agent (`:8989`). No external `/home/stream/bin/broadcast`
is required on a clean install. Legacy `broadcast_bin` / `stream_backend: voxel_bin`
still works — see [Voxel production path](#voxel-production-path).

## Television

Lab / VLC path only.

On each Android TV:

1. Install VLC from the store. The package name must be `org.videolan.vlc`.
2. Enable network ADB. Note the serial as `host:5555`.
3. Mount the set. Hub `screens[].orientation` goes to Voxel
   `set_orientation` (`landscape` → `0`, `portrait` → `1`). Station does not
   rotate the Android system frame with `settings put system user_rotation`.

## Mini-PC

Lab / VLC path. On `media-voxel`, use the same install steps below but the
[Voxel config](#voxel-production-path) instead of `http_listen` / `http_secret`.

Install the `adb` binary and an NTP client (chrony or systemd-timesyncd).
The station clock is the clock that starts clips. Do not start the process
until the clock has stepped.

```bash
go build -o mediateca-station ./cmd/station
sudo install -m 0755 mediateca-station /usr/local/bin/mediateca-station
sudo useradd --system --create-home --home-dir /var/lib/mediateca-station mediateca
sudo groupadd --system dnsmasq-leases
sudo usermod -a -G dnsmasq-leases mediateca
sudo install -d -m 0700 -o mediateca -g mediateca /var/lib/mediateca-station
sudo install -d -m 0750 -o root -g mediateca /etc/mediateca-station
```

Write `/etc/mediateca-station/config.yaml` and `chmod 0600` it. The process
refuses a config that is group or world readable.
Station.assign_agent_token!()


```yaml
hub_base_url: "https://hub.example"
agent_token: "<token the hub showed once>"
http_listen: "192.168.1.10:8080"
http_secret: "<at least 32 characters>"
late_threshold: "2s"
poll_interval: "1m"
data_dir: "/var/lib/mediateca-station"
screens:
  - screen_id: 7
    adb_serial: "192.168.1.21:5555"
```

`http_listen` is the address the TVs can reach. `screen_id` is the hub screen
id. `adb_serial` is that TV.

Allow the `mediateca` user to run `adb` (the binary and `~/.android`).

`/etc/systemd/system/mediateca-station.service`:

```ini
[Unit]
Description=Mediateca station
After=network-online.target chronyd.service
Wants=network-online.target chronyd.service

[Service]
ExecStart=/usr/local/bin/mediateca-station -config /etc/mediateca-station/config.yaml
Restart=always
RestartSec=2
User=mediateca
SupplementaryGroups=dnsmasq-leases
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
```

If this image uses `chrony.service` or `systemd-timesyncd.service` instead of
`chronyd.service`, put that unit name in both `After=` and `Wants=`.

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now mediateca-station
```

## Voxel production path

Use this on the location mini-PC. Station owns the air timeline:
Hub schedule → feeder → FIFO → built-in HTTP streamer (or legacy `broadcast`) →
TV APK. Do not run the legacy Voxel air stack in parallel.

### Clean install (built-in streamer)

Default for new stations. No `/home/stream/bin/broadcast` on disk.

1. Install `adb`, an NTP client (`chrony` or `systemd-timesyncd`), and the
   systemd unit as in [Mini-PC](#mini-pc). Fleet script
   `deploy/install-stations.sh` also ensures `dnsmasq`, WireGuard, and a WOL
   utility when missing. It pins the onboard RJ45 to `eth0` at
   `192.168.33.1/24` and serves Android TV DHCP on that interface
   (`192.168.33.100`–`192.168.33.180`). A USB ethernet adapter or USB modem
   keeps DHCP on any USB port; that link is the underlay for WireGuard into
   `10.20.0.0/22`. If `/etc/wireguard/wg0.conf` is missing, the script copies
   `wg0.conf` from the `voxel` home directory. If that file is absent, it
   takes another `*.conf` from that home after checking it is a WireGuard
   config, and installs it as `/etc/wireguard/wg0.conf` (mode `0600`). It then
   enables `wg-quick@wg0` and checks that `wg0` is up. It copies `deploy/voxel-release-1.1.11.apk` from the repo to
   `/home/voxel/apk/voxel-mediastream.apk` (mode `0644`, owned by `voxel`;
   `/home/voxel` gets `o+x` so `mediateca` can read it for `adb install`).
   If that file is already on the mini-PC, the copy is skipped. `-f` copies
   it again. The repo APK is required only when a copy runs. Each deploy also
   copies `deploy/player_update` to `/home/voxel/apk/player_update` (mode
   `0755`). On the station, `~/apk/player_update` updates Voxel on every
   connected TV and mediabox: `adb install -r`, and if the old package
   signature does not match, it uninstalls that package first. TVs may be
   offline at install time — the deploy script does **not** `adb install`
   onto TVs.
2. When TVs join eth0 and Hub sends `fetch_screens`, station reports leases
   and installs the Voxel APK on each discovered TV if `com.voxel.mediastream`
   is missing or `/api/health` is not version `1.1.11`.
3. Write production YAML with `stream_backend: builtin` and **without**
   `broadcast_bin`.

```yaml
hub_base_url: "https://hub.example"
agent_token: "<token>"
late_threshold: "2s"
poll_interval: "1m"
data_dir: "/var/lib/mediateca-station"

broadcast_bind: "192.168.33.1"
stream_backend: "builtin"
fifo_dir: "/var/lib/mediateca-station/fifo"
voxel_apk: "/home/voxel/apk/voxel-mediastream.apk"
stream_buffer_ms: 1500
air_buffer_ms: 1500
chunk_size: 18800
feeder_pace: "realtime"

screens:
  - screen_id: 7
    adb_serial: "192.168.33.182:5555"
    stream_port: 8091
    mac: "78:53:33:4b:2c:29"
```

`http_listen` / `http_secret` are lab-only — omit them on production.
Stream URL per screen: `http://<broadcast_bind>:<stream_port>/`.

### Retire conflicting Voxel services

Stop and disable anything that still starts or verifies air outside station:

```bash
sudo systemctl stop tv-verifier.service
sudo systemctl disable tv-verifier.service
```

```bash
sudo kill 2361528
# если не умер:
sudo kill -9 2361528

ss -lntp | grep 8091 || echo "8091 free"

# кто поднимает снова после ребута/рестарта
sudo systemctl list-units --type=service --all | grep -Ei 'broadcast|stream|voxel|playlist'
sudo grep -r broadcast /etc/systemd/system /lib/systemd/system 2>/dev/null | head
ps aux | grep -E 'start_broadcast|/usr/local/bin/broadcast' | grep -v grep

sudo systemctl restart mediateca-station
```

Do not run the host `controller` for air. If the old stack reads Hub
`broadcast_schedule`, leave that schedule empty for this location so only
station drives playback.

### Television (Voxel)

On each Android TV:

1. Install the Voxel player APK 1.1.11 (same build as `voxel_apk` on the mini-PC).
2. Enable network ADB. Note the serial as `host:5555`.
3. Confirm `curl -s http://<tv-ip>:8989/api/health` returns `"version":"1.1.11"`.

Station talks to the player over HTTP `:8989` with query parameters and `Connection: close`:

| Endpoint | When station calls it |
| --- | --- |
| `GET /api/health` | ensure_app, recover, version check `1.1.11` |
| `GET /api/status` | telemetry, wait after start, health |
| `POST /api/start_stream` | air start, Hub `start_stream`, recover |
| `POST /api/restart_stream` | Hub `restart_stream`, recover after reconnect grace |
| `POST /api/stop` | air stop, Hub `stop` |
| `POST /api/restart` | recover when `restart_stream` did not restore playback |
| `POST /api/set_orientation` | Hub `screens[].orientation` (`landscape` → `0`, `portrait` → `1`) |
| `GET /api/get_orientation` | check after set |
| `GET /api/get_volume` | reserved; air path does not change volume |
| `POST /api/set_volume` | not called from air |
| `/api/sleep` | not called; Hub `sleep` stays `adb shell input keyevent 26` |

Default `buffer_ms` is `1500`, matching libVLC `:network-caching=1500`. Sleep stays ADB.

If `/api/health` is up, station starts playback with `start_stream` and waits until `status.playing=true`. Some TVs keep the HTTP agent alive while `MainActivity` is in the background: `start_stream` then returns `ok` and the player never opens the channel URL. After that wait fails, station raises `MainActivity` with `adb shell am start` and the channel URL, then waits again.

VLC is not used on this path.

### Config

Required YAML keys: `broadcast_bind`, `fifo_dir`, `voxel_apk`, and either
`stream_backend: builtin` or a legacy `broadcast_bin` /
`stream_backend: voxel_bin`.
Each screen needs `screen_id`, `adb_serial` (`host:port`), and a unique
`stream_port`. Optional: `chunk_size`, `feeder_pace`, `stream_buffer_ms`,
`air_buffer_ms` (defaults `1500`, allowed `500`–`1500`), per-screen `mac`
(M2 power/wake).

Ensure `fifo_dir` is writable by `mediateca`, and TVs can reach
`broadcast_bind` on each `stream_port`.

### Legacy external `broadcast` binary

Existing sites may keep:

```yaml
broadcast_bind: "192.168.33.1"
broadcast_bin: "/home/stream/bin/broadcast"
fifo_dir: "/tmp"
voxel_apk: "/home/stream/apk/voxel-mediastream.apk"
```

Or set `stream_backend: voxel_bin` with `broadcast_bin` set. Prefer migrating
to `stream_backend: builtin` and removing the external binary.

### Smoke test on media-voxel

1. Hub has a near-future schedule entry for the screen; wait for a
   `sync_package` command (or restart station for the one-shot cold start)
   so one clip is cached under `data_dir/media/`.
2. When the entry goes on air, watch logs:

   ```bash
   journalctl -u mediateca-station -f
   ```

   Expect a `start` line with `screen_id` and `media_id` (not `air start
   failed` or repeated `skip` for that entry).
3. In the Hub, confirm a play event for that screen and media asset.

## Несколько mini-PC

Fleet install from an IP and agent-token inventory (see `deploy/stations.tsv.example`).
Copy it to `deploy/stations.tsv`, fill in one row per mini-PC, and set mode `0600`
(`chmod 600 deploy/stations.tsv`). Columns are IP and token (tab-separated).

With VPN up to the site LAN (for example `192.168.1.0/24`):

```bash
sh deploy/install-stations.sh deploy/stations.tsv
```

The script writes `/etc/hosts` with `192.168.100.250 broadcast.mediateca.store` and
deploys Voxel YAML **without** local `screens`. Screen wiring (`adb_serial`, `mac`,
`stream_port`) arrives from Hub config after the process starts; until then logs
show no air playback. After deploy, update players on that station with
`~/apk/player_update`.

Set `SSH_USER` when the SSH login on the mini-PC is not your local `$USER`.
Re-running the script refreshes the binary and restarts `mediateca-station`.

## Hub control plane (M2)

On the Voxel path, station polls `GET /api/agent/v1/commands` every
60 seconds ±15 seconds of jitter. YAML `poll_interval` does not drive that
hub poll. Config, package, telemetry, and play-event POST wait for a hub
command, except one cold-start fetch of config and package when no valid
package is on disk. Hub must expose the M2 agent routes (Bearer token, same
as today):

| Method | Path |
| --- | --- |
| `GET` | `/api/agent/v1/config` |
| `GET` | `/api/agent/v3/package` |
| `POST` | `/api/agent/v1/telemetry` |
| `POST` | `/api/agent/v1/play_events` |
| `GET` | `/api/agent/v1/commands` |
| `POST` | `/api/agent/v1/command_results` |

Station commands (`screen_id` null):

| type | station action | success ack |
| --- | --- | --- |
| `report_telemetry` | one telemetry POST | POST ok |
| `sync_package` | fetch config, then package | config stored and package accepted or 304 |
| `flush_play_events` | drain the local play-event queue | queue empty |

`sync_package` acks after JSON is on disk. Clip downloads continue after ack.
Play events stay on disk until `flush_play_events`.

Hub config may include `tv_monitor` (`health_interval_seconds`,
`auto_restart_when_not_playing`, `telemetry_interval_seconds`). Normative JSON
examples and status codes are in the English integration spec:
[`docs/superpowers/specs/2026-10-09-station-voxel-integration-design.md`](docs/superpowers/specs/2026-10-09-station-voxel-integration-design.md).

### Command types

Per-screen commands (`screen_id` required). Full params and Hub behaviour are
in the spec; station maps types as follows:

| type | params | station action |
| --- | --- | --- |
| `start_stream` | optional `url`, `buffer_ms`, `orientation` | Voxel agent start (default URL = channel URL, `buffer_ms=1500`) |
| `restart_stream` | — | agent restart |
| `stop` | — | agent stop |
| `wake` | — | adb wakeup; WOL if still asleep |
| `sleep` | — | adb sleep |
| `screenshot` | optional `upload_url` | screencap; PUT bytes if URL set |
| `record` | `seconds`, optional `upload_url` | screenrecord; PUT file if URL set |
| `ensure_app` | — | install/launch `voxel_apk` if needed |
| `install_apk` | optional `url` | download or use local APK; install + launch |

Set **`mac`** on each screen when Hub may send **`wake`** or when health should
WOL a TV that stays asleep after the adb keyevent. Without `mac`, wake is
adb-only.

For **`screenshot`** and **`record`**, Hub should put a signed
**`params.upload_url`** on the command. Station HTTP PUTs the artifact to that
URL, then posts `command_results` with `ok` / `error` only (no file in the JSON
body).

HTTP **401** on telemetry, commands, or command results pauses reporting.
The command timer still calls `GET /api/agent/v1/commands`. A later successful
command poll clears the pause. Air from cache continues.

### Station command: `fetch_screens`

Hub sends `fetch_screens` with `screen_id: null` and empty `params`. The
operator starts screen discovery on the Hub. Station does not start VLC or a
screen stream for this command. It reads active DHCP leases and keeps a
client only when `adb connect <ip>:5555` works and
`ro.build.characteristics` contains `tv` or `mbx`. Token `tv` →
`device_kind=tv`, `mbx` → `mediabox`; the kind is sent in `command_results`
and reused for telemetry (Hub config > YAML > this detect; never re-probed
on each telemetry tick). A router or any other host on the television LAN is
left out of `command_results`. For each Android TV it installs `voxel_apk`
if `com.voxel.mediastream` is missing (`pm path`) or `/api/health` is not
version `1.1.11` (`adb install -r`).
ADB/install failures are logged and do not fail the discovery result.
Each Android TV is pinned in `/etc/dnsmasq.static` as `mac,ip`
when that address is not already reserved. dnsmasq reads the file with
`dhcp-hostsfile` and reloads it when the file changes.

The process needs read access to `/var/lib/misc/dnsmasq.leases`. Do not run
the agent as root for this file. Do not make the lease file world-readable
(`chmod 644` or `666` is not the setup).

```bash
sudo chgrp dnsmasq-leases /var/lib/misc/dnsmasq.leases
sudo chmod 640 /var/lib/misc/dnsmasq.leases
```

dnsmasq rewrites the lease file and may reset its group. After a rewrite,
confirm the mode is still `640` and the group is still `dnsmasq-leases`.
Keep that ownership in the dnsmasq setup (service `Group=`, tmpfiles, or an
ACL owned by DHCP), not by loosening the station unit. Leave `User=mediateca`
and `NoNewPrivileges=true` in place. The only station-unit change for this
file is `SupplementaryGroups=dnsmasq-leases`.

`command_results.error` is one of these codes. The text does not include the
file path or lease rows:

| code | meaning |
| --- | --- |
| `lease_file_missing` | the lease file is not there |
| `lease_file_unreadable` | the file exists but could not be opened or read fully |
| `invalid_lease_file` | a row is malformed, a MAC or IPv4 is invalid, or two active rows disagree on a MAC or an IP |

`invalid_command` means `fetch_screens` arrived with a non-null `screen_id`.
No screen operation runs.

## Docker

Development Compose reproduces the mini-PC's two Ethernet planes.

| Plane | Interface | Network | Address |
| --- | --- | --- | --- |
| Televisions | `eth0` | `television` `192.168.33.0/24` | station `192.168.33.1`, emulator `192.168.33.182` |
| Administration, path to Broadcast Hub | `eth1` | external `mediateca_broadcast_default` | assigned by the Hub project |

Hub traffic stays on `eth1`. Clip HTTP and ADB stay on `eth0`. The process binds media on `192.168.33.1:8080` only. From the host that URL is `http://192.168.33.1:8080` through the television bridge.

Start the Hub first. Copy `.env.example` to `.env`, set `AGENT_TOKEN` and `SCREEN_ID`, then `docker compose up --build`. The entrypoint writes a mode-0600 config and calls the hub container by IP, because development rejects the hostname `web`.

`docker compose --profile tv up --build` also starts an Android TV 9 emulator. It needs `/dev/kvm`. dnsmasq in the station container serves DHCP on `eth0` and writes leases to `/var/lib/misc/dnsmasq.leases`. The emulator's MAC `78:53:33:4b:2c:29` is reserved as `192.168.33.182`. The station connects to `192.168.33.182:5555`, and VLC opens `http://192.168.33.1:8080/...`. From the host, `adb connect 192.168.33.182:5555` and `scrcpy -s 192.168.33.182:5555`.

## Logs

```bash
journalctl -u mediateca-station -f
```

`skip` lines use `reason=late`, `reason=missing_file`, `reason=conflict`, or
`reason=ignored_entry`. `hub token rejected` means the bearer token was
refused; playback of the stored package continues, and new play reports wait
until a later successful `GET /api/agent/v1/commands` clears the pause.
Play-event POST and a sibling screen's EOF wait do not pause covering of
other screens. The token and the HTTP secret are not written to the log.
