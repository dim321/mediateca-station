# Station smooth playout Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Эфир Voxel APK 1.1.11 идёт без рывков на стыке роликов, без дыр в GOP и без зависания при входе клиента, автопереподключении плеера или короткой паузе между клипами. Станция управляет ТВ командами HTTP API плеера.

**Architecture:** Алгоритмы Voxel engine 4.9 переносятся в бинарник станции, без vendoring `stream_project`. Нормализация MPEG-TS живёт в `internal/mpegts`. `air.Controller` держит timeline канала на `stream_port`. `feeder` пишет только целые 188-байтные пакеты с патчем PTS/DTS/PCR/CC. `internal/stream` отдаёт клиенту поток с keyframe и закрывает отстающего клиента вместо drop-oldest. Плеер на ТВ — `deploy/voxel-release-1.1.11.apk` с libVLC; станция вызывает его API на `:8989`. Hub `starts_at` / `duration` остаются расписанием и proof-of-play.

**Tech Stack:** Go 1.26 (`go.mod`), stdlib MPEG-TS, HTTP API Voxel Media Stream 1.1.11, существующие пакеты `internal/feeder`, `internal/air`, `internal/stream`, `internal/voxel`, `internal/tv`, `internal/config`.

## Player facts that change the plan

Источник команд: `/home/dim/Downloads/API (1).md`. Источник бинарника: `deploy/voxel-release-1.1.11.apk`.

Проверено по APK:

| | `deploy/voxel-debug.apk` сейчас в install | `deploy/voxel-release-1.1.11.apk` |
| --- | --- | --- |
| versionName | `1.0.0` | `1.1.11` |
| `/api/health` | есть | есть, `"version":"1.1.11"` |
| `/api/status`, `start_stream`, `restart_stream`, `stop`, `restart`, `sleep` | есть | есть |
| `/api/set_orientation`, `get_orientation` | нет | есть |
| `/api/set_volume`, `get_volume` | нет | есть |
| libVLC cache | `--network-caching=300` | `:network-caching=1500`, `:file-caching=1500` |
| ABI | arm64-v8a, armeabi-v7a | arm64-v8a, armeabi-v7a |

Поведение 1.1.11, которое станция обязана учитывать:

- База: `http://<tv-ip>:8989`. Параметры только в query. JSON body игнорируется. `GET` и `POST` равнозначны. Ответ JSON. Успех `200`, ошибка параметров `400`, неизвестный путь `404`, `sleep` всегда `501`.
- Клиент HTTP станции ставит `Connection: close` и не использует keep-alive: агент плеера работает так же.
- `url` в `start_stream` передаётся URL-encoded. Текущий `url.Values` это уже делает.
- `start_stream` асинхронный: `{"ok":true}` приходит до первого кадра. После вызова станция опрашивает `/api/status`, пока `playing=true` или не истечёт wait.
- Если activity не запущена, `start_stream` сам поднимает `MainActivity`. ADB `am start` остаётся запасным путём, когда `:8989` не отвечает.
- При обрыве HTTP TS плеер сам переподключается через `3000` мс, до `100` попыток. В это время `status.playing` может быть `false`, а `url` остаётся URL потока.
- `restart_stream` пересоздаёт плеер на сохранённых `url`/`buffer_ms`.
- `restart` перезапускает процесс приложения; ответ может оборваться; через 2–4 с плеер поднимается сам.
- `/api/sleep` не использовать: `501`. Сон экрана остаётся `adb shell input keyevent 26`.
- Ориентация плеера — код `0..3`. Hub `landscape` → `0`, `portrait` → `1`. Коды `2` и `3` станция не шлёт, пока Hub их не отдаёт.
- В `start_stream` передавать `orientation`, чтобы первый кадр уже был повёрнут. Смена ориентации без смены ролика — `set_orientation`.
- `volume` в air start не передавать: Hub не задаёт громкость, системную громкость ТВ станция сама не крутит. Методы `set_volume`/`get_volume` входят в клиент API; Hub-команды громкости в этот план не добавлять.
- Дефолт APK `buffer_ms=300`. Для 1.1.11 станция передаёт `1500`, вровень с `:network-caching=1500`.
- Текущий репозиторный `voxel-debug.apk` 1.0.0 этот набор команд не поддерживает. План рассчитан на 1.1.11.

