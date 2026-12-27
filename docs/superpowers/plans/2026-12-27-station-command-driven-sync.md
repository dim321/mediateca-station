# Station Command-Driven Sync — Agent Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Агент больше не ходит на хаб за config, package, telemetry и play_events по таймеру: раз в минуту ±15 с читает очередь команд и выполняет `report_telemetry`, `sync_package`, `flush_play_events`.

**Architecture:** `pollLoop` становится command poll. Config приносит `time_zone` и `operating_hours`. Кеш днём качает только сегодняшний `for_date`; ночью — весь wanted-набор. Холодный старт без `package.json` один раз сам тянет config и package.

**Tech Stack:** Go, существующие `internal/agent`, `internal/hub`, `internal/cache`. CI: `gofmt`, `go vet`, `golangci-lint`, `go test`.

**Spec:** `docs/superpowers/specs/2026-12-26-station-command-driven-sync-design.md`

**Hub plan:** `mediateca-broadcast/docs/superpowers/plans/2026-12-27-station-command-driven-sync.md`. JSON config должен уже отдавать новые поля, иначе агент останется в quiet при неизвестных часах.

## Global Constraints

- Единственный автоматический вызов хаба: `GET /api/agent/v1/commands`.
- Интервал: `60s + uniform[-15s, +15s]` (на практике 45–75 с). Не использовать yaml `poll_interval` для этого цикла.
- 401 по-прежнему ставит `reportPaused` и останавливает poll/команды.
- Package JSON и `POST /api/agent/v1/play_events` не менять.
- `sync_package` ack после записи JSON; скачивание клипов после ack.
- Днём качать только entries с `for_date` = сегодня в `time_zone`. `keep` по-прежнему содержит все media id пакета, чтобы ночные файлы не удалялись.
- Ночь: после закрытия последнего окна локального дня качать все missing wanted files без отдельной команды.
- Неизвестные часы (нет config): тишина, кроме одноразового cold start.
- Экранные команды не менять.
- Не больше двух загрузок сразу — текущий cache limit.

## File map

| Path | Responsibility |
| --- | --- |
| `internal/hub/client.go` | Поля `Config.TimeZone`, `Config.OperatingHours`. |
| `internal/hours/hours.go` | Open window / night по config. |
| `internal/hours/hours_test.go` | Окна, пауза, ночь, пустые часы. |
| `internal/agent/agent.go` | Quiet poll, jitter, команды, cache filter, cold start. |
| `internal/agent/agent_test.go` | Обновить тесты, которые ждут telemetry/package poll. |
| `internal/agent/sync_commands_test.go` | Новые команды, quiet poll, cache dates. |
| `internal/commands/executor.go` | Не трогать экранный executor; станционные типы обрабатывает agent. |

---

### Task 1: Hours helper

**Files:**
- Create: `internal/hours/hours.go`
- Create: `internal/hours/hours_test.go`
- Modify: `internal/hub/client.go`

**Interfaces:**
- Produces: `hub.Config.TimeZone string`, `hub.Config.OperatingHours map[string][]hub.HoursWindow`
- Produces: `hours.OpenAt(tz string, raw map[string][]hub.HoursWindow, now time.Time) bool`
- Produces: `hours.NightStarted(...) bool`
- Empty hours: `OpenAt` false, `NightStarted` false

- [ ] **Step 1: Write the failing test**

```go
package hours

func TestOpenAtInsideMondayWindow(t *testing.T) {
	raw := map[string][]hub.HoursWindow{
		"mon": {{Start: "09:00", End: "18:00"}},
	}
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	if !OpenAt("UTC", raw, now) {
		t.Fatal("expected open")
	}
}

func TestGapIsQuietNotNight(t *testing.T) {
	raw := map[string][]hub.HoursWindow{
		"mon": {{Start: "09:00", End: "13:00"}, {Start: "14:00", End: "18:00"}},
	}
	now := time.Date(2026, 12, 28, 13, 30, 0, 0, time.UTC)
	if OpenAt("UTC", raw, now) {
		t.Fatal("gap must be closed")
	}
	if NightStarted("UTC", raw, now) {
		t.Fatal("gap is not night")
	}
}

func TestNightStartsAtLastClose(t *testing.T) {
	raw := map[string][]hub.HoursWindow{
		"mon": {{Start: "09:00", End: "18:00"}},
	}
	now := time.Date(2026, 12, 28, 18, 0, 0, 0, time.UTC)
	if !NightStarted("UTC", raw, now) {
		t.Fatal("expected night")
	}
}
```

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/hours -count=1`

Expected: FAIL, package or functions missing.

- [ ] **Step 3: Implement types and helper**

In `internal/hub/client.go`:

```go
type HoursWindow struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

