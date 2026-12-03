# Secret checks — design

Date: 2026-12-03
Branch: `Coop25/sailfish`

## Why

A secret that holds an API token can stop working (expired, revoked,
rotated on the other side). Today nobody finds out until a rule that uses it
fails on a real event. The run that prompted this: *Pan To shop and hold for
5 min* failed at step 2, `GET https://login.platform.yoursix.com/refresh`,
with HTTP 400, skipped its last three steps, and nothing told anyone.

The admin wants the app to test such a token on a timer they set (every 6
hours, twice a day, …), mark it invalid when it's dead, and tell them. And
when a rule step that uses the token gets an auth-type error, the test should
run straight away instead of waiting for the timer.

## Goals

- A stored secret can have a **check**: one of the owner's saved actions,
  run every N (chosen by the admin).
- A check that gets a *bad-token* HTTP status marks the secret **invalid** and
  runs the check's alert steps, once.
- While a secret is invalid, rule steps that use it fail immediately without
  sending anything, and say why. The rule's **If something goes wrong** runs
  as it does for any failure.
- A rule step that uses the secret and gets one of the check's bad-token
  statuses starts a check right away. The regular timer keeps its rhythm.
- The admin can see each secret's state and last check at a glance, and can
  check now.
- Recovery is automatic: a passing check, or replacing the value, clears
  *invalid*.

## Non-goals

- Saving a refreshed token from a response back into the secret (token
  rotation). A separate feature if wanted later.
- Checks on operator secrets (`Y6IFTTT_SECRET_*` env vars). Only stored
  secrets, which have an owner.
