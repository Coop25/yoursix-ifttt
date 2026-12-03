// Package engine connects received events to rules and runs their actions.
package engine

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"yoursix-ifttt/internal/actions"
	"yoursix-ifttt/internal/rules"
	"yoursix-ifttt/internal/secrets"
	"yoursix-ifttt/internal/store"
	"yoursix-ifttt/internal/yoursix"
)

// Rule runs are bounded so a burst of motion events cannot open hundreds of
// concurrent connections to a camera.
const maxConcurrentRuns = 16

type Engine struct {
	store   *store.Store
	runner  *actions.Runner
	secrets *secrets.Manager
	log     *slog.Logger

	sem chan struct{}
	wg  sync.WaitGroup

	// ctx outlives individual webhook requests; cancelled on shutdown.
	ctx    context.Context
	cancel context.CancelFunc

	// OnChange, if set, is told whenever an event or one of its runs changes
	// (received, run started, step finished, run finished), so the UI can be
	// updated live. Set it before the engine handles events.
	OnChange func(eventRow int64)

	// mu guards the per-rule scheduling state below.
	mu           sync.Mutex
	lastFired    map[int64]time.Time // when the last run started
	lastFinished map[int64]time.Time // when the last run finished
	running      map[int64]int       // in-flight runs per rule
	watchers     map[*watcher]struct{}
	checking     map[checkKey]*checkFlight // secret checks in progress
	suspected    map[checkKey]time.Time    // last check started by a rule step
	// closing is set when Shutdown begins: no new secret checks start, so
	// none can be added to wg while Shutdown waits on it.
	closing bool
	// schedStop stops the check scheduler; schedDone closes when it has.
	schedStop, schedDone chan struct{}
}

// watcher is a watched delay waiting for events that match trigger.
type watcher struct {
	trigger rules.Trigger
	events  chan yoursix.Event
}

// watchBuffer is how many matches a watched delay can fall behind by (while
// its actions run) before further ones are dropped.
const watchBuffer = 32

