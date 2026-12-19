# Design: Mr-DNA Control

Status: **built** on branch `fleet-control`, aimed at v0.2.0. User guide: [docs/fleet.md](../fleet.md).

## Goal

A view of many hosts in one place: how each one is set up, what's updating, what's waiting, with
the same buttons. It should be **little extra code** and must **not change standalone Mr-DNA**.

## Decisions

| Decision | Why |
|---|---|
| **The agent is ordinary Mr-DNA plus one loop** (`agent.go`), switched on by `MRDNA_CONTROL_URL` + token. No separate agent mode. | Labels, schedule, cooldowns, Discord, apply and rollback are already right on the host. Nothing moves. |
| **HTTPS check-ins with long-poll** (`POST /agent/v1/checkin`), not WebSockets | Plain request/response: works through any proxy, no connection state, easy to test. Control holds an idle check-in for 30s and answers at once when you click, so clicks still arrive in about a second. |
| **Fixed action list:** check, approve, now, skip | Each one maps to an existing `App` method (`Check`, `Approve(id, by, now)`, `SkipVersion`). Control can't ask a host to run anything else. |
| **Control has its own DB and no Docker socket** (`mr-dna control`, `controlstore.go`) | A compromised Control can at most approve or skip offers the host already made, and the host's own rules still apply (cooldown, pinned digest, health check, rollback). |
| **One token per host, stored as a SHA-256 hash, shown once** | Simple: no enrollment exchange. Rotate or remove from the host page. |
| **Reports are full snapshots, sent only when changed** (hash on the agent; at least every 10 min) | Control keeps the latest report per host and renders from it. No per-container tables to keep in sync. |
| **Actions: queued → sent → done/failed, resent after 2 min with no result, expire after 1h** | Survives a lost reply without running twice (the agent remembers the last 200 action IDs and resends their results). An old click doesn't fire hours later. |
| **Labels in reports are filtered** to `mrdna.*` and compose project/service; details are redacted | Other labels can hold secrets. |

## Wire format (fleet.go)

```
agent → Control   POST /agent/v1/checkin   Authorization: Bearer <host token>
                  { version, report?, results: [{id, ok, msg}] }
Control → agent   { actions: [{id, kind, update_id, by}] }
```

A check-in with a new report is answered at once (so the agent knows it got through). One
without a report is held until an action is queued or 30s pass. An agent that gets a fast empty
answer waits a moment before checking in again, so a proxy that doesn't hold requests can't turn
this into a tight loop. Errors back off from 5s to 5 min; a 401 waits the full 5 min.

## Tests

- `fleet_test.go`: URL rules, label filter, token hashing, rotate and remove, the action queue
  (resend, expiry, per-host isolation), long-poll wake-up, a full agent ↔ Control round trip with
  a fake host, page rendering, UI guards, de-duplication of resent actions.
- `tests/fleet-smoke.sh`: the built image as Control plus an agent on a throwaway network. It
  checks login enforcement, host creation, wrong-token refusal, check-in, a "Check now" round
  trip and token rotation.
- Manual run (2026-12-19): an agent with a live Docker socket, limited by `MRDNA_LABEL_ENABLE`
  to two throwaway containers. Approve in Control updated `nginx:1.26.0-alpine` →
  `1.31.11-alpine` on the host through the normal apply path, and Control showed it as applied.

## Deferred

- Editing policies from Control (today: labels or the host's own UI).
- One fleet-wide Discord bot, and grouped "same image on 3 hosts" updates.
- Rollouts across hosts ("one host first, then the rest after 24h healthy").
