---
title: Station Fetch Package v3 - Plan
type: feat
date: 2026-12-24
artifact_contract: ce-unified-plan/v1
product_contract_source: ce-plan-bootstrap
execution: code
---

# Station Fetch Package v3 - Plan

**Target repo:** `mediateca-station`

Canonical contract: `mediateca-broadcast` `docs/plans/2026-12-24-2252-feat-compact-station-package-v3-plan.md`. This file is the station half. Hub v3 must be live before this binary is rolled out. `GET /api/agent/v2/package` stays the path for stations that have not been updated.

## Goal Capsule

- **Objective:** Обновлённая станция скачивает компактный пакет и не гасит эфир при переходе с дискового снимка v2.
- **Means:** Fetch `GET /api/agent/v3/package`, join каталога, v2 disk до первого v3 promote, fail closed на дырявом теле (hub plan KTD3, KTD6, KTD7).
- **Stop if:** бинарник всё ещё зовёт только v2 после этой работы, или decode v3 как пустой v2 делает promote и prune.
- **Finish:** units U4–U6 of the hub plan, verified with `go test -race ./...`.

## Product Contract

Station-facing requirements are R3, R4, R13, R17–R24 of the hub plan. v2 remains the live URL for an unupdated binary.

## Planning Contract

Implement KTD3, KTD6, and KTD7 from the hub plan. Do not add a v2 fallback fetch.

## Implementation Units

Execute hub-plan units **U4**, **U5**, and **U6** in that order. U6 updates `README.md` and live fetch comments. Hub units U1–U3 are out of this repo.

## Verification Contract

```bash
go test -race ./...
```

## Definition of Done

- Fetch path is `/api/agent/v3/package`.
- Disk v2 plays until the first successful v3 promote.
- A v3 body that cannot join is not promoted.
- Hub v3 is a rollout prerequisite, not a station code dependency for unit tests.
