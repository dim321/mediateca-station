# Station command-driven sync — design

Date: 2026-12-26

This is the station half of the hub design in `mediateca-broadcast`
`docs/superpowers/specs/2026-12-26-station-command-driven-sync-design.md`.
Implement both repos together.

## What this is

The agent stops its own config, package, telemetry, and play-event traffic.
It polls `GET /api/agent/v1/commands` once per minute with ±15 seconds of
jitter and runs hub commands. Playback, local health, and LAN media stay
off the hub.

## Station behaviour

### Quiet poll

Replace the config+package poll loop, the telemetry ticker, and automatic
play-event drain with a command poll:

- interval `60s + uniform[-15s, +15s]`
- only `GET /api/agent/v1/commands`
- run returned commands and `POST` results as today

401 still pauses the agent.

### Commands

| Type | Action | Success ack |
|------|--------|-------------|
| `report_telemetry` | one telemetry POST | POST ok |
| `sync_package` | fetch config, then package | config stored and package accepted or 304 |
| `flush_play_events` | drain local queue | queue empty |

`sync_package` acks after JSON is on disk. Clip downloads continue after ack.

Existing screen commands stay.

### Hours

Config gains `time_zone` and `operating_hours` (location JSONB). Working
hours are any open window of the local day. Gaps between windows are quiet,
not night. Night starts after the last window close. Unknown hours (no
config yet) stay quiet except cold start.

### Cold start

If there is no valid package on disk, fetch config and package once at
process start, including during working hours.

### Cache

- Working hours: after package accept, download missing clips for today's
  `for_date` in `time_zone` only.
- Night: download every remaining wanted file from the stored package,
  including later horizon dates, without waiting for another command.
- Two downloads in flight, same as today.

Play events stay on disk until `flush_play_events`.

## Testing

- In working hours the timer hits only `/commands`.
- Jitter is within 45–75 seconds.
- Each new command performs its hub call.
- Cold start fetches package once when disk is empty.
- Daytime cache skips later `for_date` files; night downloads them.
- Screen commands and 401 pause still pass.

## Out of scope

See the hub spec. This repo does not change package JSON or play-event POST.