Сейчас станция вызывает только `status` / `start_stream?url&buffer_ms` / `restart_stream` / `stop`, ставит `buffer_ms=300`, крутит ориентацию через ADB `settings`/`wm`, health при `playing=false` сразу делает recover. Это расходится с API 1.1.11.

## Global Constraints

- Репозиторий Voxel engine 4.9 в дерево станции не копировать. Модуль остаётся `mediateca-station`.
- Production-путь: `stream_backend: builtin`. Правки feeder действуют и для `voxel_bin`.
- Непрерывный loop `playlist_player` не переносить. Старт и стоп ролика задаёт Hub.
- Размер TS-пакета: 188 байт. Дефолт `chunk_size` остаётся `18800`.
- Стартовый PTS канала: `90000` (1 с).
- Дефолт `stream_buffer_ms` и `air_buffer_ms`: `1500`. Диапазон конфига: `500`–`1500`.
- TCP send buffer на HTTP-клиента streamer: `256 * 1024` байт.
- Целевой APK: `deploy/voxel-release-1.1.11.apk`, пакет `com.voxel.mediastream`.
- Команды плеера только из API 1.1.11. `/api/sleep` не вызывать.
- H.264 IDR / `random_access_indicator` — детект keyframe. HEVC в этот план не входит.
- Lab-путь VLC/`httpmedia` не менять.
- Коммиты делать только если оператор отдельно попросит.

## File map

| Path | Responsibility |
| --- | --- |
| Modify: `deploy/install-stations.sh` | Источник APK `deploy/voxel-release-1.1.11.apk`; YAML buffer `1500`. |
| Modify: `deploy/install-stations_test.sh` | Новый путь APK и ключи buffer. |
| Keep in repo: `deploy/voxel-release-1.1.11.apk` | Целевой плеер 1.1.11. Старый `voxel-debug.apk` install больше не копирует. |
| Modify: `internal/tv/agent.go` | Полный клиент API `:8989`: health, status, start с orientation/buffer, restart_stream, stop, restart, orientation, volume. |
| Modify: `internal/tv/agent_test.go` | Query, JSON, `Connection: close`, коды 400/501. |
| Modify: `internal/tv/activity.go` | Сначала API `start_stream`; ADB launch только если агент молчит. |
| Modify: `internal/tv/activity_test.go` | Порядок вызовов API/ADB. |
| Modify: `internal/air/controller.go` | Timeline канала; `StartStream` с buffer 1500 и orientation. |
| Modify: `internal/health/watcher.go` | Не рестартить плеер во время его 3 с reconnect. |
| Modify: `internal/agent/agent.go` | Health через `/api/health`+`/api/status`; orientation через API; recover с учётом reconnect. |
| Create: `internal/mpegts/*.go` | Разбор TS, PTS, Patcher, keyframe. |
| Modify: `internal/feeder/feeder.go` | 188, патч, PTS pacing. |
| Modify: `internal/stream/streamer.go` | Keyframe join, очередь по времени, TCP limits. |
| Modify: `internal/config/config.go` | `stream_buffer_ms`, `air_buffer_ms`, default 1500. |
| Modify: `internal/commands/executor.go` | `start_stream` default buffer 1500; optional `orientation`. `sleep` остаётся ADB. |
| Modify: `README.md`, `docs/station-third-party-software.md` | APK 1.1.11 и используемые endpoint. |

Порядок: сначала APK и клиент API, затем mpegts/feeder/air/stream, затем health/reconnect.

---

### Task 1: Ship player 1.1.11 and switch install source

**Files:**
- Keep: `deploy/voxel-release-1.1.11.apk`
- Modify: `deploy/install-stations.sh`
- Modify: `deploy/install-stations_test.sh`
- Modify: `README.md`
- Modify: `docs/station-third-party-software.md`

**Interfaces:**
- Produces: `REPO_VOXEL_APK_REL=deploy/voxel-release-1.1.11.apk`
- Device path may stay `/home/voxel/apk/voxel-debug.apk` only if `voxel_apk` в YAML не меняем. Предпочтение: `DEFAULT_VOXEL_APK=/home/voxel/apk/voxel-mediastream.apk`, `voxel_apk` в `render_config` указывает на этот путь. Повторный install с `-f` кладёт 1.1.11 поверх.