func New(s *store.Store, r *actions.Runner, sm *secrets.Manager, log *slog.Logger) *Engine {
	// Saved requests ("request" actions) come from the same store as the rules.
	if r.Requests == nil {
		r.Requests = s
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &Engine{
		store:        s,
		secrets:      sm,
		runner:       r,
		log:          log,
		sem:          make(chan struct{}, maxConcurrentRuns),
		ctx:          ctx,
		cancel:       cancel,
		lastFired:    map[int64]time.Time{},
		lastFinished: map[int64]time.Time{},
		running:      map[int64]int{},
		watchers:     map[*watcher]struct{}{},
		checking:     map[checkKey]*checkFlight{},
		suspected:    map[checkKey]time.Time{},
	}
	// Seed cooldowns so a restart doesn't immediately re-fire.
	if all, err := s.ListRules(ctx); err == nil {
		for _, r := range all {
			if r.LastFiredAt != nil {
				e.lastFired[r.ID] = *r.LastFiredAt
			}
			if r.LastFinishedAt != nil {
				e.lastFinished[r.ID] = *r.LastFinishedAt
			}
		}
	}
	return e
}

// Result summarises what Dispatch did with an event.
type Result struct {
	EventRow  int64   `json:"eventRow"`
	Duplicate bool    `json:"duplicate"`
	Matched   []int64 `json:"matchedRules"`
}

// Dispatch records ev and starts every matching enabled rule asynchronously.
func (e *Engine) Dispatch(ctx context.Context, ev yoursix.Event, raw []byte, sourceIP string, test bool) (Result, error) {
	row, dup, err := e.store.InsertEvent(ctx, ev, raw, sourceIP, test)
	if err != nil {
		return Result{}, err
	}
	res := Result{EventRow: row, Duplicate: dup, Matched: []int64{}}
	if dup {
		e.log.Info("duplicate event ignored", "eventId", ev.EventID, "event", ev.Key())
		return res, nil
	}
	e.notifyWatchers(ev)

	enabled, err := e.store.EnabledRules(ctx)
	if err != nil {
		return res, err
	}
	for _, r := range enabled {
		if !r.Trigger.Matches(ev) {
			continue
		}
		res.Matched = append(res.Matched, r.ID)
		skip := ""
		if !e.inHours(ctx, r, eventTime(ev, time.Now())) {
			skip = store.RunOffHours
		} else {
			skip = e.claim(r)
		}
		if skip != "" {
			if _, err := e.store.StartRun(ctx, row, r, skip); err != nil {
				e.log.Error("record skipped run", "rule", r.Name, "err", err)
			}
			e.log.Info("rule skipped", "rule", r.Name, "reason", skip, "event", ev.Key())
			continue
		}
		e.startRun(row, r, ev)
	}
	e.log.Info("event received", "event", ev.Key(), "eventId", ev.EventID, "matched", len(res.Matched), "test", test)
	e.changed(row)
	return res, nil
}

// StartTestRun runs one rule against ev in the background, ignoring
// enabled/trigger/cooldown (the UI's "Test" button). It returns as soon as
// the run is recorded; poll the store for its progress. The run uses the
// engine's context, not the request's, so a proxy timing out the HTTP
// request (e.g. Cloudflare's 100s limit) can't cancel it midway.
func (e *Engine) StartTestRun(ctx context.Context, r rules.Rule, ev yoursix.Event, raw []byte, sourceIP string) (store.RunView, error) {
	return e.startTestRun(ctx, r, ev, raw, sourceIP, false)
}

// StartSavedActionTestRun is StartTestRun for a saved action tested on its
// own: r is a throwaway rule, so watches that follow the rule have nothing
// to follow.
func (e *Engine) StartSavedActionTestRun(ctx context.Context, r rules.Rule, ev yoursix.Event, raw []byte, sourceIP string) (store.RunView, error) {
	return e.startTestRun(ctx, r, ev, raw, sourceIP, true)
}

func (e *Engine) startTestRun(ctx context.Context, r rules.Rule, ev yoursix.Event, raw []byte, sourceIP string, noRule bool) (store.RunView, error) {
	row, _, err := e.store.InsertEvent(ctx, ev, raw, sourceIP, true)
	if err != nil {
		return store.RunView{}, err
	}
	runID, err := e.store.StartRun(ctx, row, r, store.RunRunning)
	if err != nil {
		return store.RunView{}, err
	}
	e.changed(row)

	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		e.execute(row, runID, r, ev, noRule)
	}()
	return store.RunView{ID: runID, EventRow: row, RuleID: r.ID, RuleName: r.Name, Status: store.RunRunning, Steps: []actions.StepResult{}}, nil
}

// stepTracker records which step a run is on (and, for a delay, when it
// ends), so the UI can show live progress and a countdown. onWatch updates
// a watched delay's matches and end time; a restart restarts its countdown.
//
// A busy camera can match many times a second, so a watch's updates are
// saved at most once per watchSaveEvery; the latest one is saved when the
// interval is up.
func (e *Engine) stepTracker(row, runID int64) (onStart func(int, rules.Action, time.Time), onWatch func(int, rules.Action, actions.WatchResult, time.Time)) {
	var (
		mu       sync.Mutex // the trailing save runs on a timer goroutine
		started  time.Time
		restarts int
		lastSave time.Time
		pending  *store.StepInProgress
		trailing *time.Timer
	)
	save := func(cur store.StepInProgress) { // with mu held
		lastSave = time.Now()
		if err := e.store.UpdateRunCurrent(context.Background(), runID, cur); err != nil {
			e.log.Error("save current step", "run", runID, "err", err)
		}
		e.changed(row)
	}
	onStart = func(i int, a rules.Action, until time.Time) {
		mu.Lock()
		defer mu.Unlock()
		pending = nil // superseded by the new step
		started, restarts = time.Now(), 0
		cur := store.StepInProgress{Index: i, Type: a.Type, Name: e.stepLabel(a), StartedAt: started}
		if !until.IsZero() {
			cur.Until = &until
		}
		save(cur)
	}
	onWatch = func(i int, a rules.Action, w actions.WatchResult, until time.Time) {
		mu.Lock()
		defer mu.Unlock()
		if w.Restarts != restarts {
			started, restarts = time.Now(), w.Restarts
		}
		cur := store.StepInProgress{Index: i, Type: a.Type, Name: e.stepLabel(a), StartedAt: started, Until: &until,
			Matches: w.Matches, Restarts: w.Restarts}
		wait := watchSaveEvery - time.Since(lastSave)
		if wait <= 0 {
			pending = nil
			save(cur)
			return
		}
		if pending == nil {
			if trailing != nil {
				trailing.Stop()
			}
			trailing = time.AfterFunc(wait, func() {
				mu.Lock()
				defer mu.Unlock()
				if pending != nil {
					save(*pending)
					pending = nil
				}
			})
		}
		pending = &cur
	}
	return onStart, onWatch
}

