---
title: Station Schedule Loop Stalls - Plan
type: fix
date: 2026-12-25
artifact_contract: ce-unified-plan/v1
product_contract_source: ce-plan-bootstrap
execution: code
---

# Station Schedule Loop Stalls - Plan

**Target repo:** `mediateca-station`

## Goal Capsule

- **Objective:** Короткий covering-слот экрана не пропускается как `late`, пока соседний экран ждёт конец своего ролика или хаб принимает proof-of-play.
- **Means:** Цикл расписания считает команды и сразу возвращается; каждый экран исполняет свои команды отдельно; отправка `play_events` идёт своей горутиной (KTD1, KTD2, KTD5).
- **Authority:** Product Contract этого плана. Правила covering, `late_threshold` и EOF-hold одного канала остаются из `docs/plans/2026-12-24-1446-fix-station-playout-stalls-plan.md`.
- **Stop if:** правка требует сменить Hub API, отказаться от ожидания EOF на стыке роликов одного `stream_port`, или писать в FIFO вторым независимым writer.
- **Execution profile:** characterization tests on current `tick`/`drain` blocking, then the units below. Verify with `go test -race -count=1 ./...`.
- **Finish:** implementer ships the station change; deploy to the affected Voxel station is outside this plan.
- **Tail ownership:** station repo only.

---

## Product Contract

### Summary

Станция перестаёт опаздывать к covering из‑за соседнего экрана и из‑за синхронной отправки proof-of-play. Эфир по-прежнему стыкует ролики одного канала после EOF. Proof-of-play по-прежнему пишется только после фактического старта.

### Problem Frame

На `voxel@10.20.0.10` экран 34 пропускает слоты ~10 с с `skip reason=late`, пока экран 33 играет ролик 82.8 с. `duration_ms` пакета совпадает с длительностью файлов. `late_threshold` равен 2 с. Запись MPEG-TS в FIFO уже идёт в `launchFeed`. Цикл `loop` ждёт `tick`, а `tick` ждёт `air.Start`, который на стыке роликов ждёт EOF. Пока экран 33 держит этот wait ~16 с, новый тик экрана 34 не считается. После `tick` тот же цикл вызывает `drain`; `POST /api/agent/v1/play_events` с этой станции занимает секунды и иногда больше 10 с. Спека агента уже требует, чтобы ошибка отчёта не блокировала воспроизведение.

### Requirements

**Schedule loop**

- R1. Пока `apply` одного экрана ждёт EOF своего канала, HTTP плеера или иной долгий шаг, цикл расписания продолжает считать covering остальных экранов и ставит их команды.
- R2. Команды одного экрана исполняются по порядку. Следующий `KindStart` того же экрана по-прежнему ждёт EOF текущего файла этого канала.
- R3. Повторный тик не ставит второй `KindStart` того же covering key, пока первый ещё исполняется.
- R4. `KindStop` и смена covering, которые пришли пока экран ждёт EOF, прерывают это ожидание и применяются. Остановленный covering не открывает следующий файл после отмены.

**Proof-of-play**

- R5. `tick` и цикл расписания не ждут `POST /api/agent/v1/play_events`.
- R6. Очередь `events.jsonl`, played-set и ответы 201 / 401 / 404 / 422 / сеть сохраняют текущие правила. После 401 drain молчит до успешного poll config или package.
- R7. Play event по-прежнему ставится в очередь только после успешного фактического старта этого covering key.

**Compatibility**

- R8. Правила `schedule.Commands`, hold после EOF, `late_threshold`, формат логов `start`/`stop`/`skip` и Hub API не меняются.
- R9. Lab-путь без `air` сохраняет ту же изоляцию экранов и тот же асинхронный drain.

### Key Decisions

- **Keep EOF hold on one channel.** Стык роликов одного `stream_port` по-прежнему ждёт конец текущего файла. (session-settled: user-approved — chosen over cutting the wait: continuous MPEG-TS on that port.) Governs R2.
- **Do not add a second FIFO writer.** `launchFeed` уже пишет файл в своей горутине. Governs R2, R8.

### Actors

- A1. Station agent — schedule loop, per-screen apply, drain.
- A2. Hub — package covering and `play_events`.
- A3. Voxel player — HTTP start/stop on the television LAN.