- [ ] **Step 1: Write failing install tests**

`require_repo_apk` ищет `deploy/voxel-release-1.1.11.apk`. `render_config` содержит новый `voxel_apk`. Старый тест на `deploy/voxel-debug.apk` обновить.

- [ ] **Step 2: Run test to verify it fails**

Run: `sh deploy/install-stations_test.sh`
Expected: FAIL на старом пути APK.

- [ ] **Step 3: Point install at 1.1.11**

Не удалять `voxel-debug.apk` в этой задаче, если оператор не просил: install его просто больше не берёт. На ТВ `fetch_screens` ставит APK только если `com.voxel.mediastream` отсутствует. Чтобы обновить уже стоящий 1.0.0, `ensure_app`/`install_apk` должны уметь поставить 1.1.11 поверх. В `EnsurePackageInstalled` для production ориентироваться на версию: если `/api/health` вернул не `1.1.11`, выполнить `adb install -r`.

- [ ] **Step 4: Run install tests**

Run: `sh deploy/install-stations_test.sh`
Expected: `ok`

---

### Task 2: Station client for Voxel player API 1.1.11

**Files:**
- Modify: `internal/tv/agent.go`
- Modify: `internal/tv/agent_test.go`
- Modify: `internal/tv/activity.go`
- Modify: `internal/tv/activity_test.go`
- Modify: `internal/commands/executor.go`
- Modify: `internal/commands/executor_test.go`

**Interfaces:**
- Produces:
  - `type Health struct { App string; Version string; OK bool }`
  - `type Status struct { Playing bool; URL string; BufferMs int; Orientation int; Volume int }`
  - `func (a *Agent) Health(ctx) (Health, error)` → `GET /api/health`
  - `func (a *Agent) Status(ctx) (Status, error)` → `GET /api/status`
  - `func (a *Agent) StartStream(ctx, streamURL string, bufferMs int, orientation *int) error` → `POST /api/start_stream?url=&buffer_ms=&orientation=`
  - `func (a *Agent) RestartStream(ctx) error`
  - `func (a *Agent) Stop(ctx) error`
  - `func (a *Agent) RestartApp(ctx) error` → `POST /api/restart`
  - `func (a *Agent) SetOrientation(ctx, code int) error`
  - `func (a *Agent) GetOrientation(ctx) (int, error)`
  - `func (a *Agent) SetVolume(ctx, volume int) error`
  - `func (a *Agent) GetVolume(ctx) (int, error)`
  - HTTP transport: `DisableKeepAlives: true`, timeout 5s
  - Каждый ответ `>=300` становится ошибкой с телом JSON

`orientation == nil` в `StartStream` значит параметр не передавать.

- [ ] **Step 1: Write failing tests**

