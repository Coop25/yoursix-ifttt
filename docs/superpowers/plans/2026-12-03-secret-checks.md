# Secret Checks Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A stored secret can have a timed check (a saved action) that marks it invalid on a bad-token status, alerts once, makes steps using it fail fast, and is re-run straight away when a rule step using the secret gets a bad-token status.

**Architecture:** Check settings are a `rules.SecretCheck` stored per `(owner, name)` in a new `secret_checks` table next to `secrets`. The engine gets a scheduler and a check runner (`internal/engine/checks.go`) that records each check as a test event plus run, like the Test button does. The runner reports which secret names each step resolved and its HTTP status, so the engine can start a check after a rule step gets a bad-token status. The secrets manager refuses invalid secrets everywhere except inside the check itself.

**Tech Stack:** Go 1.27, SQLite (modernc), vanilla JS (`h()` helper), the in-browser demo mock.

**Spec:** `docs/superpowers/specs/2026-12-03-secret-checks-design.md`

## Global Constraints

- Interval 5 minutes to 7 days (`300`–`604800` seconds).
- Bad-token statuses: at least one, each 400–499; default `[400, 401, 403]` when omitted.
- Rule-triggered checks at most once per secret every 5 minutes; one check per secret in flight.
- Only stored secrets have checks; env secrets (`Y6IFTTT_SECRET_*`) never do.
- Invalid-secret step error, exactly: `secret NAME was marked invalid by its check at 2006-01-02 15:04 UTC (HTTP 401): replace it on the Secrets tab` (omit ` (HTTP n)` when the status is 0).
- Check events: topic `secret`, code `check`, description `Secret check · NAME`, stored with `test = 1`, never dispatched, never replayable.
- Secret values never leave the server or appear unmasked (existing redaction must cover check runs).
- No new dependencies. Strict CSP: no inline `style` attributes (use `h()`'s `style` key, which goes through the CSSOM).
- The demo mock must mirror every new endpoint and behaviour (README "Keeping the demo in step").

## Review Focus

- A burst of concurrent rule runs all getting 401 for the same secret → exactly one check starts (Task 5 test `TestSuspectStartsOneCheck`).
- The value is replaced while a check is in flight → that result is discarded and a fresh check runs (Task 5 `TestStaleCheckDiscardedAndRerun`).
- The app restarts with a check overdue by several intervals → it runs once, and the next one is a full interval later (Task 5 `TestNextCheckAt`, `TestSchedulerRunsDueOnce`).
- The secret is deleted while its check runs → no panic, no rerun loop, nothing recorded (Task 5 `TestCheckOfDeletedSecretStops`).
- The check's saved action is edited to stop using the secret, or re-saved by another admin → *couldn't check*, state unchanged, no alert (Task 5 `TestCheckCouldntCheckKeepsState`).

---

### Task 1: `rules.SecretCheck` settings type

**Files:**
- Create: `internal/rules/check.go`, `internal/rules/check_test.go`

**Interfaces:**
- Produces:
  ```go
  type SecretCheck struct {
      IntervalSeconds int               `json:"intervalSeconds"`
      RequestID       int64             `json:"requestId"`
      Params          map[string]string `json:"params,omitempty"`
      BadStatuses     []int             `json:"badStatuses"`
      OnInvalid       []Action          `json:"onInvalid,omitempty"`
  }
  const MinCheckIntervalSeconds = 300
  const MaxCheckIntervalSeconds = 7 * 24 * 3600
  var DefaultBadStatuses = []int{400, 401, 403}
  func (c *SecretCheck) Validate() error      // nil BadStatuses → DefaultBadStatuses (copy); sorts and dedupes
  func (c SecretCheck) IsBad(status int) bool
  func (c SecretCheck) Action() Action        // {Type: ActionRequest, RequestID, Params}
  ```

- [ ] **Step 1: Write `TestSecretCheckValidate`** (table test) asserting:
  - interval 299 → error containing `at least 5 minutes`; 604801 → `at most 7 days`; 300 and 604800 OK
  - `RequestID` 0 → error containing `saved action`
  - `BadStatuses: nil` → OK and becomes `[400 401 403]`; `[]int{}` → error `at least one`; `[399]`, `[500]` → error `400–499`; `[401, 401, 400]` → `[400 401]`
  - `OnInvalid` with a `delay` → error `on-invalid action 1: only Discord messages and saved actions`; with an `http` → same; with a `discord` missing nothing required → OK; with a `discord` failing `Action.validate` → error prefixed `on-invalid action 1:`
  - `IsBad(401)` true, `IsBad(502)` false on defaults; `Action()` returns type `request` with the ID and params
- [ ] **Step 2: Run** `go test ./internal/rules -run TestSecretCheckValidate` → FAIL (undefined)
- [ ] **Step 3: Implement** in `internal/rules/check.go` (reuse unexported `Action.validate`).
- [ ] **Step 4: Run** `go test ./internal/rules` → PASS
- [ ] **Step 5: Commit** `rules: secret check settings and validation`

### Task 2: Storage for checks, their state, and run notes

**Files:**
- Create: `internal/store/checks.go`, `internal/store/checks_test.go`
- Modify: `internal/store/store.go` (schema, `addedColumns`, `RunView`, `runCols`, `scanRuns`), `internal/store/secrets.go` (`SecretMeta`, `ListSecrets`, `PutSecret`), `internal/store/requests.go` (`requestUsers`, `ErrInUse`)

**Interfaces:**
- Consumes: `rules.SecretCheck` (Task 1)
- Produces:
  ```go
  const CheckTopic, CheckCode = "secret", "check"
  func IsCheckEvent(topic, code string) bool
  const (CheckUnchecked = "unchecked"; CheckValid = "valid"; CheckInvalid = "invalid")
  const (ResultPassed = "passed"; ResultBadToken = "bad_token"; ResultCouldntCheck = "couldnt_check")
  const RefKindCheck = "check"
  type CheckView struct {
      rules.SecretCheck
      Owner        string     `json:"-"`
      Name         string     `json:"name"`
      State        string     `json:"state"`
      StateAt      *time.Time `json:"stateAt,omitempty"`
      StateStatus  int        `json:"stateStatus,omitempty"`
      StateError   string     `json:"stateError,omitempty"`
      LastResult   string     `json:"lastResult,omitempty"`
      LastAt       *time.Time `json:"lastAt,omitempty"`
      LastStatus   int        `json:"lastStatus,omitempty"`
      LastError    string     `json:"lastError,omitempty"`
      LastEventRow int64      `json:"lastEventRow,omitempty"`
      NextAt       time.Time  `json:"nextAt"`
      Generation   int64      `json:"-"`
  }
  type CheckOutcome struct { Result string; Status int; Error string; EventRow int64; At time.Time }
  func (s *Store) PutSecretCheck(ctx context.Context, owner, name string, c rules.SecretCheck, next time.Time) (CheckView, error)
  func (s *Store) GetSecretCheck(ctx context.Context, owner, name string) (CheckView, error) // ErrNotFound
  func (s *Store) DeleteSecretCheck(ctx context.Context, owner, name string) error           // ErrNotFound
  func (s *Store) DueSecretChecks(ctx context.Context, now time.Time) ([]CheckView, error)
  func (s *Store) SetSecretCheckNext(ctx context.Context, owner, name string, next time.Time) error
  func (s *Store) RecordSecretCheck(ctx context.Context, owner, name string, gen int64, o CheckOutcome) (before string, applied bool, err error)
  func (s *Store) SetRunNote(ctx context.Context, runID int64, note string) error
  // SecretMeta gains: Check *CheckView `json:"check,omitempty"`
  // RunView gains:    Note string `json:"note,omitempty"`
  ```
- Table `secret_checks`, primary key `(owner_id, name)`, `FOREIGN KEY (owner_id, name) REFERENCES secrets(owner_id, name) ON DELETE CASCADE` (foreign keys are on in the DSN). Columns for every `CheckView` field; settings as JSON (`params_json`, `bad_statuses_json`, `on_invalid_json`). Add it to `schema` (`CREATE TABLE IF NOT EXISTS`). Add `{"runs", "note", "TEXT NOT NULL DEFAULT ''"}` to `addedColumns`.
- `PutSecretCheck`: insert with state `unchecked`; on conflict update settings and `next_at`, keep state, `generation = generation + 1`.
- `PutSecret` (secrets.go): in one transaction with the upsert, `UPDATE secret_checks SET state='unchecked', state_at=NULL, state_status=0, state_error='', generation=generation+1` for that owner and name.
- `RecordSecretCheck`: in a transaction, read state and generation; row missing or generation ≠ `gen` → `applied=false`, write nothing. Otherwise write `last_*`; `passed` → state `valid`; `bad_token` → state `invalid` with status, error, `state_at`; `couldnt_check` → state untouched. Return the state before.
- `requestUsers`: also add every check's `RequestID` and its `OnInvalid` saved actions as `RuleRef{Name: "Check on " + name, Kind: RefKindCheck}`; `ErrInUse` lists them as `%d secret check(s): [...]`.

- [ ] **Step 1: Write tests** in `checks_test.go`:
  - `TestSecretCheckCRUD`: Put → Get round-trips settings, state `unchecked`; second Put bumps `Generation` and keeps state; `ListSecrets` returns `Check` for that secret only and nil for others; Delete → Get `ErrNotFound`; deleting the secret (`DeleteSecret`) removes its check (cascade).
  - `TestRecordSecretCheckTransitions`: `passed` → `valid`; `bad_token` 401 → `invalid`, `before == "valid"`, `StateStatus 401`; `couldnt_check` → still `invalid`, `LastResult couldnt_check`; wrong generation → `applied false`, nothing changed.
  - `TestPutSecretResetsCheck`: after `bad_token`, `PutSecret` with a new value → state `unchecked`, generation +1.
  - `TestDueSecretChecks`: `next_at` in the past is returned, future isn't; `SetSecretCheckNext` moves it.
  - `TestRunNote`: `SetRunNote` then `GetRun` has `Note`.
  - `TestSavedActionUsedByCheck`: `DeleteRequest` of the check's saved action → `ErrInUse` whose message contains `secret check`; `ListRequests` `UsedBy` contains `Check on NAME`.
- [ ] **Step 2: Run** `go test ./internal/store -run 'SecretCheck|PutSecretResets|DueSecret|RunNote|UsedByCheck'` → FAIL
- [ ] **Step 3: Implement** the above.
- [ ] **Step 4: Run** `go test ./internal/store` → PASS (existing tests too)
- [ ] **Step 5: Commit** `store: secret checks, check state and run notes`

### Task 3: Invalid secrets fail lookups, except inside the check

**Files:**
- Modify: `internal/secrets/manager.go`
- Create: `internal/secrets/manager_test.go`

**Interfaces:**
- Consumes: `store.GetSecretCheck`, `store.CheckInvalid` constant, `CheckView.StateAt`/`StateStatus` (Task 2)
- Produces:
  ```go
  func (m *Manager) LookupFor(ctx context.Context, ownerID string) actions.SecretLookup      // now refuses invalid stored secrets
  func (m *Manager) LookupForCheck(ctx context.Context, ownerID string) actions.SecretLookup // same, but ignores invalid
  ```
  Only a stored secret can be invalid; when it is, don't fall back to an env secret of the same name.

- [ ] **Step 1: Write `TestLookupRefusesInvalidSecret`**: a Manager with a real `Box` (`NewBox` with a 32-byte key), owner `u1` stores `API_TOKEN=abc`, a check recorded `bad_token` 401 at a fixed time → `LookupFor(u1)("API_TOKEN")` errors with exactly the Global Constraints message; `LookupForCheck(u1)("API_TOKEN")` returns `abc`; after a `passed` record `LookupFor` returns `abc`; a secret with no check is unaffected.
- [ ] **Step 2: Run** `go test ./internal/secrets -run TestLookupRefusesInvalidSecret` → FAIL
- [ ] **Step 3: Implement** (one shared unexported lookup with an `ignoreInvalid bool`).
- [ ] **Step 4: Run** `go test ./internal/secrets` → PASS
- [ ] **Step 5: Commit** `secrets: steps using an invalid secret fail before sending`

### Task 4: The runner reports each step's secrets and HTTP status

**Files:**
- Modify: `internal/actions/runner.go` (`RunOptions`, `RunWith`)
- Test: `internal/actions/runner_test.go`

**Interfaces:**
- Produces, on `RunOptions`:
  ```go
  // OnSecretStatus, if set, is called after a step that resolved one or more
  // secrets got an HTTP response, with the names it resolved (sorted, unique)
  // and the status. Watch actions report through the same callback.
  OnSecretStatus func(names []string, status int)
  ```
  Track names per step by wrapping the existing `lk` inside the loop. Steps whose secret lookup failed have no status and are never reported.

- [ ] **Step 1: Write `TestOnSecretStatus`**: an `httptest` server returning 401; actions: an `http` step with header `Authorization: Bearer {{ secret "A" }}` and `continueOnError`, then an `http` step without secrets; lookup returns `x` for `A` → callback called once with `([]string{"A"}, 401)`. Second case: lookup errors for `A` → callback never called.
- [ ] **Step 2: Run** `go test ./internal/actions -run TestOnSecretStatus` → FAIL
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test ./internal/actions` → PASS
- [ ] **Step 5: Commit** `actions: report which secrets a step used and its status`

### Task 5: Engine runs, schedules and triggers checks

**Files:**
- Create: `internal/engine/checks.go`, `internal/engine/checks_test.go`
- Modify: `internal/engine/engine.go` (`Engine` fields, `New`, `execute` sets `OnSecretStatus`), `main.go` (call `eng.StartChecks()` after `engine.New`)

**Interfaces:**
- Consumes: Tasks 1–4.
- Produces:
  ```go
  const (ReasonSchedule = "schedule"; ReasonCheckNow = "check now"; ReasonSaved = "check saved"; ReasonReplaced = "value replaced")
  func SuspectReason(status int, ruleName string) string // `after HTTP 401 in "Rule"`
  func (e *Engine) StartChecks()                           // scheduler goroutine on e.ctx/e.wg; scans at start, then every 30s
  func (e *Engine) RunCheck(owner, name, reason string)   // async; one in flight per (owner,name)
  func nextCheckAt(prev time.Time, interval time.Duration, now time.Time) time.Time
  ```
- Behaviour:
  - `RunCheck` while one is in flight: drop it, unless the reason is `ReasonSaved` or `ReasonReplaced`, which sets a rerun to start when the current one finishes.
  - A check: load it (gone → return); insert the check event (Global Constraints) with `eventData {"secret": name, "reason": reason}` and source IP `check: <reason>`; `StartRun` with `rules.Rule{Name: "Secret check: " + name, Actions: [c.Action()]}`; wait on `e.sem`; before running, confirm the saved action exists, isn't a delay and `actions.SavedSecretRefs` includes the name, else record *couldn't check* with that reason; run with `LookupForCheck`, `Owner: owner`, `NoRule: true`.
  - Classify step 1: OK → `passed`; `Status` in `BadStatuses` → `bad_token`; else `couldnt_check`.
  - `RecordSecretCheck` with the generation loaded at start. Not applied → note `Result discarded: the value or the check changed while it ran. Checking again.` and rerun with the same reason (the rerun stops if the check is gone).
  - Into `invalid` from another state → run `OnInvalid` with `data["check"] = {secret, status, error, reason, at}` using `LookupFor(owner)`, `InOnFailure: true`, `NoRule: true`; append their results marked `OnFailure` (the same way `execute` does).
  - Run status `ok` for `passed`, `failed` otherwise. Notes: `API_TOKEN is valid.` · `Marked API_TOKEN invalid (HTTP 401).` · `API_TOKEN is still invalid (HTTP 401).` · `Couldn't check: <reason>. API_TOKEN unchanged.` where `<reason>` is `HTTP 502 isn't a bad-token status` or the step's error.
  - `nextCheckAt`: `prev + interval`, or `now + interval` if that isn't after `now`. The scheduler calls `SetSecretCheckNext` before `RunCheck(…, ReasonSchedule)`.
  - `execute` sets `OnSecretStatus` to start a check for each name whose check lists the status, at most once per `(owner, name)` per 5 minutes, using the rule's `UpdatedBy` as owner and `SuspectReason(status, r.Name)`.

- [ ] **Step 1: Write tests** in `checks_test.go` with a harness that has a real `Box` and an `httptest` target whose status the test sets:
  - `TestNextCheckAt`: prev+interval in the future → that; three intervals overdue → now+interval.
  - `TestCheckPassesThenGoesInvalidAlertOnce`: 200 → state `valid`, run `ok`, note `API_TOKEN is valid.`; 401 → `invalid`, alert step ran (a second target counts hits = 1), note `Marked API_TOKEN invalid (HTTP 401).`; 401 again → no new alert hit, note `still invalid`.
  - `TestCheckCouldntCheckKeepsState`: from `valid`, 502 → still `valid`, `LastResult couldnt_check`, no alert. Saved action edited to drop the secret → *couldn't check* note mentions it.
  - `TestInvalidSecretFailsRuleStepWithoutSending`: after `invalid`, a rule step using the secret fails with the invalid message and the target sees no request.
  - `TestSuspectStartsOneCheck`: a rule step using the secret gets 401 three times in quick succession → exactly one check event recorded; a 404 starts none.
  - `TestStaleCheckDiscardedAndRerun`: target blocks; start a check; `PutSecret` a new value; release → first run's note is the discard note, a second check event follows and its result is applied.
  - `TestCheckOfDeletedSecretStops`: target blocks; start; delete the secret; release → no panic, exactly one check event, `GetSecretCheck` `ErrNotFound`.
  - `TestSchedulerRunsDueOnce`: a check with `next_at` three intervals ago → after `StartChecks` one check event, `next_at` ≈ now+interval.
  - `TestCheckEventNeverDispatched`: an enabled rule with an empty trigger exists; running a check records no run of that rule.
- [ ] **Step 2: Run** `go test ./internal/engine -run 'Check|Suspect|Scheduler'` → FAIL
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -race ./internal/engine` → PASS
- [ ] **Step 5: Commit** `engine: run, schedule and trigger secret checks`

### Task 6: Web API

**Files:**
- Modify: `internal/web/server.go` (routes), `internal/web/secrets_api.go` (handlers; `handlePutSecret` triggers `ReasonReplaced`), `internal/web/api.go` (`handleReplayEvent` refuses check events)
- Create: `internal/web/checks_test.go` (use the `twoAdmins` helper from `secrets_test.go`)

**Interfaces:**
- Routes, all `admin(...)`, scoped to the session user:
  - `PUT /api/secrets/{name}/check` body `rules.SecretCheck` → 200 `store.CheckView`; then `RunCheck(u, name, ReasonSaved)`
  - `DELETE /api/secrets/{name}/check` → 204; 404 if none
  - `POST /api/secrets/{name}/check/run` → 202 `{"started": true}`; 404 if none
- PUT validation, in order, each 400 unless noted: secrets disabled → 503; unknown secret for this user → 404 `no secret NAME`; `Validate()`; `actions.ForbiddenSecretRefs([c.Action()])`; saved action missing → `saved action #N doesn't exist`; a delay → `a check can't run a wait`; doesn't reference the secret → `saved action "X" doesn't use {{ secret "NAME" }}, so it can't check it`; `checkRequestActions` on `[c.Action()] + OnInvalid`; `secrets.CheckRule(u, OnInvalid)`; `checkOnFailureWatch(OnInvalid)`; `actions.CheckTemplates(OnInvalid)`. `next = now + interval`.
- Replay of a check event → 400 `secret checks can't be replayed through rules`.

- [ ] **Step 1: Write tests**: `TestSecretCheckAPI` (create → 200 and `GET /api/secrets` shows `check.state` reaching `valid` against a 200 target; run → 202; delete → 204, then run → 404); `TestSecretCheckValidation` (each rejection above, including a 503 status in `badStatuses`, and the other admin's secret-using saved action); `TestSecretCheckIsPrivate` (admin B gets 404 on A's secret); `TestCheckEventsCantBeReplayed`.
- [ ] **Step 2: Run** `go test ./internal/web -run 'SecretCheck|CheckEvents'` → FAIL
- [ ] **Step 3: Implement.**
- [ ] **Step 4: Run** `go test -race ./internal/web` → PASS
- [ ] **Step 5: Commit** `web: secret check API`

### Task 7: Secrets tab and Events log UI

**Files:**
- Modify: `internal/web/static/index.html` (Secrets table header gets a **Check** column; empty row `colspan` 5), `internal/web/static/app.js` (`loadSecrets`, a new `openCheckEditor(secret, row)`, `fillEventDetail`, `renderSteps(steps, failureLabel = "If anything fails")`, the live `event` listener), `internal/web/static/app.css`

**Behaviour:**
- Each secret row: no check → **Add check**. With a check → state badge (`valid` = `.badge.ok`, `invalid` = `.badge.failed`, `unchecked` = plain), a muted line (`checked 2h ago · HTTP 200`, `bad token 5m ago · HTTP 401`, or `couldn't check 10m ago: <error>`, plus `next check in 3h 58m`), **Check now**, **Edit check**. Invalid rows also say `Steps using it fail until it's replaced or a check passes.`
- The editor opens in a full-width row under the secret: **Check every** (`durationInput`, seconds, min 300, max 604800), **Run** (saved actions that aren't waits and whose JSON contains `secret \"NAME\"`, plus their parameter inputs the way a rule's saved-action step shows them), **Token is bad when** (a text input of comma-separated statuses, default `400, 401, 403`), **If it goes invalid** (`addActionBox` list with **+ Discord message** and **+ Saved action**, read back with `readAction`), **Save**, **Remove check** (confirm dialog), **Cancel**. Server errors show inline.
- Events: a check event's run shows `r.note` under its heading, groups alert steps under **If it goes invalid**, and has no **Replay through rules** button.
- Live: when a check event arrives and the Secrets tab is visible, `loadSecrets()`.

- [ ] **Step 1: Build and look**: `task demo` after Task 8's mock routes exist is the visual check; until then, run the app with `task run` (dev auth) and use the tab against real endpoints. Check light and dark themes and 375px width (no horizontal scroll).
- [ ] **Step 2: Run** `go test ./internal/web` (static tests) and `task test:js` → PASS
- [ ] **Step 3: Commit** `ui: secret checks on the Secrets tab and in the Events log`

### Task 8: Demo mock, README, screenshots

**Files:**
- Modify: `demo/mock-api.js`, `README.md`, `docs/screenshots/secrets-*.png` (retaken), `demo/screenshots.js` if the Secrets shot needs a check expanded

**Behaviour:**
- Mock: the three routes with the same status codes and error messages; check state on `S.secrets[i].check`; **Check now** records a check event (topic `secret`, code `check`) with a run, note and result decided by the mock's existing fake-HTTP rules; secrets marked invalid make steps that use them fail with the invalid message; replaying a check event → 400; saved actions used by a check report it in `usedBy`. Seed a saved action `Home hub: who am I` (`GET http://homeassistant.local:8123/api/` with the bearer secret) and a check on `HOME_HUB_TOKEN` every 6 hours, state `valid`.
- README: a **Checks** subsection under Secrets (what a check is, states, when checks run, invalid behaviour, the alert's `.check` fields, the API), and a sentence in *How rules work* that a step using an invalid secret fails before sending.

- [ ] **Step 1: Implement** mock and README.
- [ ] **Step 2: Run** `task demo`, open `_site/index.html`, add/edit/run a check, see it in Events → works; `task screenshots` → Secrets screenshots show a check.
- [ ] **Step 3: Run** `go test ./...` and `task test:js` → PASS
- [ ] **Step 4: Commit** `demo, docs: secret checks`