### Key Flows

- F1. Sibling EOF wait. Screen 33 `KindStart` waits for EOF. Screen 34 covering `starts_at` arrives during that wait and is applied without waiting for screen 33.
- F2. Slow play-event POST. After a successful start the event is queued. Drain posts it off the schedule loop. The next covering of any screen still starts inside `late_threshold`.
- F3. Stop during hold. Covering ends or the package replaces the slot while `Start` waits for EOF. The wait ends, `Stop` runs, the cancelled start does not open the next file.

### Acceptance Examples

- AE1. Sibling covering during EOF hold. **Covers F1 / R1.** Given screen 7 `Start` held in a test hook and screen 8 covering `starts_at` with `late_threshold` 2 s, when the hold lasts 3 s, then screen 8 still starts.
- AE2. Drain does not stall covering. **Covers F2 / R5.** Given a queued play event whose POST sleeps 3 s, when the next covering `starts_at` arrives with `late_threshold` 2 s, then that covering still starts.
- AE3. Stop during hold. **Covers F3 / R4.** Given `Start` waiting for EOF and a later `KindStop` for that screen, when the stop is issued, then playback stops and the held start does not enqueue a play event.
- AE4. Duplicate covering start. **Covers R3.** Given covering already in flight, when `tick` runs again before `Start` returns, then `air.Start` for that covering key is called once.

### Success Criteria

- On a two-screen agent, a held `Start` on one screen does not cause the other screen to `skip reason=late`.
- A held play-event POST does not cause covering to `skip reason=late`.
- A covering start delayed only by EOF of the same screen may still fire after `late_threshold` under the existing hold rule.
- Existing air EOF-hold, play-event outcome, and package-fetch-off-loop tests stay green.

### Scope Boundaries

- Hub latency, package packing, and player decoder freezes stay outside this plan.
- `late_threshold` stays 2 s unless station config already overrides it.

#### Deferred to Follow-Up Work

- Making Hub `play_events` faster.
- Changing `heldFromPrevious` so a missed slot can still start after two covering keys have passed.

### Dependencies / Assumptions

- Typical sibling EOF wait on this fleet is on the order of the previous clip start lag, currently ~16 s for screen 33.
- Hub POST can exceed 10 s; drain timeout stays the existing Hub client timeout.
- Tests inject `fakeAir.startHold` and `fakeHub.postHold`.

### Sources / Research

- Live diagnosis 2026-12-25 on `10.20.0.10`: screen 34 `skip reason=late`; screen 33 start lag ~16 s; Hub config GET 3–19 s; play_events POST 1.4–25 s.
- `internal/agent/agent.go` `loop`, `tick`, `apply`, `drain`, `afterPoll`.
- `internal/air/controller.go` `Start` `waitFeed`; `launchFeed` already runs `feedUntilDone` in a goroutine.
- `docs/superpowers/specs/2026-10-03-station-agent-design.md` reporter rule: network error must not block playback.
- Prior plan `docs/plans/2026-12-24-1446-fix-station-playout-stalls-plan.md` moved package fetch off the tick select; drain and `wg.Wait` in `tick` stayed on the schedule path.

---

## Planning Contract

### Key Technical Decisions

- KTD1. **`tick` computes commands and does not wait for `apply`.** Each screen has one worker that runs that screen's commands in order. Instantiates R1, R2. (session-settled: user-approved — chosen over a second FIFO writer: feed is already asynchronous; the stall is `tick` waiting on `Start`.)
- KTD2. **A covering key stays in-flight from dispatch until `apply` finishes.** Later ticks skip a second `KindStart` for that key. Instantiates R3.
- KTD3. **A later `KindStop` or a different covering key cancels the in-flight start context for that screen.** `waitFeed` already returns on context cancel. After cancel, `Start` must not `replaceFeed`. Instantiates R4.
- KTD4. **`onScreen` and play-event enqueue still happen after successful `Start`.** Instantiates R7, R8.
- KTD5. **`drainLoop` owns Hub posts, same split as `telemetryLoop` and `pollLoop`.** Schedule `loop` and `afterPoll` only notify. `drainMu` still serializes posts. Instantiates R5, R6. (session-settled: user-approved — chosen over leaving `drain` on the schedule select: Hub POST currently exceeds `late_threshold`.)
- KTD6. **Failed drain retries on the next notify or the existing poll cadence, without spinning.** Instantiates R6.

