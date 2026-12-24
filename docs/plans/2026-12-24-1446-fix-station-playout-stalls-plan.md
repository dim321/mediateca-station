---
title: Station MPEG-TS Playout Stalls - Plan
type: fix
date: 2026-12-24
artifact_contract: ce-unified-plan/v1
product_contract_source: ce-plan-bootstrap
execution: code
---

# Station MPEG-TS Playout Stalls - Plan

**Target repo:** `mediateca-station`

## Goal Capsule

- **Objective:** Экраны на тестовой станции держат непрерывную картинку на стыке роликов: повтор того же клипа снова открывает файл, новый HTTP-клиент получает ключевой кадр, слот не пропускается из‑за загрузки пакета.
- **Means:** Станция доигрывает эфирный MPEG-TS до EOF, стыкует следующий Hub `KindStart` после конца файла и держит joinable поток, пока экран в эфире (KTD1, KTD3, KTD4).
- **Authority:** Product Contract этого плана; Hub по-прежнему задаёт `starts_at` и стоп. План хаба `mediateca-broadcast` `docs/plans/2026-12-24-1446-fix-hub-broadcast-duration-plan.md` выравнивает календарь после станции.
- **Stop if:** правка требует непрерывный `playlist_player`, возобновление mid-clip после рестарта процесса, смену APK или изменение `GET /api/agent/v1/package`.
- **Execution profile:** characterization tests on current air/feeder/stream/agent behavior, then the units below. Verify with `go test -race -count=1 ./...`.
- **Finish:** implementer ships the station change; hub packing is a separate later plan.
- **Tail ownership:** station repo only.

---

## Product Contract

### Summary

Станция перестаёт резать эфир по целому слоту Hub, доигрывает файл, заново открывает тот же ролик на новом `starts_at`, не отдаёт join-клиенту пустой поток из одних null-пакетов и не блокирует `tick` загрузкой пакета. Календарь может чуть съехать, пока хаб не перепакует плейлист по длительности файла.

### Problem Frame

На `voxel@10.20.0.10` (ревизия `b88bfd4`) covering экрана 33 дважды стартовал `media_id=133` без `stop`. `air.Controller.Start` при том же `mediaID` вернул успех и не открыл файл. После EOF `feedUntilDone` писал только PID `0x1FFF`. `curl` на `:8091` получил HTTP 200 и 0 байт: streamer ждёт keyframe. Захват `:8092` содержал ~5.52 с видео и 4649 хвостовых null (~18.6 с). Оба плеера ушли на software decoder после watchdog freeze. `FetchPackage` сидит на той же горутине, что `tick`; при пакете из тысяч entries окно `late_threshold` 2 с регулярно даёт `skip reason=late`. Файлы кэша длиннее integer-слота на 0.04–0.80 с.

### Requirements

**Playout clock**

- R1. Пока covering требует эфир, станция доигрывает текущий MPEG-TS файл до EOF, даже если Hub `duration_seconds` короче файла.
- R2. Следующий Hub `KindStart` не отменяет ещё пишущийся файл: старт следующего клипа ждёт EOF текущего.
- R3. `KindStop` из‑за дыры расписания по-прежнему гасит канал; доигрыш EOF не отменяет настоящий стоп.

**Channel identity**

- R4. Второй экран на том же `stream_port` с тем же `mediaID` присоединяется к живому feed и не открывает файл заново.
- R5. Новый covering key с тем же `mediaID` открывает файл снова: сразу после EOF или на idle-канале, и после ожидания EOF, если файл ещё пишется.
- R6. Пока feed жив и covering key тот же, повторный `KindStart` файл не перезапускает.

**Joinable stream**

- R7. Пока хотя бы один viewer на канале и нет `KindStop`, HTTP-клиент streamer получает PAT/PMT и H.264 keyframe, а не бесконечное ожидание на потоке из одних null.
- R8. Сто null-пакетов прогрева пустого FIFO при первом открытии порта сохраняются.

**Schedule loop**

- R9. Загрузка Hub package и config не держит горутину `tick` дольше окна `late_threshold` при обычном covering.
- R10. Proof-of-play пишется только после фактического старта feed для этого covering key.

**Compatibility**

- R11. Новый агент читает integer `duration_seconds` и `starts_at`, если точных полей Hub ещё нет.
- R12. Когда v2 package несёт `duration_ms`, `offset_ms` и дробный `starts_at`, covering использует `duration_ms` вместе с разобранным `starts_at`; ключ слота остаётся строкой Hub `starts_at`; `offset_ms` декодируется, потому что packing уже кладёт этот offset в `starts_at`.
- R13. Lab-путь VLC/`httpmedia`, APK и v1 package не меняются.