1. `StartStream` кодирует URL и шлёт `buffer_ms=1500&orientation=1`.
2. `Health` разбирает `{"app":"voxel-media-stream","version":"1.1.11","ok":true}`.
3. `Status` читает `orientation` и `volume`.
4. `SetOrientation(1)` бьёт `/api/set_orientation?orientation=1`. Код `4` на стороне клиента станции даже не отправляется: локальная ошибка до HTTP.
5. `RestartApp` вызывает `/api/restart`. Обрыв соединения после запроса не считать провалом, если это EOF/`connection reset`: API предупреждает, что ответ может оборваться.
6. Запрос `/api/sleep` клиент станции не делает.
7. `ScreenPlayer.open` сначала вызывает `Health`/`StartStream`. ADB `LaunchPlayback` только если `/api/health` недоступен.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/tv ./internal/commands -count=1`
Expected: FAIL

- [ ] **Step 3: Implement API client and player open path**

`activityUp` больше не опирается только на непустой `status.url`: сначала `/api/health` с `ok=true`. Пустой URL при живом агенте значит activity можно поднять самим `start_stream`.

После `start_stream` ждать `status.playing==true` до 5 с шагом 200 мс. Если за wait `playing` так и не стал true, вернуть ошибку `player did not start`.

Hub `start_stream` default `buffer_ms=1500`. Если Hub прислал `orientation` `0..3`, пробросить в APK. Иначе брать код из Hub screen orientation.

`sleep` executor оставить на `dev.Sleep`. Не вызывать `/api/sleep`.

- [ ] **Step 4: Run tests**

Run: `go test ./internal/tv ./internal/commands -count=1`
Expected: PASS

---

### Task 3: Orientation, health recover, reconnect grace

**Files:**
- Modify: `internal/agent/agent.go`
- Modify: `internal/agent/agent_test.go`
- Modify: `internal/health/watcher.go`
- Modify: `internal/health/watcher_test.go`
- Modify: `internal/tv/activity.go`

**Interfaces:**
- Consumes: `Agent.Health`, `Agent.SetOrientation`, `Agent.StartStream(..., orientation)`, `Agent.RestartApp`
- Produces:
  - `func voxelOrientationCode(hub string) (int, bool)` : landscape/empty → 0, portrait → 1
  - Health recover не вызывает `restart_stream`, если `playing=false` и `url` не пустой меньше 5 с — плеер сам переподключается через 3 с
  - Если после grace `playing` всё ещё false, `start_stream` на channel URL с buffer/orientation; если агент жив, но плеер завис — `/api/restart`

- [ ] **Step 1: Write failing tests**

1. Hub `portrait` даёт `set_orientation?orientation=1` или `start_stream` с `orientation=1`.
2. Повторный tick ориентации при уже выставленном коде не шлёт ADB `settings put system user_rotation` как основной путь.
3. Watcher: `playing=false`, `url` задан, с прошлого status прошло 2 с → restart нет.
4. Watcher: `playing=false`, `url` задан, прошло 6 с → recover есть.
5. `/api/health` version пишется в лог экрана при первом успешном health; в Hub telemetry отдельное поле не добавлять.

ADB `SetDisplayOrientation` оставить только как fallback, если `set_orientation` вернул ошибку транспорта или 404 на старом APK. На 1.1.11 основной путь — API плеера.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/health ./internal/agent ./internal/tv -count=1`
Expected: FAIL

- [ ] **Step 3: Implement orientation and recover policy**

`applyScreenOrientations` вызывает `Agent.SetOrientation`. `KindStart` передаёт orientation в `start_stream`.

`health.TvStatus` расширить полями `URL` и `Playing`. Recover:

1. Если агент не отвечает — ADB launch + `start_stream`.
2. Если агент отвечает и `url` пустой — `start_stream`.
3. Если `url` есть и `playing=false` — подождать reconnect grace 5 с, затем `restart_stream`.
4. Если `restart_stream` не вернул playing — `/api/restart`.

- [ ] **Step 4: Run tests**

Run: `go test ./internal/health ./internal/agent ./internal/tv -count=1`
Expected: PASS

---

### Task 4: MPEG-TS packet helpers and PTS scan

**Files:**
- Create: `internal/mpegts/packet.go`
- Create: `internal/mpegts/pts.go`
- Test: `internal/mpegts/packet_test.go`
- Test: `internal/mpegts/pts_test.go`

**Interfaces:**
- Produces:
  - `const PacketSize = 188`
  - `func ValidPacket(pkt []byte) bool`
  - `func PID(pkt []byte) uint16`
  - `func PayloadOffset(pkt []byte) int`
  - `type Info struct { FirstPTS, LastPTS int64; OK bool }`
  - `func ScanReader(r io.Reader) (Info, error)`
  - `func ScanFile(path string) (Info, error)`
  - `func MaxPTS(data []byte) (int64, bool)`

- [ ] **Step 1: Write failing tests**

Собрать минимальный PES с PTS `90000` и `180000`. Проверить `ScanReader`, `MaxPTS`, повторный `ScanFile` из кэша.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/mpegts -count=1`
Expected: FAIL

- [ ] **Step 3: Implement packet.go and pts.go**

- [ ] **Step 4: Run tests**

Run: `go test ./internal/mpegts -count=1`
Expected: PASS

---

### Task 5: Patcher for PTS/DTS/PCR and continuity counter

**Files:**
- Create: `internal/mpegts/patcher.go`
- Test: `internal/mpegts/patcher_test.go`

**Interfaces:**
- Produces: `func NewPatcher() *Patcher`, `func (p *Patcher) PatchPacket(pkt []byte, delta int64)`

- [ ] **Step 1: Write failing tests**

Сдвиг PTS, отрицательный delta, wrap 33 бит, CC сквозь два файла, PCR, null PID без изменений.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/mpegts -run Patcher -count=1`
Expected: FAIL