### High-Level Technical Design

Schedule path after this plan:

```mermaid
flowchart TB
  wake[schedule / poll / cache wake] --> tick[tick computes Commands]
  tick --> q33[screen 33 worker]
  tick --> q34[screen 34 worker]
  tick --> ret[tick returns]
  q33 --> start33[Start may wait EOF]
  q34 --> start34[Start covering]
  start34 --> enqueue[Enqueue play event]
  enqueue --> drainGo[drainLoop posts Hub]
```

In-flight covering on one screen:

```mermaid
sequenceDiagram
  participant Tick as tick
  participant Worker as screen worker
  participant Air as air.Start
  Tick->>Worker: KindStart covering A
  Tick-->>Tick: return
  Worker->>Air: waitFeed EOF
  Tick->>Worker: later KindStop
  Worker->>Air: cancel start context
  Air-->>Worker: waitFeed returns
  Worker->>Air: Stop
```

### Assumptions

- One worker per `screen_id` is enough; two screens never share apply order.
- Cancelling the start context is sufficient to leave `waitFeed`; `air.Stop` still tears the channel down when Stop is the new intent.
- Existing tests that call `tick` and immediately assert `Played` or start counts will wait for the screen worker.

### Sequencing

U1 characterization, then U2 drain off-loop, then U3 per-screen workers and in-flight/cancel, then U4 README. U2 can land without U3; U3 must not reintroduce drain onto the schedule loop.

### Risks

- Returning from `tick` before `Start` finishes can double-start without KTD2.
- Queueing `KindStop` behind a waiting `KindStart` deadlocks unless KTD3 cancels the wait.
- Tests that treat `tick` as synchronous will flake until they wait for workers.
- `afterPoll` currently calls `drain` inline; leaving that call would still stall command poll on a slow POST.

---

## Implementation Units

### U1. Characterization of loop stalls

- **Goal:** Lock the current blocking of sibling covering and drain before changing the loop.
- **Requirements:** R1, R5
- **Dependencies:** none
- **Files:** `internal/agent/agent_test.go`
- **Approach:** Add tests that document today's stall: a held `Start` on one screen delays a later covering of another screen across loop wakes; a held `PostPlayEvent` delays the next covering. Keep `TestTickBlockedStartDoesNotDelaySiblingScreen` as the current parallel-apply proof inside one `tick`.
- **Execution note:** Add characterization coverage before moving drain or `tick` wait.
- **Patterns to follow:** `TestLoopPackageFetchPastLateThresholdStartsCovering`; `fakeAir.startHold`; `fakeHub.postHold`.
- **Test scenarios:**
  - Two screens, screen 7 `Start` held longer than screen 8 `late_threshold`: screen 8 covering that becomes due during the hold is currently late or unstarted until the hold ends.
  - Loop with `postHold` sleeping past `late_threshold`: the next covering currently misses the late window.
- **Verification:** New tests fail or document the stall; existing agent tests still pass.

### U2. Proof-of-play drain off the schedule loop

- **Goal:** Hub POST of play events no longer holds `tick` or covering.
- **Requirements:** R5, R6, R7
- **Dependencies:** U1
- **Files:** `internal/agent/agent.go`, `internal/agent/agent_test.go`
- **Approach:** Implements KTD5 and KTD6. Start `drainLoop` beside `telemetryLoop` and `pollLoop`. After `Enqueue`, notify drain. `loop` and `afterPoll` notify instead of calling `drain` inline. Keep `drain` body, `drainMu`, pause-on-401, and outcome handling. On retryable failure wait for the next notify or poll wake. `loop` shutdown waits for the drain goroutine the same way it waits for poll.
- **Patterns to follow:** `telemetryLoop`, `pollNotify`, `TestConcurrentDrainPostsEachEventOnce`.
- **Test scenarios:**
  - Covers AE2. `postHold` sleeps 3 s; covering with `late_threshold` 2 s still starts.
  - Successful start still enqueues one play event; drain posts it once.
  - HTTP 401 pauses drain until a later successful poll; playback continues.
  - Concurrent drain still posts each queued event once.
  - `afterPoll` on package error still eventually posts a queued event without blocking the schedule loop.