// watchSaveEvery limits how often a watched delay's live progress is saved.
const watchSaveEvery = time.Second

// watch subscribes a watched delay to events matching t, until stop.
func (e *Engine) watch(t rules.Trigger) (<-chan yoursix.Event, func()) {
	w := &watcher{trigger: t, events: make(chan yoursix.Event, watchBuffer)}
	e.mu.Lock()
	e.watchers[w] = struct{}{}
	e.mu.Unlock()
	return w.events, func() {
		e.mu.Lock()
		delete(e.watchers, w)
		e.mu.Unlock()
	}
}

// notifyWatchers passes ev to every watched delay it matches. A delay that's
// too far behind misses it rather than holding up the webhook.
func (e *Engine) notifyWatchers(ev yoursix.Event) {
	e.mu.Lock()
	list := make([]*watcher, 0, len(e.watchers))
	for w := range e.watchers {
		list = append(list, w)
	}
	e.mu.Unlock()
	for _, w := range list {
		if !w.trigger.Matches(ev) {
			continue
		}
		select {
		case w.events <- ev:
		default:
			e.log.Warn("watched delay is behind; event dropped", "event", ev.Key(), "eventId", ev.EventID)
		}
	}
}

func (e *Engine) stepLabel(a rules.Action) string {
	if a.Name != "" {
		return a.Name
	}
	switch a.Type {
	case rules.ActionRequest:
		if sr, err := e.store.SavedRequest(context.Background(), a.RequestID); err == nil {
			return sr.Name
		}
		return "Saved action"
	case rules.ActionDelay:
		return "Delay"
	case rules.ActionDiscord:
		return "Discord message"
	}
	return "HTTP request"
}

// progress saves a run's completed steps as it goes, so the UI can show
// long runs live.
func (e *Engine) progress(row, runID int64) func([]actions.StepResult) {
	return func(steps []actions.StepResult) {
		if err := e.store.UpdateRunSteps(context.Background(), runID, steps); err != nil {
			e.log.Error("save run progress", "run", runID, "err", err)
		}
		e.changed(row)
	}
}

func (e *Engine) finish(row, runID int64, r rules.Rule, ev yoursix.Event, steps []actions.StepResult, ok bool) {
	status := store.RunOK
	if !ok {
		status = store.RunFailed
	}
	if err := e.store.FinishRun(context.Background(), runID, status, steps); err != nil {
		e.log.Error("finish run", "rule", r.Name, "err", err)
	}
	e.log.Info("rule ran", "rule", r.Name, "status", status, "event", ev.Key())
	e.changed(row)
}

// claim decides whether r may run now. It returns "" and reserves the run
// (marking it in flight and starting its cooldown) when allowed, or the
// status to record when the event must be accepted but not acted on.
// Check and reserve happen under one lock so two events arriving together
// cannot both slip through.
func (e *Engine) claim(r rules.Rule) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()

	if r.SkipIfRunning && e.running[r.ID] > 0 {
		return store.RunBusy
	}
	if r.CooldownSeconds > 0 {
		window := time.Duration(r.CooldownSeconds) * time.Second
		if r.CooldownFrom == rules.CooldownFromFinish {
			// The window only opens once the previous run is done.
			if e.running[r.ID] > 0 {
				return store.RunCooldown
			}
			if last, ok := e.lastFinished[r.ID]; ok && now.Sub(last) < window {
				return store.RunCooldown
			}
		} else if last, ok := e.lastFired[r.ID]; ok && now.Sub(last) < window {
			return store.RunCooldown
		}
	}

	e.lastFired[r.ID] = now
	e.running[r.ID]++
	return ""
}

// release marks one run of ruleID finished.
func (e *Engine) release(ruleID int64) time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	if e.running[ruleID]--; e.running[ruleID] <= 0 {
		delete(e.running, ruleID)
	}
	e.lastFinished[ruleID] = now
	return now
}