- [ ] **Step 3: Implement Patcher**

- [ ] **Step 4: Run tests**

Run: `go test ./internal/mpegts -count=1`
Expected: PASS

---

### Task 6: Keyframe and PAT/PMT detection

**Files:**
- Create: `internal/mpegts/keyframe.go`
- Test: `internal/mpegts/keyframe_test.go`

**Interfaces:**
- Produces: `func (h *HeaderCache) Analyze(chunk []byte) ChunkInfo` with `KeyStart` and `Config`

- [ ] **Step 1: Write failing tests**

Нет IDR → `KeyStart=-1`. PAT+PMT+IDR → старт с keyframe и Config. IDR в продолжении PES. RAI.

- [ ] **Step 2: Run test to verify it fails**

Run: `go test ./internal/mpegts -run Keyframe -count=1`
Expected: FAIL

- [ ] **Step 3: Implement HeaderCache.Analyze**

Это обязательно для 1.1.11: после обрыва HTTP плеер через 3 с открывает тот же URL и должен войти с keyframe, иначе libVLC зависает на середине GOP.

- [ ] **Step 4: Run tests**

Run: `go test ./internal/mpegts -count=1`
Expected: PASS

---

### Task 7: Feeder writes aligned packets and paces by PTS

**Files:**
- Modify: `internal/feeder/feeder.go`
- Modify: `internal/feeder/feeder_test.go`

**Interfaces:**
- Produces:
  - `type Timeline struct { Patcher *mpegts.Patcher; NextPTS int64; EpochStart time.Time; EpochBasePTS int64 }`
  - `func NewTimeline() *Timeline` with `NextPTS = 90000`
  - `func (f *Feeder) FeedFileDuration(ctx, path, dst, duration, tl) error`

- [ ] **Step 1: Write failing tests**

Хвост не кратный 188 отброшен. Первый PTS файла садится на timeline. Второй файл продолжает CC и PTS. Realtime pace не отдаёт файл мгновенно.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/feeder -count=1`
Expected: FAIL

- [ ] **Step 3: Implement feeder changes**

Писать только целые 188-байтные пакеты. libVLC 1.1.11 чувствителен к discontinuity на стыке; сырой concat двух `.ts` больше не допускается.

- [ ] **Step 4: Run tests**

Run: `go test ./internal/feeder -count=1`
Expected: PASS

---

### Task 8: Air channel owns timeline and starts player through API 1.1.11

**Files:**
- Modify: `internal/air/controller.go`
- Modify: `internal/air/controller_test.go`
- Modify: `internal/agent/agent.go`

**Interfaces:**
- Consumes: `feeder.NewTimeline`, `tv.ScreenPlayer.StartStream` with buffer and orientation
- Produces: `channel.timeline`; `Controller.AirBufferMs` default `1500`

`air.TV` расширить:

```go
type TV interface {
	StartStream(ctx context.Context, url string, bufferMs int) error
	Stop(ctx context.Context) error
}
```

Оставить текущую сигнатуру, если orientation ScreenPlayer берёт сам из `Dev`/замыкания. Иначе добавить orientation в `StartReq`. Предпочтение: `StartReq.Orientation string` из Hub, controller передаёт код в player.

- [ ] **Step 1: Write failing tests**

`StartStream` получает buffer `1500`. Стык двух TS продолжает timeline. После конца файла канал пишет null-пакеты, пока зрители живы. Смена media не вызывает второй `StartStream`.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/air ./internal/agent -count=1`
Expected: FAIL

- [ ] **Step 3: Implement air timeline and API start**

Смена media не должна дергать `restart_stream`: URL канала тот же, feeder продолжает тот же HTTP поток. Плеер 1.1.11 переподключать только если HTTP реально оборвался.

- [ ] **Step 4: Run tests**

Run: `go test ./internal/air ./internal/agent -count=1`
Expected: PASS

---

### Task 9: Streamer keyframe join, timed queue, TCP limits

**Files:**
- Modify: `internal/stream/streamer.go`
- Modify: `internal/stream/streamer_test.go`
- Modify: `internal/voxel/broadcast.go`

