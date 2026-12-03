package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"yoursix-ifttt/internal/actions"
	"yoursix-ifttt/internal/rules"
	"yoursix-ifttt/internal/store"
	"yoursix-ifttt/internal/yoursix"
)

// What started a secret check, shown as its event's source.
const (
	ReasonSchedule = "schedule"
	ReasonCheckNow = "check now"
	ReasonSaved    = "check saved"
	ReasonReplaced = "value replaced"
)

// SuspectReason is the reason for a check started because a rule step that
// used the secret got a bad-token status.
func SuspectReason(status int, ruleName string) string {
	return fmt.Sprintf("after HTTP %d in %q", status, ruleName)
}

const (
	// checkTick is how often the scheduler looks for due checks.
	checkTick = 30 * time.Second
	// suspectEvery limits checks started by rule steps, per secret.
	suspectEvery = 5 * time.Minute
)

type checkKey struct{ owner, name string }

// checkFlight is a check in progress. rerun, if set, is the reason for a
// fresh check once it finishes.
type checkFlight struct{ rerun string }

// nextCheckAt is when the scheduled check after one due at prev runs: an
// interval later, or an interval from now if that has already passed (the
// app was down), so missed checks run once, not once per interval.
func nextCheckAt(prev time.Time, interval time.Duration, now time.Time) time.Time {
	if n := prev.Add(interval); n.After(now) {
		return n
	}
	return now.Add(interval)
}