// Running reports how many runs of ruleID are in flight.
func (e *Engine) Running(ruleID int64) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.running[ruleID]
}

func (e *Engine) startRun(row int64, r rules.Rule, ev yoursix.Event) {
	runID, err := e.store.StartRun(e.ctx, row, r, store.RunRunning)
	if err != nil {
		e.log.Error("start run", "rule", r.Name, "err", err)
		e.release(r.ID)
		return
	}
	_ = e.store.MarkRuleFired(e.ctx, r.ID, time.Now())

	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer func() {
			done := e.release(r.ID)
			_ = e.store.MarkRuleFinished(context.Background(), r.ID, done)
		}()
		select {
		case e.sem <- struct{}{}:
		case <-e.ctx.Done():
			_ = e.store.FinishRun(context.Background(), runID, store.RunFailed, nil)
			e.changed(row)
			return
		}
		defer func() { <-e.sem }()
		e.execute(row, runID, r, ev, false)
	}()
}

// execute runs a rule's actions, then its on-failure actions if a step
// failed that wasn't set to continue on error, recording progress as it
// goes. On-failure steps are appended to the run's steps, marked
// OnFailure; the run still counts as failed.
func (e *Engine) execute(row, runID int64, r rules.Rule, ev yoursix.Event, noRule bool) {
	data := ev.TemplateData(r.Name)
	onStart, onWatch := e.stepTracker(row, runID)
	opts := actions.RunOptions{
		Secrets:     e.secrets.LookupFor(e.ctx, r.UpdatedBy),
		Owner:       r.UpdatedBy,
		OnStep:      e.progress(row, runID),
		OnStepStart: onStart,
		Watch:       e.watch,
		RuleTrigger: r.Trigger,
		NoRule:      noRule,
		OnWatch:     onWatch,
		// A bad-token status on a step that used a checked secret checks it now.
		OnSecretStatus: func(names []string, status int) { e.suspect(r.UpdatedBy, names, status, r.Name) },
	}
	steps, ok := e.runner.RunWith(e.ctx, r.Actions, data, opts)
	failure, failed := FailureData(steps, r.Actions)
	if !ok && failed && len(r.OnFailure) > 0 && e.ctx.Err() == nil {
		data["failure"] = failure
		main := steps
		mark := func(extra []actions.StepResult) []actions.StepResult {
			out := append(slices.Clip(main), extra...)
			for i := len(main); i < len(out); i++ {
				out[i].Index += len(main)
				out[i].OnFailure = true
			}
			return out
		}
		save, started := opts.OnStep, opts.OnStepStart
		opts.OnStep = func(s []actions.StepResult) { save(mark(s)) }
		opts.OnStepStart = func(i int, a rules.Action, until time.Time) { started(i+len(main), a, until) }
		opts.InOnFailure = true
		extra, _ := e.runner.RunWith(e.ctx, r.OnFailure, data, opts)
		steps = mark(extra)
	}
	e.finish(row, runID, r, ev, steps, ok)
}

// FailureData is what on-failure actions see as .failure: the name, 1-based
// number and error of the step that stopped the run. Failures of steps set
// to continue on error were chosen to be ignored, so they don't count;
// failed is false when there's no other failure.
func FailureData(steps []actions.StepResult, acts []rules.Action) (failure map[string]any, failed bool) {
	for _, s := range steps {
		if s.OK || s.Skipped || s.Error == "" {
			continue
		}
		if s.Index < len(acts) && acts[s.Index].ContinueOnError {
			continue
		}
		name := s.Name
		if name == "" {
			name = s.Type
		}
		return map[string]any{"step": name, "stepNumber": s.Index + 1, "error": s.Error}, true
	}
	return nil, false
}

func (e *Engine) changed(row int64) {
	if e.OnChange != nil && row > 0 {
		e.OnChange(row)
	}
}

// Shutdown cancels in-flight runs and waits for them, up to ctx's deadline.
func (e *Engine) Shutdown(ctx context.Context) {
	// Stop starting secret checks before waiting on the runs in flight.
	e.mu.Lock()
	already := e.closing
	e.closing = true
	stop, stopped := e.schedStop, e.schedDone
	e.mu.Unlock()
	if stop != nil && !already {
		close(stop)
		select {
		case <-stopped:
		case <-ctx.Done():
			e.cancel() // unblocks the scheduler's store calls
			<-stopped
		}
	}
	done := make(chan struct{})
	go func() {
		// Give in-flight runs a chance to finish before cancelling them.
		e.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		e.cancel()
		<-done
	}
	e.cancel()
}