**Interfaces:**
- Produces: `func Start(ctx, bind, port, fifoPath, buffer) (*Port, error)`
- Default buffer `1500ms`, чтобы не закрывать клиента, пока libVLC набирает `:network-caching=1500`

- [ ] **Step 1: Write failing tests**

Новый клиент ждёт keyframe. Медленный клиент закрывается по времени очереди. Быстрый клиент не блокируется. Drop-oldest больше нет.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/stream -count=1`
Expected: FAIL

- [ ] **Step 3: Implement streamer**

Закрытие медленного HTTP — штатный сигнал для 1.1.11: плеер сам reconnect через 3 с и входит уже на keyframe. Health в эти 3–5 с не должен слать `restart_stream`.

- [ ] **Step 4: Run tests**

Run: `go test ./internal/stream ./internal/voxel -count=1`
Expected: PASS

---

### Task 10: Config, docs, full verification

**Files:**
- Modify: `internal/config/config.go`
- Modify: `internal/config/config_test.go`
- Modify: `internal/agent/agent.go`
- Modify: `deploy/install-stations.sh`
- Modify: `README.md`
- Modify: `docs/station-third-party-software.md`

**Interfaces:**
- `stream_buffer_ms` default `1500`
- `air_buffer_ms` default `1500`
- вне `500..1500` и не `0` — ошибка; `0` = default

- [ ] **Step 1: Write failing config tests**

Пустой YAML → оба поля `1500`. `200` отвергается.

- [ ] **Step 2: Run tests to verify they fail**

Run: `go test ./internal/config -count=1`
Expected: FAIL

- [ ] **Step 3: Wire config and document APK API**

README таблица player API, которые станция вызывает:

| Endpoint | Когда станция вызывает |
| --- | --- |
| `GET /api/health` | ensure_app, recover, проверка версии `1.1.11` |
| `GET /api/status` | telemetry, wait after start, health |
| `POST /api/start_stream` | air start, Hub `start_stream`, recover |
| `POST /api/restart_stream` | Hub `restart_stream`, recover после grace |
| `POST /api/stop` | air stop, Hub `stop` |
| `POST /api/restart` | recover, если restart_stream не поднял playback |
| `POST /api/set_orientation` | Hub `screens[].orientation` |
| `GET /api/get_orientation` | проверка после set |
| `GET /api/get_volume` | только если позже появится Hub-команда; air path громкость не меняет |
| `POST /api/set_volume` | не вызывать из air |
| `/api/sleep` | не вызывать |

- [ ] **Step 4: Run full verification**

```bash
go test ./internal/tv ./internal/health ./internal/mpegts ./internal/feeder ./internal/air ./internal/stream ./internal/voxel ./internal/config ./internal/commands ./internal/agent -count=1
go test ./... -count=1
sh deploy/install-stations_test.sh
```

Expected: all PASS, install test prints `ok`.

---

## Out of scope

- Правка исходников APK. Станция потребляет готовый `1.1.11`.
- HEVC keyframe.
- Новые Hub-команды громкости.
- Вызов `/api/sleep`.
- Возврат внешних бинарников Voxel 4.9 на mini-PC.

## Manual check on station

1. `curl -s http://<tv-ip>:8989/api/health` → `"version":"1.1.11"`.
2. Два ролика подряд на одном `stream_port`: стык без чёрного кадра.
3. `timeout 20 ffprobe -v warning -i http://192.168.33.1:<port>/ -show_packets` на стыке без `TS discontinuity`.
4. Оборвать HTTP поток: APK сам reconnect около 3 с, health не рестартит плеер в это окно, вход с keyframe.
5. Hub `portrait`: `/api/status` → `"orientation":1`, первый кадр без мелькания.
6. `sleep` по-прежнему гасит экран через ADB, не через `/api/sleep`.

## Self-review

- APK 1.1.11 вместо debug 1.0.0: Task 1.
- Команды API плеера: Task 2 + Task 3 + Task 8 + Task 10.
- Reconnect 3 с и `playing=false`: Task 3 + Task 9.
- `buffer_ms=1500` вровень с VLC cache: Task 2 + Task 9 + Task 10.
- Стык PTS/CC: Task 5 + Task 7 + Task 8.
- Keyframe join: Task 6 + Task 9.
- `/api/sleep` не используется: Task 2 + Task 10.
- Voxel engine 4.9 не vendored: Global Constraints.