- Timer-triggered rules in general.
- Retrying failed rule runs.
- An alert when the secret becomes valid again.
- Edit history for check settings (secrets aren't in the History tab today).

## Anti-goals (would be a failure even if it "works")

- **A blip marks a token invalid.** A timeout, DNS failure, 5xx or any status
  not on the bad-token list must never invalidate: that would block every
  rule using the token until the next check.
- **Alert storms.** One alert per change into *invalid*, not one per check or
  per failing rule step.
- **Hammering the service.** A burst of 401s from rule runs causes at most one
  extra check.
- **Leaking the value.** Secret values stay server-side and masked in recorded
  results, exactly as today.
- **Checks acting like events.** A check run must never reach rules, watched
  delays or the field catalog.

## Approaches considered

1. **A check that lives on the secret** — *picked.* Interval, saved action
   and alert are set on the secret itself, on the Secrets tab. Everything
   about the token is in one place and it takes a minute to set up. It does
   only this one job.
2. **Timer-triggered rules plus "mark secret invalid / valid" steps.** More
   general (timed rules could do other jobs), but the admin wires the
   valid/invalid logic together by hand, so more to set up and get wrong.
3. **Learn only from real runs** (a 401 in a rule marks the secret invalid).
   No timer and no extra calls, but you still only find out when an event
   arrives, which is today's problem. Dropped as the main mechanism; its idea
   survives as the "check right away" trigger below.

## Decided by the admin

- Approach 1.
- Checks run on an interval the admin sets.
- A failed check marks the secret invalid, with an optional alert (Discord
  message or saved action).
- A rule step that uses the secret and gets a 400, 401 or 403 runs the check
  immediately. The regular interval still holds; only the check's result
  decides whether the secret becomes invalid.

## Behaviour

### Setting up a check

On the Secrets tab (admins only, private to the owner as secrets already
are), each secret row gets a **Check** control that opens its settings:

```
API_TOKEN                          ● valid · checked 2h ago · HTTP 200
                                     next check in 3h 58m   [Check now]
  Check every        [ 6 ] h [ 0 ] m
  Run                [ Saved action: Who am I ▾ ]   (its parameters, if any)
  Token is bad when  [400] [401] [403] [+]
  If it goes invalid [+ Discord message] [+ Saved action]
                                         [Remove check]  [Save]
```

- **Check every:** hours and minutes, from 5 minutes to 7 days.
- **Run:** one saved action that isn't a wait, with values for its parameters
  (same parameter form as a rule's saved-action step). Parameter values are
  templates like elsewhere, but there is no camera event behind a check:
  `.data` holds only `secret` and `reason`. `{{ secret }}` is not allowed in
  parameter values (existing rule).
- **Token is bad when:** the HTTP statuses that mean the token is bad.
  Default 400, 401, 403. The same list decides both whether a check marks the
  secret invalid and whether a rule step's status starts a check.
- **If it goes invalid:** alert steps, Discord messages or saved actions (not
  waits), using the same step cards as a rule's **If something goes wrong**.

Validation when the check is saved:

- The saved action exists, isn't a wait, and references this secret in its
  own templates (`actions.SavedSecretRefs`). A check that doesn't send the
  token proves nothing.
- The owner may use it: a saved action that uses secrets must have been last
  saved by the same admin (the rule that already applies to rules).
- Alert steps are validated like a rule's on-failure steps: secrets must be
  the owner's (`CheckRule`), saved actions must be usable by the owner
  (`checkRequestActions`), no watching waits (`checkOnFailureWatch`).
- At least one bad-token status, each 400–499. 5xx can't be listed: a
  server error says the service is having trouble, not that the token is
  bad, and one outage must never invalidate (see anti-goals).

Saving a check runs it once right away, so the admin sees it work.

### States

A secret with a check has a **state**:

| State | Meaning |
|---|---|
| Unchecked | Check set up (or value replaced) but no conclusive result yet. |
| Valid | The last conclusive check passed. |
| Invalid | A check got a bad-token status. Stored with when, the status and the error. |

Separately, the card shows the **last check's result**, which can be
*passed*, *bad token* or **couldn't check**. *Couldn't check* covers every
other failure: timeout, connection refused, DNS, a status not on the list
(404, 500, …), the saved action no longer using the secret, ownership
errors. It leaves the state as it was and sends no alert.

Transitions:

- check passes → **Valid** (from any state)
- check gets a bad-token status → **Invalid**; alert runs if the state wasn't
  already Invalid
- couldn't check → no change
- value replaced → **Unchecked**, and a check starts now
- check settings saved → state unchanged, and a check starts now

Secrets without a check have no state and behave exactly as today.

### When checks run

1. **On the timer.** The next scheduled check is the previous scheduled time
   plus the interval; extra checks don't move it. If the app was down and a
   check is overdue, it runs shortly after startup (once, not once per missed
   interval).
2. **Check now** button.
3. **Saving the check** or **replacing the value** (above).
4. **After a rule step gets a bad-token status.** When any step (a rule run,
   a rule test, a saved-action test, a watch's actions, on-failure steps)
   used a secret that has a check — including inside a saved action — and the
   step's HTTP status is in that check's bad-token list, a check of that
   secret starts. The rule run doesn't wait for it and its own result doesn't
   change.

Limits:

- At most one check of a secret runs at a time; a trigger while one is
  running is dropped. Exception: replacing the value or saving the check
  settings while a check is running makes that check's result stale. Its
  result is thrown away (no state change, no alert; its Events log entry
  says so), and a fresh check starts once it finishes.
- Triggers from rule steps (4) start at most one check per secret every 5
  minutes.
- A step that fails because its secret is invalid has no HTTP status, so it
  never starts another check.

### While a secret is invalid

Resolving `{{ secret "NAME" }}` for a stored secret that is Invalid fails, so
the step stops before anything is sent, with an error like:

> secret API_TOKEN was marked invalid by its check at 2026-12-03 06:00
> (HTTP 401): replace it on the Secrets tab

This applies everywhere secrets are resolved: rule runs, rule and
saved-action tests, watch actions, on-failure steps, and check alert steps.
The one exception is the check's own saved action, which gets the real value
(otherwise it could never pass again).

If an env secret has the same name, the stored one still wins (as today), so
the step fails rather than falling back to the env value.

The Secrets tab marks invalid secrets clearly, and the "used by" list on the
card shows which rules and saved actions are affected.

### The alert

Runs once when the state changes into Invalid, with the owner's secrets.
Its templates see `.check`:

| Field | Example |
|---|---|
| `.check.secret` | `API_TOKEN` |
| `.check.status` | `401` |
| `.check.error` | `unexpected status 401` |
| `.check.reason` | `schedule`, `check now`, `check saved`, `value replaced`, or `after HTTP 401 in "Pan To shop and hold for 5 min"` |
| `.check.at` | time of the check |

Its results appear in the check's run under *If it goes invalid*, like a
rule's *If anything fails*. A failing alert doesn't change the state.

### Where results show

- **Secrets tab:** state badge, last result with status or error and when,
  next check time, **Check now**, and a link to that check in the Events log.
  It updates live while open, like the rest of the UI.
- **Events log:** each check is recorded as its own entry, the way a rule's
  **Test** button records a run today (a stored test event plus a run, never
  dispatched). The Event column reads *Secret check · API_TOKEN* and Source
  says what started it (*schedule*, *check now*, *after HTTP 401 in "Pan To
  shop…"*). The run is *ok* when the check passed and *failed* otherwise; its
  expanded view adds one line saying what happened to the secret ("Marked
  API_TOKEN invalid", "API_TOKEN is valid", "Couldn't check: HTTP 502 isn't a
  bad-token status, API_TOKEN unchanged"). Searching for the secret's name
  finds its checks. Because the entry is stored as a test event it is left
  out of the field catalog, and it is pruned with other events. It has no
  **Replay through rules** button, and the replay API refuses it, so a check
  can never reach rules.

### Related changes

- Deleting a secret deletes its check.
- A saved action used by a check can't be deleted; its "used by" list shows
  *Check on API_TOKEN*.
- Editing that saved action so it no longer uses the secret, or another admin
  re-saving it, isn't blocked; the next check reports *couldn't check* with
  the reason.
- Check runs take one of the 16 run slots, like any run, and are cancelled on
  shutdown like rule runs.

## Suggested shape (builder may adjust)

- **Storage:** a `secret_checks` table keyed by `(owner_id, name)`, holding
  interval, saved action ID, parameter values, bad-token statuses, alert
  steps, state (+ when, status, error), last result (+ when, error, run ID),
  next scheduled time. Added by the existing `migrate`.
- **Lookup:** `secrets.Manager.LookupFor` returns the invalid error for
  Invalid secrets; the check run uses a variant that skips that. The runner
  records which secret *names* each step resolved (today it only collects
  values for masking) so the engine can match a step's status against those
  secrets' checks.
- **Scheduler:** a goroutine started with the engine that runs due checks
  (a ~30 s ticker scanning `next_check_at` is enough).
- **API** (admin, scoped to the session user like the existing secrets
  handlers):
  - `GET /api/secrets` — each secret gains `check` (settings) and
    `checkState`.
  - `PUT /api/secrets/{name}/check` — create or replace settings; starts a check.
  - `DELETE /api/secrets/{name}/check`
  - `POST /api/secrets/{name}/check/run` — check now.

## Also to update

- **README:** a *Checks* part under Secrets, and the step-failure wording in
  *How rules work*.
- **Demo mock** (`demo/mock-api.js`), per the README's "keeping the demo in
  step": the new routes, check state, check now, invalid secrets failing
  steps, check entries in the Events log. Seed one demo secret with a check.
- **Screenshots:** retake the Secrets tab.
- **Tests:** state transitions; only bad-token statuses invalidate; invalid
  secrets fail steps before sending; the check itself bypasses that; rule
  step triggers (status match, limits, no loop); overdue check after
  restart; ownership and validation errors; alert runs once per transition.

## Calls made in the design (not yet confirmed by the admin)

- Steps using an invalid secret fail immediately (option B), rather than a
  warning only or skipping the whole rule.
- Only bad-token statuses invalidate; other failures are *couldn't check*
  with no alert.
- One status list (default 400, 401, 403), editable per check, used for both
  invalidating and triggering. Only 4xx statuses can be listed.
- A check that is running when the value is replaced or the settings are
  saved is discarded and re-run.
- Check entries in the Events log can't be replayed through rules.
- A passing check clears Invalid; replacing the value clears it and checks.
- Saving a check runs it; there's a Check now button.
- Interval 5 minutes to 7 days; rule-triggered checks at most every 5 minutes
  per secret.
- The check's saved action must use the secret and can't be a wait.
- Checks are recorded in the Events log as their own entries.

## Left to the builder

Table layout, scheduler mechanism, exact API and JSON shapes, how the
Secrets tab gets live updates, how a check entry is represented as a stored
event, and the UI details within the existing `app.js` style (light and dark
themes, phone width).