type Config struct {
	StationID         int                      `json:"station_id"`
	OfflineCacheHours int                      `json:"offline_cache_hours"`
	TimeZone          string                   `json:"time_zone"`
	OperatingHours    map[string][]HoursWindow `json:"operating_hours"`
	Screens           []Screen                 `json:"screens"`
	TVMonitor         *TVMonitor               `json:"tv_monitor"`
}
```

`internal/hours/hours.go`: load `time.LoadLocation(tz)` (fallback UTC if empty), convert `now`, weekday to `mon`..`sun`, parse `HH:MM` on that local date. `OpenAt`: any window with `start <= local < end`. `NightStarted`: false if no windows in the whole map; true if today has no windows; true if local `>=` last end.

- [ ] **Step 4: Run test to verify it passes**

Run: `go test ./internal/hours ./internal/hub -count=1`

Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/hours internal/hub/client.go
git commit -m "Parse location hours from hub config"
```

---

### Task 2: Quiet command poll with jitter

**Files:**
- Modify: `internal/agent/agent.go`
- Modify: `internal/agent/agent_test.go`
- Create: `internal/agent/sync_commands_test.go`

**Interfaces:**
- Consumes: hours helpers from Task 1
- Produces: `commandPollDelay() time.Duration` in `[45s, 75s]`
- `pollLoop` calls only `FetchCommands`
- `loop` does not start `telemetryLoop`
- `drainLoop` does not POST play events on its own; local enqueue stays
- Cold start: if `loadDisk` left `pkg == nil`, one `syncPackage`

- [ ] **Step 1: Write the failing tests**

```go
func TestCommandPollDelayStaysWithinJitter(t *testing.T) {
	for i := 0; i < 200; i++ {
		d := commandPollDelay()
		if d < 45*time.Second || d > 75*time.Second {
			t.Fatalf("delay=%s", d)
		}
	}
}

func TestWorkingHoursPollHitsOnlyCommands(t *testing.T) {
	// fakeHub counts FetchConfig, FetchPackage, PostTelemetry, PostPlayEvent, FetchCommands
	// seed disk package+config with hours open at frozen now
	// run pollOnce / command poll
	// FetchCommands >= 1; others == 0
}
```

Update existing tests that required telemetry posts during startup (`telemetry posts=%d during startup reconcile`) — they must now expect 0 automatic posts.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/agent -count=1 -timeout 60s`

Expected: FAIL on delay helper or extra hub calls.

- [ ] **Step 3: Change the loop**

```go
func commandPollDelay() time.Duration {
	jitter := time.Duration(rand.Intn(31)-15) * time.Second
	return 60*time.Second + jitter
}
```

Use `math/rand/v2` or `rand.Intn`. Do not use `PollInterval` for hub command poll.

`pollLoop`:

```go
func (a *Agent) pollLoop(ctx context.Context) {
	a.coldStartIfNeeded(ctx)
	a.pollCommands(ctx)
	for {
		timer := time.NewTimer(commandPollDelay())
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			if a.isReportPaused() {
				continue
			}
			a.pollCommands(ctx)
			a.maybeNightCache(ctx)
		}
	}
}
```

Remove `go a.telemetryLoop(ctx)` from `loop`. Keep `drainLoop` only as a local waiter if something still notifies it; `drain` must return immediately unless a flush is in progress. Simplest: `notifyDrain` no longer POSTs; `flush_play_events` calls `drain`.

`afterPoll` currently calls `pollCommands` after package fetch — package fetch is gone from the timer, so `poll` of config+package must not run on the timer. Keep `poll` function for `sync_package` and cold start.

`coldStartIfNeeded`: if `currentPackage()==nil && currentPending()==nil`, call the same path as `sync_package` once.

`maybeNightCache`: if config hours say `NightStarted`, `kickCache`.

- [ ] **Step 4: Run agent tests**

Run: `go test ./internal/agent -count=1 -timeout 120s`

Expected: PASS after updating obsolete telemetry/poll expectations.

- [ ] **Step 5: Commit**

```bash
git add internal/agent
git commit -m "Poll only the hub command queue with jitter"
```

---

### Task 3: Execute the three station commands

**Files:**
- Modify: `internal/agent/agent.go` (`runCommands`)
- Modify: `internal/agent/sync_commands_test.go`

**Interfaces:**
- `report_telemetry` → `postTelemetry`; ack ok iff POST succeeds
- `sync_package` → existing config+package accept path; ack ok iff config stored and package accepted or 304
- `flush_play_events` → `drain`; ack ok iff queue empty
- Failure: `OK: false`, previous package stays

- [ ] **Step 1: Write the failing tests**

```go
func TestReportTelemetryCommandPostsOnce(t *testing.T) {
	// queue one report_telemetry, pollCommands, expect telemetryPosts==1 and result OK
}