### Key Decisions

- **Play to EOF despite shorter hub slot.** Календарь может съехать до обновления хаба. (session-settled: user-approved — chosen over cutting the file at integer `duration_seconds`: live files are 0.04–0.80 s longer than slots.) Governs R1, R2.
- **Station work before hub packing.** Сначала убрать зависания на текущих integer-слотах. (session-settled: user-approved — chosen over waiting for hub duration fields: stalls reproduce on current package.) Governs R9, R11.
- **Hub starts and stops clips.** Станция не вводит свой playlist loop. Governs R3, R6.

### Actors

- A1. Station agent — covering, air, feeder, streamer.
- A2. Voxel APK — HTTP MPEG-TS client with ~3 s reconnect.
- A3. Hub — v2 timed entries; integer today, precise fields later.

### Key Flows

- F1. Consecutive same media
  - **Trigger:** two abutting filler items share `media.id` and differ in `starts_at`.
  - **Actors:** A1, A2
  - **Steps:** first file plays to EOF; if the next same-media start arrives during the tail, it waits; idle keeps a joinable picture; the second start reopens the file.
  - **Covered by:** R1, R5, R7
- F2. Consecutive different media, file longer than slot
  - **Trigger:** next `starts_at` arrives while the previous file still feeds.
  - **Actors:** A1
  - **Steps:** hold the next start until EOF; then switch media on the same writer.
  - **Covered by:** R1, R2
- F3. APK reconnect after EOF
  - **Trigger:** covering still true, feeder already at EOF, APK opens a new HTTP GET.
  - **Actors:** A2, A1
  - **Steps:** streamer finds a keyframe on the idle feed and delivers bytes.
  - **Covered by:** R7
- F4. Slow package fetch
  - **Trigger:** `FetchPackage` takes longer than `late_threshold`.
  - **Actors:** A1, A3
  - **Steps:** `tick` still starts covering inside the late window.
  - **Covered by:** R9

### Acceptance Examples

- AE1. Same media replay. **Covers F1 / R5.** Given screen 33 finished `media=133` and covering is the next 133 slot, when `KindStart` runs, then the file opens again and the channel emits video packets.
- AE6. Same media during tail. **Covers R2 / R5.** Given a file longer than the integer slot, when the next same-media `KindStart` arrives before EOF, then air holds that start, reopens the file after EOF, and does not treat the new covering key as a join.
- AE2. Second screen join. **Covers R4.** Given screen 7 already feeds `media=19` on port 8091, when screen 8 starts the same media on that port, then `OpenWriter` stays 1 and the file is not reopened.
- AE3. Join during idle. **Covers F3 / R7.** Given covering after EOF, when a new HTTP client connects, then the body contains a keyframe within one GOP, not a 20 s empty read.
- AE4. EOF hold. **Covers F2 / R2.** Given a 10.04 s file in a 10 s slot, when the next different `mediaID` `KindStart` arrives at +10.00 s, then the first file finishes before the switch.
- AE5. Late window during poll. **Covers F4 / R9.** Given covering `starts_at` and a `FetchPackage` that blocks 3 s, when `late_threshold` is 2 s, then `tick` still issues `KindStart`.

### Success Criteria

- On the test station, a new `curl` to a covering port receives MPEG-TS with a keyframe while the screen is on air.
- Journal shows a real feed reopen when the same `media_id` starts again after EOF.
- `skip reason=late` bursts no longer follow a `poll` that only waited on package download.

### Scope Boundaries

- In scope: `internal/air`, `internal/feeder`, `internal/stream`, `internal/agent`, `internal/schedule` only where EOF hold needs covering math, v2 parser fields.
- Out of scope: APK, v1 package, occupancy writers, hub migrations.

#### Deferred to Follow-Up Work

- Hub precise duration, packing, fingerprint, and regen: `mediateca-broadcast` plan `docs/plans/2026-12-24-1446-fix-hub-broadcast-duration-plan.md`.
- Voxel stills and audio files that are not MPEG-TS: feeder and keyframe join assume TS today.
- Screens on one `stream_port` with different covering media: air still has one `mediaID` per port.
- Shared-port reopen replays for every viewer on that port.

### Dependencies