// StartChecks runs due secret checks now and every checkTick until the
// engine shuts down.
func (e *Engine) StartChecks() {
	e.mu.Lock()
	if e.schedStop != nil || e.closing {
		e.mu.Unlock()
		return
	}
	stop, done := make(chan struct{}), make(chan struct{})
	e.schedStop, e.schedDone = stop, done
	e.mu.Unlock()
	// Not in e.wg: Shutdown stops this loop first, then waits on e.wg for
	// the runs and checks already going.
	go func() {
		defer close(done)
		t := time.NewTicker(checkTick)
		defer t.Stop()
		for {
			e.runDueChecks()
			select {
			case <-stop:
				return
			case <-e.ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

func (e *Engine) runDueChecks() {
	now := time.Now()
	due, err := e.store.DueSecretChecks(e.ctx, now)
	if err != nil {
		if e.ctx.Err() == nil {
			e.log.Error("load due secret checks", "err", err)
		}
		return
	}
	for _, c := range due {
		if e.isClosing() || !e.scheduleDue(c, now, e.RunCheck) {
			return // left due, so it runs after the restart
		}
	}
}

// scheduleDue moves due check c's next time on an interval and starts it
// with run. If run refuses (shutting down), it puts the next time back so
// the check is still due, and reports false.
func (e *Engine) scheduleDue(c store.CheckView, now time.Time, run func(owner, name, reason string) bool) bool {
	next := nextCheckAt(c.NextAt, time.Duration(c.IntervalSeconds)*time.Second, now)
	moved, err := e.store.SetSecretCheckNext(e.ctx, c.Owner, c.Name, c.Generation, next)
	if err != nil {
		e.log.Error("schedule secret check", "secret", c.Name, "err", err)
		return true
	}
	if !moved {
		// Saved or removed since it was loaded: its new settings set their
		// own next time (and saving runs a check).
		return true
	}
	if run(c.Owner, c.Name, ReasonSchedule) {
		return true
	}
	// Background: e.ctx may already be cancelled by Shutdown's deadline.
	if _, err := e.store.SetSecretCheckNext(context.Background(), c.Owner, c.Name, c.Generation, c.NextAt); err != nil {
		e.log.Error("unschedule secret check", "secret", c.Name, "err", err)
	}
	return false
}

func (e *Engine) isClosing() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.closing
}

// RunCheck starts a check of owner's secret name in the background. Only
// one check of a secret runs at a time: another request while one runs is
// dropped, except a new value or new settings, which make the running
// check's result stale and queue a fresh check after it. It reports false
// only when the engine is shutting down and won't check it at all.
func (e *Engine) RunCheck(owner, name, reason string) bool {
	if e.ctx.Err() != nil {
		return false
	}
	k := checkKey{owner, name}
	e.mu.Lock()
	if e.closing {
		e.mu.Unlock()
		return false
	}
	if f, ok := e.checking[k]; ok {
		if reason == ReasonSaved || reason == ReasonReplaced {
			f.rerun = reason
		}
		e.mu.Unlock()
		return true
	}
	f := &checkFlight{}
	e.checking[k] = f
	e.wg.Add(1)
	e.mu.Unlock()
	go func() {
		defer e.wg.Done()
		for reason != "" {
			stale := e.runCheck(k, reason)
			e.mu.Lock()
			next := f.rerun
			f.rerun = ""
			if next == "" && stale {
				next = reason
			}
			if next == "" || e.ctx.Err() != nil {
				delete(e.checking, k)
				next = ""
			}
			e.mu.Unlock()
			reason = next
		}
	}()
	return true
}

// checksInFlight is how many secrets are being checked.
func (e *Engine) checksInFlight() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.checking)
}

// suspect starts a check of each of owner's secrets in names whose check
// counts status as a bad token, at most once per secret every suspectEvery.
func (e *Engine) suspect(owner string, names []string, status int, ruleName string) {
	if owner == "" {
		return
	}
	for _, name := range names {
		c, err := e.store.GetSecretCheck(e.ctx, owner, name)
		if err != nil || !c.IsBad(status) {
			continue
		}
		k := checkKey{owner, name}
		e.mu.Lock()
		last, seen := e.suspected[k]
		if seen && time.Since(last) < suspectEvery {
			e.mu.Unlock()
			continue
		}
		e.suspected[k] = time.Now()
		e.mu.Unlock()
		e.RunCheck(owner, name, SuspectReason(status, ruleName))
	}
}

// runCheck runs one check, records it as an event and run, and moves the
// secret's state. stale is true when the result was discarded because the
// value or the settings changed while it ran (and the check still exists).
func (e *Engine) runCheck(k checkKey, reason string) (stale bool) {
	ctx, bg := e.ctx, context.Background()
	c, err := e.store.GetSecretCheck(ctx, k.owner, k.name)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) && ctx.Err() == nil {
			e.log.Error("load secret check", "secret", k.name, "err", err)
		}
		return false
	}
	name := k.name
	ev := yoursix.Event{
		EventTopic: store.CheckTopic, EventCode: store.CheckCode, EventDescription: "Secret check · " + name,
		EventOccurred: time.Now().UTC().Format(time.RFC3339), EventData: map[string]any{"secret": name, "reason": reason},
	}
	raw, _ := json.Marshal(ev)
	row, _, err := e.store.InsertEvent(ctx, ev, raw, "check: "+reason, true)
	if err != nil {
		e.log.Error("record secret check", "secret", name, "err", err)
		return false
	}
	r := rules.Rule{Name: "Secret check: " + name, Actions: []rules.Action{c.Action()}, UpdatedBy: k.owner}
	runID, err := e.store.StartRun(ctx, row, r, store.RunRunning)
	if err != nil {
		e.log.Error("start secret check", "secret", name, "err", err)
		return false
	}
	e.changed(row)

	select {
	case e.sem <- struct{}{}:
	case <-ctx.Done():
		_ = e.store.FinishRun(bg, runID, store.RunFailed, nil)
		e.changed(row)
		return false
	}
	defer func() { <-e.sem }()

	onStart, _ := e.stepTracker(row, runID)
	data := ev.TemplateData(r.Name)
	var steps []actions.StepResult
	var o store.CheckOutcome
	if why := e.checkUnusable(ctx, c); why != "" {
		o = store.CheckOutcome{Result: store.ResultCouldntCheck, Error: why}
	} else {
		steps, _ = e.runner.RunWith(ctx, r.Actions, data, actions.RunOptions{
			Secrets:     e.secrets.LookupForCheck(ctx, k.owner),
			Owner:       k.owner,
			OnStep:      e.progress(row, runID),
			OnStepStart: onStart,
			NoRule:      true,
		})
		o = classifyCheck(c, steps)
	}
	o.EventRow, o.At = row, time.Now()

	before, applied, err := e.store.RecordSecretCheck(bg, k.owner, name, c.Generation, o)
	var note string
	switch {
	case errors.Is(err, store.ErrNotFound):
		note = "Result discarded: the check was removed while it ran."
	case err != nil:
		e.log.Error("save secret check result", "secret", name, "err", err)
		note = "Couldn't save the result: " + err.Error()
	case !applied:
		note = "Result discarded: the value or the check changed while it ran. Checking again."
		stale = true
	default:
		note = checkNote(name, before, o, c)
		if o.Result == store.ResultBadToken && before != store.CheckInvalid && len(c.OnInvalid) > 0 {
			steps = e.runInvalidAlert(row, runID, c, data, steps, o, reason)
			// The alert runs only once, so say so when it didn't get through.
			for _, s := range steps {
				if s.OnFailure && !s.OK && !s.Skipped && s.Error != "" {
					note += " Alert failed: " + s.Error
					e.log.Warn("secret check alert failed", "secret", name, "err", s.Error)
					break
				}
			}
		}
	}

	status := store.RunFailed
	if o.Result == store.ResultPassed {
		status = store.RunOK
	}
	if err := e.store.FinishRun(bg, runID, status, steps); err != nil {
		e.log.Error("finish secret check", "secret", name, "err", err)
	}
	if err := e.store.SetRunNote(bg, runID, note); err != nil {
		e.log.Error("note secret check", "secret", name, "err", err)
	}
	e.log.Info("secret checked", "secret", name, "reason", reason, "result", o.Result, "status", o.Status, "applied", applied)
	e.changed(row)
	return stale
}