func TestSyncPackageCommandFetchesConfigAndPackage(t *testing.T) {
	// expect FetchConfig and FetchPackage counts increase, command OK
}

func TestFlushPlayEventsDrainsQueue(t *testing.T) {
	// enqueue a play event locally, command flushes, PostPlayEvent called
}
```

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/agent -count=1 -run 'TestReportTelemetryCommand|TestSyncPackageCommand|TestFlushPlayEvents'`

Expected: FAIL, unknown command type currently returns executor failure.

- [ ] **Step 3: Handle types in `runCommands` before the screen executor**

```go
switch cmd.Type {
case "fetch_screens":
	// existing
case "report_telemetry":
	results = append(results, a.runReportTelemetry(ctx, cmd))
	continue
case "sync_package":
	results = append(results, a.runSyncPackage(ctx, cmd))
	continue
case "flush_play_events":
	results = append(results, a.runFlushPlayEvents(ctx, cmd))
	continue
}
```

`runSyncPackage` reuses `FetchConfig` + `storeConfig` + `FetchPackage` + `acceptPackage` + `kickCache`. Do not wait for downloads.

401 still `pauseToken`.

- [ ] **Step 4: Pass tests**

Run: `go test ./internal/agent -count=1 -timeout 120s`

Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/agent
git commit -m "Run telemetry, package sync, and play-event flush commands"
```

---

### Task 4: Day cache is today-only; night fills the rest

**Files:**
- Modify: `internal/agent/agent.go` (`runCachePass`, `mediaItemsOf` or a dated variant)
- Modify: `internal/agent/sync_commands_test.go`

**Interfaces:**
- `mediaItemsForCache(pkg, today, night bool)`  
  - always `keep` = all complete media ids  
  - download set: night → all wanted; day → entries whose `ForDate == today` (`YYYY-MM-DD` in config TZ)
- Missing `ForDate` on an entry: treat as today (safe for air)

- [ ] **Step 1: Write the failing test**

```go
func TestDayCacheSkipsTomorrowMedia(t *testing.T) {
	// package with two entries: today media 1, tomorrow media 2
	// hours open, kickCache, wait idle
	// media 1 downloaded, media 2 not requested
}

func TestNightCacheDownloadsTomorrowMedia(t *testing.T) {
	// hours closed, maybeNightCache / kickCache
	// media 2 requested
}
```

Use the existing fake media HTTP server pattern from `agent_test.go`.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/agent -count=1 -run 'TestDayCacheSkipsTomorrowMedia|TestNightCacheDownloadsTomorrowMedia'`

Expected: FAIL, tomorrow file downloaded during the day.

- [ ] **Step 3: Filter download set, not keep set**

In `runCachePass`, compute `night := a.nightNow()`. Build `keep` from all items as today. Build `items` from dated entries allowed now. Call `ReconcileKeep` with filtered `items` and full `keep`.

If `ReconcileKeep` deletes anything not in `keep` only, filtering `items` is enough. Read `internal/cache/cache.go` `ReconcileKeep` and keep that contract.

- [ ] **Step 4: Pass tests**

Run: `go test ./internal/agent ./internal/cache -count=1 -timeout 120s`

Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add internal/agent
git commit -m "Download today's clips by day and the rest at night"
```

---

### Task 5: Full Go CI

- [ ] **Step 1: Format and test**

```bash
gofmt -l .
go vet ./...
go test -race -count=1 ./...
```

Expected: gofmt prints nothing; vet and tests pass.

- [ ] **Step 2: Commit leftover test fixes if needed**

```bash
git add -u
git commit -m "Fix command-driven poll test regressions"
```

Skip if clean.

## Spec coverage

| Spec requirement | Task |
| --- | --- |
| Hours from config | 1 |
| Command poll 60s ±15s, no auto telemetry/package/play_events | 2 |
| Cold start once | 2 |
| Three new commands | 3 |
| Day today-only cache, night full cache | 4 |
| Screen commands and 401 | 2, 3, 5 |

## Execution

Implement on `cursor/station-command-driven-sync-ce6c` in `mediateca-station` after or in parallel with the hub plan. Agent config parse must accept missing new fields from an old hub (`TimeZone==""` → quiet).