- Hub v2 integer fields remain readable.
- Abutting hub slots already satisfy the 1 s `holdForJoin` gap check. That check does not measure remaining file time. EOF hold applies whenever the current file is still feeding, including 0.04–0.80 s tails.

### Sources

- Live diagnosis 2026-12-24: trailing nulls, same-media no-op, HTTP 200 with 0 bytes, poll/late skips.
- `docs/superpowers/plans/2026-12-23-station-smooth-playout.md` — Hub still starts and stops clips; keyframe join; PTS continuity.
- `internal/air/controller.go`, `internal/feeder/feeder.go`, `internal/stream/streamer.go`, `internal/agent/agent.go`, `internal/schedule/timeline.go`.

---

## Planning Contract

### Key Technical Decisions

- KTD1. **EOF wins over integer slot end while covering or tight join holds.** Feeder already reads to EOF; covering and media switch must wait for that EOF. (session-settled: user-approved — chosen over cancelling feed at `starts_at+duration_seconds`: confirmed station-first drift.) Instantiates R1, R2.
- KTD2. **Air start identity is feed state plus schedule intent, not `mediaID` alone.** A second screen joining a live same-media feed stays a no-op reopen. A new covering key on a screen already viewing that media is a held start: wait for EOF, then reopen the same file. Instantiates R4, R5, R6.
- KTD3. **Post-EOF idle repeats the last joinable GOP with continuous PTS/CC/PCR.** Null-only idle cannot satisfy keyframe join. Priming nulls stay only for empty FIFO open. Instantiates R7, R8.
- KTD4. **`NextPTS` advances from the last written PTS after the file ends, not from `max(slot, ptsDur)` before the write.** Pace follows the bytes actually emitted; epoch is not left drifting against a truncated slot. Instantiates R1.
- KTD5. **`FetchPackage` / `FetchConfig` run off the schedule `select` goroutine, same split as telemetry and cache.** Instantiates R9.
- KTD6. **Parser accepts optional `duration_ms` and `offset_ms`; missing fields fall back to integer seconds.** Covering key uses the `starts_at` string Hub sent. Instantiates R11, R12.
- KTD7. **Play event enqueue waits for a successful feed start, including a reopen.** A second screen that joins a live feed still records that screen's play event after `StartStream`. A no-op `KindStart` for a screen already on the same covering key does not record another start. Instantiates R10.
- KTD8. **A `KindStart` delayed only because the station waited for EOF stays eligible after `late_threshold`.** Late skip remains for covering that was never held for EOF. Instantiates R2, R9.

### High-Level Technical Design

Channel lifecycle after this plan:

```mermaid
stateDiagram-v2
  [*] --> Idle
  Idle --> Feeding: KindStart
  Feeding --> Feeding: second screen same media join
  Feeding --> Feeding: held KindStart waiting EOF
  Feeding --> IdleHold: file EOF and covering or join hold
  IdleHold --> Feeding: KindStart reopen or next media
  Feeding --> Idle: KindStop last viewer
  IdleHold --> Idle: KindStop last viewer
```

EOF hold at a media switch:

```mermaid
sequenceDiagram
  participant Tick as schedule tick
  participant Air as air channel
  participant Feed as feeder
  Tick->>Air: KindStart next media
  Air->>Feed: current file still writing
  Air-->>Tick: hold start
  Feed->>Air: EOF
  Air->>Feed: open next file
  Feed->>Air: continuous PTS
```

Package fetch vs tick:

```mermaid
flowchart TB
  pollTimer[poll timer] --> fetchGo[fetch goroutine]
  fetchGo --> promote[promote package]
  promote --> tickWake[tick]
  schedTimer[schedule timer] --> tickWake
  tickWake --> apply[KindStart or KindStop]
```

### Assumptions

- Typical file-minus-slot tail stays under a few seconds on this fleet; EOF hold still applies if a tail exceeds `late_threshold`.
- Covering key changes when Hub later rewrites `starts_at`; that is accepted regen behavior.
- Image and audio deliveries that are not MPEG-TS stay on the current broken join path until a later plan.

### Sequencing

U1 characterization, then U2 feeder clock, U3 air lifecycle, U4 stream join, U5 agent loop and proof-of-play. U6 package fields can land after the stall fix and must land before relying on hub precise packing.

### Risks

- Holding `KindStart` until EOF can push the next start past hub `late_threshold`. Mitigation: a held start still fires after EOF (KTD8). Hub packing later removes the overrun.
- GOP repeat on idle can look like a freeze of the last second. That is preferable to a black reconnect loop; hub packing later shortens idle.
- Moving poll off-loop can promote a package while `tick` runs; keep `promoteMu` as today.