// checkUnusable says why c's saved action can't check its secret, or "".
func (e *Engine) checkUnusable(ctx context.Context, c store.CheckView) string {
	sr, err := e.store.SavedRequest(ctx, c.RequestID)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Sprintf("saved action #%d no longer exists", c.RequestID)
	}
	if err != nil {
		return err.Error()
	}
	if sr.Request.Type == rules.ActionDelay {
		return fmt.Sprintf("saved action %q is a wait", sr.Name)
	}
	refs, err := actions.SavedSecretRefs(ctx, e.store, sr)
	if err != nil {
		return err.Error()
	}
	if !slices.Contains(refs, c.Name) {
		return fmt.Sprintf(`saved action %q doesn't use {{ secret %q }}`, sr.Name, c.Name)
	}
	return ""
}

// classifyCheck reads the check's one step: passed, a bad-token status, or
// anything else (couldn't check).
func classifyCheck(c store.CheckView, steps []actions.StepResult) store.CheckOutcome {
	if len(steps) == 0 {
		return store.CheckOutcome{Result: store.ResultCouldntCheck, Error: "nothing ran"}
	}
	s := steps[0]
	switch {
	case s.OK:
		return store.CheckOutcome{Result: store.ResultPassed, Status: s.Status}
	case s.Status != 0 && c.IsBad(s.Status):
		return store.CheckOutcome{Result: store.ResultBadToken, Status: s.Status, Error: s.Error}
	default:
		return store.CheckOutcome{Result: store.ResultCouldntCheck, Status: s.Status, Error: s.Error}
	}
}

// checkNote is the line shown with a check's run.
func checkNote(name, before string, o store.CheckOutcome, c store.CheckView) string {
	switch o.Result {
	case store.ResultPassed:
		return name + " is valid."
	case store.ResultBadToken:
		if before == store.CheckInvalid {
			return fmt.Sprintf("%s is still invalid (HTTP %d).", name, o.Status)
		}
		return fmt.Sprintf("Marked %s invalid (HTTP %d).", name, o.Status)
	}
	why := o.Error
	if o.Status != 0 && !c.IsBad(o.Status) {
		why = fmt.Sprintf("HTTP %d isn't a bad-token status", o.Status)
	}
	return fmt.Sprintf("Couldn't check: %s. %s unchanged.", why, name)
}

// runInvalidAlert runs the check's on-invalid actions with .check set and
// returns the run's steps with theirs appended, marked OnFailure.
func (e *Engine) runInvalidAlert(row, runID int64, c store.CheckView, data map[string]any, main []actions.StepResult, o store.CheckOutcome, reason string) []actions.StepResult {
	data["check"] = map[string]any{
		"secret": c.Name, "status": o.Status, "error": o.Error, "reason": reason, "at": o.At.UTC().Format(time.RFC3339),
	}
	mark := func(extra []actions.StepResult) []actions.StepResult {
		out := append(slices.Clip(main), extra...)
		for i := len(main); i < len(out); i++ {
			out[i].Index += len(main)
			out[i].OnFailure = true
		}
		return out
	}
	save := e.progress(row, runID)
	onStart, _ := e.stepTracker(row, runID)
	extra, _ := e.runner.RunWith(e.ctx, c.OnInvalid, data, actions.RunOptions{
		Secrets:     e.secrets.LookupFor(e.ctx, c.Owner),
		Owner:       c.Owner,
		OnStep:      func(s []actions.StepResult) { save(mark(s)) },
		OnStepStart: func(i int, a rules.Action, until time.Time) { onStart(i+len(main), a, until) },
		InOnFailure: true,
		NoRule:      true,
	})
	return mark(extra)
}