- **Verification:** Agent drain and loop tests pass under `-race`.

### U3. Per-screen apply without waiting in tick

- **Goal:** Covering of one screen proceeds while another screen waits for EOF.
- **Requirements:** R1, R2, R3, R4, R8, R9
- **Dependencies:** U2
- **Files:** `internal/agent/agent.go`, `internal/agent/agent_test.go`, `internal/air/controller.go`, `internal/air/controller_test.go`
- **Approach:** Implements KTD1, KTD2, KTD3, and KTD4. `tick` still takes `promoteMu`, computes `schedule.Commands`, then hands each screen's commands to that screen's worker and returns. One worker per screen applies commands serially. Record the covering key as in-flight before dispatch; clear it when that start finishes or is cancelled. A later tick that sees the same in-flight key does not dispatch another `KindStart`. A later `KindStop` or a different covering key cancels the in-flight start context. Pass that context into `air.Start` so `waitFeed` returns; if the context is cancelled, `Start` returns without `replaceFeed`. `fakeAir.Start` honors that context so AE3 can cancel a hold. `onScreen` and `Enqueue` stay after successful `Start`. Lab path without `air` uses the same workers around `player.Start`. Update tests that assumed `tick` returns only after `Start`. Shutdown cancels workers after the loop context ends.
- **Execution note:** Prove AE1 and AE3 with failing tests before removing `wg.Wait` from `tick`.
- **Patterns to follow:** current per-screen goroutine inside `tick`; `waitFeed` already selects on `ctx.Done()`; `TestPromotePackageWhileAirStartBlocks`.
- **Test scenarios:**
  - Covers AE1. Screen 7 `Start` held 3 s; screen 8 covering due during the hold starts inside 2 s.
  - Covers AE4. Two ticks while covering start is held produce one `air.Start` for that key.
  - Covers AE3. `KindStop` during held `Start` stops the screen; no play event for the cancelled start.
  - Same-screen abutting clips still wait for EOF before the next file opens.
  - `tick` returns while `fakeAir.startHold` is still blocking.
  - Existing two-screen join still records both play events after both starts finish.
  - Lab `player.Start` hold on one serial does not delay the other serial.
- **Verification:** Agent and air tests pass under `-race`. A held sibling start no longer delays the other screen's later covering.

### U4. Operator log note

- **Goal:** Journal readers know covering can start while another screen or drain is busy.
- **Requirements:** R8
- **Dependencies:** U3
- **Files:** `README.md`
- **Approach:** Keep the existing `skip` / `hub token rejected` paragraph. Add one sentence that play-event POST and a sibling screen's EOF wait do not pause covering of other screens.
- **Test expectation:** none -- documentation only.
- **Verification:** README Logs section still names `reason=late` and states the new non-blocking drain/sibling behavior.

---

## Verification Contract

- `gofmt -l .` prints nothing.
- `go vet ./...`
- `go test -race -count=1 ./...`
- CI jobs lint, govulncheck, build, and `go test -race -count=1 ./...` in `.github/workflows/ci.yml`.
- After deploy to `voxel@10.20.0.10`: `journalctl -u mediateca-station` no longer shows screen 34 `skip reason=late` immediately after a screen 33 `start` or a slow Hub POST. Screen 33 may still start ~16 s after its own `starts_at` because that channel waits for its previous EOF. Screen 34 may still start after its own previous EOF when that hold applies.

## Definition of Done

- R1–R9 hold in tests named in U1–U3.
- Abandoned experimental worker or drain schemes are removed from the diff.
- Hub API, APK, FIFO writer count, and `late_threshold` default are untouched.
- U4 README note is present.

## Appendix

Single-pass behavior trace: `launchFeed` already writes FIFO off `Start`; `Start` waits `waitFeed` before `replaceFeed`; `tick` `wg.Wait` waits every screen `apply`; `loop` then `drain` posts play events; `WakeAt` retries unplayed covering every 200 ms, so an async `tick` without an in-flight key would dispatch duplicate starts; `waitFeed` uses the apply context, so `KindStop` queued behind `Start` cannot cancel the wait unless Stop preempts that context.