---

## Implementation Units

### U1. Characterization of current stall paths

- **Goal:** Lock current failing behaviors in tests before changing them.
- **Requirements:** R4, R5, R7, R9
- **Dependencies:** none
- **Files:** `internal/air/controller_test.go`, `internal/feeder/feeder_test.go`, `internal/stream/streamer_test.go`, `internal/agent/agent_test.go`
- **Approach:** Add failing or documenting tests for same-media start after a short feed ends, HTTP GET during null idle, and a blocked fake package fetch vs `tick`. Keep existing join tests green.
- **Execution note:** Add characterization coverage before modifying air start and streamer join.
- **Patterns to follow:** `internal/air/controller_test.go` pipe + `memTV`; `internal/stream/streamer_test.go` `keyChunk`; `internal/agent/agent_test.go` `fakeHub` and `a.now`.
- **Test scenarios:**
  - Same `StartReq` twice while feed still running: one `OpenWriter`, one `StartStream`.
  - After a tiny media file ends, a second `Start` with the same `MediaID` currently does not write a second file payload.
  - HTTP GET while only null packets are fanned out receives no body bytes before timeout.
  - Agent loop with a `fakeHub` package fetch delayed past `late_threshold` currently skips covering.
- **Verification:** New tests fail or document the stall; existing package tests still pass.

### U2. Feeder timeline from bytes actually written

- **Goal:** Channel PTS and pace follow the file that was played.
- **Requirements:** R1
- **Dependencies:** U1
- **Files:** `internal/feeder/feeder.go`, `internal/feeder/feeder_test.go`, `internal/mpegts/pts.go` if scan helpers need a last-written PTS
- **Approach:** Implements KTD4. Stop writing `NextPTS` from `max(duration, ptsDur)` before the read loop. After EOF, set `NextPTS` from the last patched PTS plus one frame step already used by scan (`+3600` ticks at 25 fps). Pace sleep uses the current file start, not a slot length shorter than the file. Keep 188-byte writes and CC/PTS/PCR patching.
- **Patterns to follow:** `TestFeedTimelineContinuesPTSAndCC`.
- **Test scenarios:**
  - File PTS span longer than the duration argument: all packets are written; `NextPTS` matches last written PTS plus one frame, not duration×90000 from the slot.
  - Two files in a row with `PaceMax`: second file first PTS continues from the first file end.
  - Realtime pace of a file longer than duration does not insert a sleep equal to the slot error after EOF.
- **Verification:** Feeder tests pass under `-race`.

### U3. Air channel replay, EOF hold, and joinable idle

- **Goal:** Same-media replay works; media switch waits for EOF; idle stays joinable.
- **Requirements:** R1, R2, R3, R4, R5, R6, R7, R8
- **Dependencies:** U2
- **Files:** `internal/air/controller.go`, `internal/air/controller_test.go`, `internal/agent/agent.go` only if `Start` must report hold vs started
- **Approach:** Implements KTD1, KTD2, KTD3. Track whether the feed goroutine is still inside `FeedFileDuration`. Second screen, same media, live feed: join without reopening. New covering key while the file is still feeding: hold the start until EOF, then reopen or switch on the existing writer. Do not return start success until that reopen or switch has begun. After EOF with viewers remaining: write repeating last GOP with timeline continuity instead of the 40 ms null ticker. `KindStop` of the last viewer still cancels and closes. Keep 100 priming nulls on first FIFO open. Join nulls of 100 packets on a live media switch may stay short; idle must not be null-only.
- **Execution note:** Implement air start identity test-first against U1 cases.
- **Patterns to follow:** media switch already waits `<-oldDone` and reuses the writer; `TestControllerTwoScreensShareOnePort`.
- **Test scenarios:**
  - Covers AE2. Second screen, same media, live feed: file open count stays 1.
  - Covers AE1. After EOF, same `MediaID` start writes file packets again.
  - Covers AE6. Same-media `KindStart` for a new covering key during a tail longer than the slot waits for EOF, then reopens.
  - Covers AE4. Different `MediaID` start during a still-feeding file waits until the first file ends, then switches.
  - Last viewer `Stop` during feed cancels without waiting for a later covering.
  - After EOF with a viewer still attached, written packets include a video PID, not only `0x1FFF`.
- **Verification:** Air tests pass; a pipe capture after EOF contains a keyframe-capable chunk.