// Forget drops cooldown state for a deleted rule.
func (e *Engine) Forget(ruleID int64) {
	e.mu.Lock()
	delete(e.lastFired, ruleID)
	delete(e.lastFinished, ruleID)
	e.mu.Unlock()
}

// WatchPreview is the preview of a watched delay's actions.
type WatchPreview struct {
	Actions   [][]actions.PreviewField `json:"actions,omitempty"`
	IfNoMatch [][]actions.PreviewField `json:"ifNoMatch,omitempty"`
}

// Preview renders every templated value of r's actions (and on-failure
// actions) against ev, without running anything. Secrets show as
// placeholders. On-failure actions see a sample .failure for step 1.
// watches holds the previews of watched delays' actions by action index;
// they see a sample .watch in which ev matched once (or, if nothing
// matched, never).
func (e *Engine) Preview(ctx context.Context, r rules.Rule, ev yoursix.Event) (acts, onFailure [][]actions.PreviewField, watches map[int]WatchPreview) {
	data := ev.TemplateData(r.Name)
	for i, a := range r.Actions {
		acts = append(acts, e.runner.Preview(ctx, a, data))
		if a.Type == rules.ActionRequest {
			// A saved wait that watches gives later steps .watch too. Its own
			// watch actions are previewed in the saved action's editor.
			if sr, err := e.store.SavedRequest(ctx, a.RequestID); err == nil && sr.Request.Type == rules.ActionDelay && sr.Request.Watch != nil {
				data["watch"] = actions.WatchData(actions.WatchResult{Matches: 1, Stopped: sr.Request.Watch.Stop}, &ev, 0)
			}
			continue
		}
		if a.Watch == nil {
			continue
		}
		matched := maps.Clone(data)
		matched["watch"] = actions.WatchData(actions.WatchResult{Matches: 1, Stopped: a.Watch.Stop}, &ev, 0)
		if len(a.Watch.Actions)+len(a.Watch.IfNoMatch) > 0 {
			if watches == nil {
				watches = map[int]WatchPreview{}
			}
			var wp WatchPreview
			for _, w := range a.Watch.Actions {
				wp.Actions = append(wp.Actions, e.runner.Preview(ctx, w, matched))
			}
			quiet := maps.Clone(data)
			quiet["watch"] = actions.WatchData(actions.WatchResult{}, nil, time.Duration(a.DelayMillis)*time.Millisecond)
			for _, w := range a.Watch.IfNoMatch {
				wp.IfNoMatch = append(wp.IfNoMatch, e.runner.Preview(ctx, w, quiet))
			}
			watches[i] = wp
		}
		// Later steps see the same sample.
		data["watch"] = matched["watch"]
	}
	if len(r.OnFailure) > 0 {
		first := "Action 1"
		if len(r.Actions) > 0 && r.Actions[0].Name != "" {
			first = r.Actions[0].Name
		}
		data["failure"] = map[string]any{"step": first, "stepNumber": 1, "error": "sample error: connection refused"}
		for _, a := range r.OnFailure {
			onFailure = append(onFailure, e.runner.Preview(ctx, a, data))
		}
	}
	return acts, onFailure, watches
}

// eventTime is when ev happened, for schedule checks: its eventOccurred,
// so a replayed or late event is judged by the hours it belongs to. A
// missing, unreadable or future time (clock skew) counts as now.
func eventTime(ev yoursix.Event, now time.Time) time.Time {
	if t := ev.OccurredAt(); !t.IsZero() && !t.After(now) {
		return t
	}
	return now
}

// inHours reports whether r may run for an event at t under its schedule,
// if it has one. A schedule that can't be read (it can't be deleted while
// in use, so this means a database problem) doesn't block the rule.
func (e *Engine) inHours(ctx context.Context, r rules.Rule, t time.Time) bool {
	if r.ScheduleID == 0 {
		return true
	}
	sc, err := e.store.Schedule(ctx, r.ScheduleID)
	if err != nil {
		e.log.Error("load schedule", "rule", r.Name, "schedule", r.ScheduleID, "err", err)
		return true
	}
	return sc.Active(t)
}