### U4. Streamer join while the channel idles

- **Goal:** A new HTTP client on a covering channel receives bytes.
- **Requirements:** R7
- **Dependencies:** U3
- **Files:** `internal/stream/streamer.go`, `internal/stream/streamer_test.go`, `internal/mpegts/keyframe.go` only if idle GOP is not detected
- **Approach:** Keep wait-until-keyframe. Rely on U3 so idle is not null-only. Add a test that a client connecting during idle GOP repeat gets PAT/PMT and payload. Do not send a fake success body of nulls.
- **Patterns to follow:** `TestPortWaitsForKeyframe`.
- **Test scenarios:**
  - Covers AE3. Client connects while the source emits a repeating keyframe GOP: body is non-empty.
  - Client connects during a non-key prefix: still waits, then delivers from the keyframe.
- **Verification:** Streamer tests pass under `-race`.

### U5. Schedule tick independent of package fetch

- **Goal:** Covering starts inside `late_threshold` while Hub download runs.
- **Requirements:** R9, R10
- **Dependencies:** U3
- **Files:** `internal/agent/agent.go`, `internal/agent/agent_test.go`, `internal/schedule/timeline.go`, `internal/schedule/timeline_test.go`
- **Approach:** Implements KTD5, KTD7, and KTD8. Run `FetchPackage` and `FetchConfig` on their own goroutine; `tick` stays on schedule/cache wakes. Serialize promote with existing `promoteMu`. Late skip lives in `schedule.Commands`: a covering start delayed only because the station waited for EOF stays eligible after `late_threshold`. A joining screen still enqueues its play event after `StartStream`. A no-op start for a screen already on the same covering key does not enqueue again. Orientation before start stays, but must not be required to finish before a held EOF start is queued.
- **Patterns to follow:** `telemetryLoop` and `kickCache` already left the playback `select`.
- **Test scenarios:**
  - Covers AE5. Fake package fetch sleeps 3 s; covering `starts_at` with `late_threshold` 2 s still starts.
  - Fake config fetch sleeps 3 s; covering still starts inside a 2 s `late_threshold`.
  - Three abutting 10 s slots whose files last 10.80 s still start the third clip instead of `skip reason=late`.
  - Join of a second screen enqueues that screen's play event after `StartStream`.
  - A repeated `KindStart` for a screen already on the same covering key does not enqueue another play event.
  - Reopen after EOF enqueues a play event for the new `starts_at`.
- **Verification:** Agent tests pass under `-race`.

### U6. Optional precise v2 timing fields

- **Goal:** New agent can follow hub millisecond packing when those fields appear.
- **Requirements:** R11, R12
- **Dependencies:** U5
- **Files:** `internal/hub/client.go`, `internal/hub/client_test.go`, `internal/schedule/timeline.go`, `internal/schedule/timeline_test.go`, `internal/agent/agent.go`
- **Approach:** Implements KTD6. Decode optional `duration_ms` and `offset_ms`. If absent, keep integer seconds. Covering uses millisecond duration when present. `starts_at` parse already accepts RFC3339 fractions; keep `StartsAtRaw` as the key. Do not require the new fields.
- **Test scenarios:**
  - Package JSON with only integer fields still starts covering.
  - Package JSON with `duration_ms=10040` covers until start+10.040 s.
  - Unknown extra fields do not fail decode.
- **Verification:** Hub client and schedule tests pass. This unit can land after the station stall fix; it must land before relying on hub precise packing.

---

## Verification Contract

- `gofmt -l .` prints nothing.
- `go vet ./...`
- `go test -race -count=1 ./...`
- CI jobs lint, govulncheck, build, and `go test -race -count=1 ./...` in `.github/workflows/ci.yml`.
- After deploy to the test station: covering port `curl` returns TS bytes; same-media replay shows video packets; `journalctl` covering starts are not skipped solely because a poll was in flight.

## Definition of Done

- R1–R11 and R13 hold in tests named in U1–U5.
- R12 and U6 are required before relying on hub millisecond packing; the stall fix may ship without them.
- Abandoned experimental idle schemes are removed from the diff.
- v1 package, APK, and lab VLC path are untouched.
- Hub packing is not required for this plan to ship.

## Appendix

Single-pass behavior trace: `FeedFileDuration` already reads to EOF; covering ends at integer duration; same-media `Start` returns nil; `feedUntilDone` nulls starve keyframe join; `poll` shares the `tick` goroutine. Hold-for-join uses hub duration, not remaining file time.
