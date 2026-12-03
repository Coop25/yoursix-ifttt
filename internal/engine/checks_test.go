package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"yoursix-ifttt/internal/actions"
	"yoursix-ifttt/internal/rules"
	"yoursix-ifttt/internal/secrets"
	"yoursix-ifttt/internal/store"
	"yoursix-ifttt/internal/yoursix"
)

// checkHarness has a stored secret API_TOKEN owned by u1, a saved action
// "Who am I" that sends it to a target whose status the test sets, and a
// check on API_TOKEN that runs that action and alerts a second target.
type checkHarness struct {
	t      *testing.T
	ctx    context.Context
	eng    *Engine
	st     *store.Store
	sm     *secrets.Manager
	status atomic.Int32 // the target's answer, read when a request arrives
	// ruleStatus, if set, answers rule steps (path /rule) instead of status.
	ruleStatus  atomic.Int32
	alertStatus atomic.Int32
	hits        atomic.Int32
	alerts      atomic.Int32
	mu          sync.Mutex
	gate        chan struct{} // while set, the target waits on it
	url         string
	alert       string
	reqID       int64
}

func newCheckHarness(t *testing.T) *checkHarness {
	t.Helper()
	h := &checkHarness{t: t, ctx: context.Background()}
	h.status.Store(200)
	h.alertStatus.Store(http.StatusNoContent)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.hits.Add(1)
		status := h.status.Load()
		if rs := h.ruleStatus.Load(); rs != 0 && r.URL.Path == "/rule" {
			status = rs
		}
		h.mu.Lock()
		gate := h.gate
		h.mu.Unlock()
		if gate != nil {
			<-gate
		}
		w.WriteHeader(int(status))
	}))
	t.Cleanup(target.Close)
	alert := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.alerts.Add(1)
		w.WriteHeader(int(h.alertStatus.Load()))
	}))
	t.Cleanup(alert.Close)
	h.url, h.alert = target.URL, alert.URL

	st, err := store.Open(filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, err := secrets.NewBox(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	h.st, h.sm = st, secrets.NewManager(box, st)
	h.eng = New(st, actions.NewRunner("", "test"), h.sm, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() {
		h.release()
		h.eng.Shutdown(context.Background())
	})
	if _, err := h.sm.Put(h.ctx, "u1", "alice", "API_TOKEN", "tok-123"); err != nil {
		t.Fatal(err)
	}
	sr, err := st.CreateRequest(h.ctx, rules.SavedRequest{Name: "Who am I", Request: rules.Action{Type: rules.ActionHTTP, URL: h.url,
		Headers: map[string]string{"Authorization": `Bearer {{ secret "API_TOKEN" }}`}}}, store.Editor{ID: "u1", Name: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	h.reqID = sr.ID
	c := rules.SecretCheck{IntervalSeconds: 3600, RequestID: sr.ID,
		OnInvalid: []rules.Action{{Type: rules.ActionDiscord, WebhookURL: h.alert, Message: "{{ .check.secret }} died: {{ .check.status }}"}}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutSecretCheck(h.ctx, "u1", "API_TOKEN", c, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *checkHarness) hold() {
	h.mu.Lock()
	h.gate = make(chan struct{})
	h.mu.Unlock()
}

func (h *checkHarness) release() {
	h.mu.Lock()
	if h.gate != nil {
		close(h.gate)
		h.gate = nil
	}
	h.mu.Unlock()
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// check runs a check and waits for every check to finish.
func (h *checkHarness) check(reason string) store.CheckView {
	h.t.Helper()
	h.eng.RunCheck("u1", "API_TOKEN", reason)
	h.idle()
	c, err := h.st.GetSecretCheck(h.ctx, "u1", "API_TOKEN")
	if err != nil {
		h.t.Fatal(err)
	}
	return c
}

func (h *checkHarness) idle() {
	h.t.Helper()
	waitFor(h.t, "checks to finish", func() bool { return h.eng.checksInFlight() == 0 })
}

// checkRuns returns the runs of every recorded check, oldest first.
func (h *checkHarness) checkRuns() []store.RunView {
	h.t.Helper()
	evs, err := h.st.ListEvents(h.ctx, 100, 0)
	if err != nil {
		h.t.Fatal(err)
	}
	var out []store.RunView
	for i := len(evs) - 1; i >= 0; i-- {
		if store.IsCheckEvent(evs[i].Topic, evs[i].Code) {
			if !evs[i].Test {
				h.t.Fatalf("check event %d isn't marked test", evs[i].ID)
			}
			out = append(out, evs[i].Runs...)
		}
	}
	return out
}

func (h *checkHarness) lastNote() string {
	h.t.Helper()
	runs := h.checkRuns()
	if len(runs) == 0 {
		h.t.Fatal("no check runs")
	}
	return runs[len(runs)-1].Note
}

// ruleUsingSecret saves an enabled rule, owned by u1, whose one step sends
// API_TOKEN to the target.
func (h *checkHarness) ruleUsingSecret() rules.Rule {
	h.t.Helper()
	v, err := h.st.CreateRule(h.ctx, rules.Rule{Name: "Pan to shop", Enabled: true,
		Trigger: rules.Trigger{Topics: []string{"device"}, Codes: []string{"vmd"}},
		Actions: []rules.Action{{Type: rules.ActionHTTP, URL: h.url + "/rule", Headers: map[string]string{"Authorization": `Bearer {{ secret "API_TOKEN" }}`}}},
	}, store.Editor{ID: "u1", Name: "alice"})
	if err != nil {
		h.t.Fatal(err)
	}
	return v.Rule
}

func (h *checkHarness) fireAndWait(ruleID int64) store.RunView {
	h.t.Helper()
	ev := yoursix.Sample(yoursix.TopicDevice, "vmd")
	ev.EventID = ""
	raw, _ := json.Marshal(ev)
	res, err := h.eng.Dispatch(h.ctx, ev, raw, "test", false)
	if err != nil {
		h.t.Fatal(err)
	}
	waitFor(h.t, "the rule run", func() bool { return h.eng.Running(ruleID) == 0 })
	got, err := h.st.GetEvent(h.ctx, res.EventRow)
	if err != nil || len(got.Runs) != 1 {
		h.t.Fatalf("event runs = %+v, %v", got.Runs, err)
	}
	return got.Runs[0]
}

func TestNextCheckAt(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	if got := nextCheckAt(now.Add(-10*time.Minute), time.Hour, now); !got.Equal(now.Add(50 * time.Minute)) {
		t.Fatalf("on time: %v", got)
	}
	if got := nextCheckAt(now.Add(-3*time.Hour-time.Minute), time.Hour, now); !got.Equal(now.Add(time.Hour)) {
		t.Fatalf("three intervals overdue: %v", got)
	}
	if got := nextCheckAt(now.Add(-time.Hour), time.Hour, now); !got.Equal(now.Add(time.Hour)) {
		t.Fatalf("exactly due: %v", got)
	}
}

func TestCheckPassesThenGoesInvalidAlertOnce(t *testing.T) {
	h := newCheckHarness(t)
	c := h.check(ReasonCheckNow)
	if c.State != store.CheckValid || c.LastResult != store.ResultPassed || c.LastEventRow == 0 {
		t.Fatalf("after 200: %+v", c)
	}
	runs := h.checkRuns()
	if len(runs) != 1 || runs[0].Status != store.RunOK || runs[0].Note != "API_TOKEN is valid." || runs[0].RuleName != "Secret check: API_TOKEN" {
		t.Fatalf("runs = %+v", runs)
	}

	h.status.Store(401)
	c = h.check(ReasonCheckNow)
	if c.State != store.CheckInvalid || c.StateStatus != 401 {
		t.Fatalf("after 401: %+v", c)
	}
	if n := h.alerts.Load(); n != 1 {
		t.Fatalf("alerts = %d, want 1", n)
	}
	runs = h.checkRuns()
	last := runs[len(runs)-1]
	if last.Status != store.RunFailed || last.Note != "Marked API_TOKEN invalid (HTTP 401)." {
		t.Fatalf("invalid run = %+v", last)
	}
	if len(last.Steps) != 2 || !last.Steps[1].OnFailure || !last.Steps[1].OK {
		t.Fatalf("alert step missing from the run: %+v", last.Steps)
	}

	h.check(ReasonSchedule)
	if n := h.alerts.Load(); n != 1 {
		t.Fatalf("alerted again while already invalid: %d", n)
	}
	if note := h.lastNote(); note != "API_TOKEN is still invalid (HTTP 401)." {
		t.Fatalf("note = %q", note)
	}
}

func TestCheckCouldntCheckKeepsState(t *testing.T) {
	h := newCheckHarness(t)
	h.check(ReasonCheckNow)

	h.status.Store(502)
	c := h.check(ReasonCheckNow)
	if c.State != store.CheckValid || c.LastResult != store.ResultCouldntCheck || c.LastStatus != 502 || h.alerts.Load() != 0 {
		t.Fatalf("after 502: %+v alerts=%d", c, h.alerts.Load())
	}
	if note := h.lastNote(); note != "Couldn't check: HTTP 502 isn't a bad-token status. API_TOKEN unchanged." {
		t.Fatalf("note = %q", note)
	}

	// The saved action no longer sends the secret.
	sr, err := h.st.GetRequest(h.ctx, h.reqID)
	if err != nil {
		t.Fatal(err)
	}
	sr.Request.Headers = nil
	if _, err := h.st.UpdateRequest(h.ctx, sr.SavedRequest, store.Editor{ID: "u1", Name: "alice"}); err != nil {
		t.Fatal(err)
	}
	h.status.Store(401)
	before := h.hits.Load()
	c = h.check(ReasonCheckNow)
	if c.State != store.CheckValid || c.LastResult != store.ResultCouldntCheck || h.hits.Load() != before {
		t.Fatalf("check without the secret: %+v hits %d→%d", c, before, h.hits.Load())
	}
	if note := h.lastNote(); !strings.Contains(note, `doesn't use {{ secret "API_TOKEN" }}`) || !strings.HasSuffix(note, "API_TOKEN unchanged.") {
		t.Fatalf("note = %q", note)
	}
}

func TestInvalidSecretFailsRuleStepWithoutSending(t *testing.T) {
	h := newCheckHarness(t)
	h.status.Store(401)
	h.check(ReasonCheckNow)
	r := h.ruleUsingSecret()
	h.status.Store(200)
	before := h.hits.Load()
	run := h.fireAndWait(r.ID)
	if run.Status != store.RunFailed || len(run.Steps) != 1 || !strings.Contains(run.Steps[0].Error, "API_TOKEN was marked invalid by its check") {
		t.Fatalf("run = %+v", run)
	}
	if h.hits.Load() != before {
		t.Fatal("the step sent its request with an invalid secret")
	}
}

// The rule's steps get 401 but the check passes, so the secret stays valid
// and every step reports a bad status: only the 5-minute limit stops a
// check per step. Concurrent runs first, then more after the check is done.
func TestSuspectStartsOneCheck(t *testing.T) {
	h := newCheckHarness(t)
	r := h.ruleUsingSecret()
	h.ruleStatus.Store(401)
	ev := yoursix.Sample(yoursix.TopicDevice, "vmd")
	ev.EventID = ""
	raw, _ := json.Marshal(ev)
	for range 3 {
		if _, err := h.eng.Dispatch(h.ctx, ev, raw, "test", false); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "the rule runs", func() bool { return h.eng.Running(r.ID) == 0 })
	h.idle()
	for range 2 {
		h.fireAndWait(r.ID)
		h.idle()
	}
	if c, _ := h.st.GetSecretCheck(h.ctx, "u1", "API_TOKEN"); c.State != store.CheckValid {
		t.Fatalf("state %s, want valid (the check itself passes)", c.State)
	}
	runs := h.checkRuns()
	if len(runs) != 1 {
		t.Fatalf("check runs = %d, want 1", len(runs))
	}
	evs, _ := h.st.ListEvents(h.ctx, 100, 0)
	for _, ev := range evs {
		if store.IsCheckEvent(ev.Topic, ev.Code) && ev.SourceIP != `check: after HTTP 401 in "Pan to shop"` {
			t.Fatalf("check source = %q", ev.SourceIP)
		}
	}
}

func TestSuspectIgnoresOtherStatuses(t *testing.T) {
	h := newCheckHarness(t)
	r := h.ruleUsingSecret()
	h.status.Store(404)
	h.fireAndWait(r.ID)
	h.idle()
	if runs := h.checkRuns(); len(runs) != 0 {
		t.Fatalf("a 404 started a check: %+v", runs)
	}
}

func TestStaleCheckDiscardedAndRerun(t *testing.T) {
	h := newCheckHarness(t)
	h.status.Store(401)
	h.hold()
	h.eng.RunCheck("u1", "API_TOKEN", ReasonCheckNow)
	waitFor(t, "the check's request", func() bool { return h.hits.Load() == 1 })
	if _, err := h.sm.Put(h.ctx, "u1", "alice", "API_TOKEN", "tok-new"); err != nil {
		t.Fatal(err)
	}
	h.eng.RunCheck("u1", "API_TOKEN", ReasonReplaced)
	h.status.Store(200)
	h.release()
	h.idle()

	runs := h.checkRuns()
	if len(runs) != 2 {
		t.Fatalf("check runs = %d, want 2", len(runs))
	}
	if runs[0].Note != "Result discarded: the value or the check changed while it ran. Checking again." {
		t.Fatalf("first note = %q", runs[0].Note)
	}
	// The stale check really got a bad token, which must not have counted:
	// no invalid state in between, no alert.
	if len(runs[0].Steps) == 0 || runs[0].Steps[0].Status != 401 || len(runs[0].Steps) != 1 {
		t.Fatalf("stale run steps = %+v, want one step with HTTP 401 and no alert", runs[0].Steps)
	}
	c, _ := h.st.GetSecretCheck(h.ctx, "u1", "API_TOKEN")
	if c.State != store.CheckValid || h.alerts.Load() != 0 {
		t.Fatalf("after the rerun: %+v alerts=%d", c, h.alerts.Load())
	}
}

func TestCheckOfDeletedSecretStops(t *testing.T) {
	h := newCheckHarness(t)
	h.hold()
	h.eng.RunCheck("u1", "API_TOKEN", ReasonCheckNow)
	waitFor(t, "the check's request", func() bool { return h.hits.Load() == 1 })
	if err := h.sm.Delete(h.ctx, "u1", "API_TOKEN"); err != nil {
		t.Fatal(err)
	}
	h.release()
	h.idle()
	if runs := h.checkRuns(); len(runs) != 1 || runs[0].Note != "Result discarded: the check was removed while it ran." {
		t.Fatalf("check runs = %+v, want 1 saying it was removed", runs)
	}
	if h.hits.Load() != 1 {
		t.Fatalf("checked a deleted secret again: hits=%d", h.hits.Load())
	}
}

func TestSchedulerRunsDueOnce(t *testing.T) {
	h := newCheckHarness(t)
	c0, _ := h.st.GetSecretCheck(h.ctx, "u1", "API_TOKEN")
	if _, err := h.st.SetSecretCheckNext(h.ctx, "u1", "API_TOKEN", c0.Generation, time.Now().Add(-3*time.Hour-time.Minute)); err != nil {
		t.Fatal(err)
	}
	h.eng.StartChecks()
	waitFor(t, "the scheduled check", func() bool { return len(h.checkRuns()) == 1 })
	h.idle()
	c, _ := h.st.GetSecretCheck(h.ctx, "u1", "API_TOKEN")
	if d := time.Until(c.NextAt); d < 59*time.Minute || d > time.Hour {
		t.Fatalf("next check in %v, want about an hour", d)
	}
	if runs := h.checkRuns(); len(runs) != 1 || c.State != store.CheckValid {
		t.Fatalf("runs = %d, state %s", len(runs), c.State)
	}
}

func TestCheckEventNeverDispatched(t *testing.T) {
	h := newCheckHarness(t)
	// Matches every event.
	r, err := h.st.CreateRule(h.ctx, rules.Rule{Name: "Everything", Enabled: true,
		Actions: []rules.Action{{Type: rules.ActionHTTP, URL: h.alert}}}, store.Editor{ID: "u1", Name: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	h.check(ReasonCheckNow)
	for _, run := range h.checkRuns() {
		if run.RuleID == r.ID {
			t.Fatalf("a check event ran a rule: %+v", run)
		}
	}
	if h.alerts.Load() != 0 {
		t.Fatal("a check event reached a rule")
	}
}

// Once shutdown begins, no new check starts (Shutdown is waiting on the
// runs already going), and the scheduler has stopped.
func TestNoChecksStartDuringShutdown(t *testing.T) {
	h := newCheckHarness(t)
	h.eng.StartChecks()
	h.ruleUsingSecret()
	h.hold() // the rule's step waits, so Shutdown has a run to wait for
	ev := yoursix.Sample(yoursix.TopicDevice, "vmd")
	ev.EventID = ""
	raw, _ := json.Marshal(ev)
	if _, err := h.eng.Dispatch(h.ctx, ev, raw, "test", false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the rule's request", func() bool { return h.hits.Load() == 1 })
	shut := make(chan struct{})
	go func() {
		h.eng.Shutdown(context.Background())
		close(shut)
	}()
	waitFor(t, "shutdown to begin", func() bool {
		h.eng.mu.Lock()
		defer h.eng.mu.Unlock()
		return h.eng.closing
	})
	h.eng.RunCheck("u1", "API_TOKEN", ReasonCheckNow)
	if n := h.eng.checksInFlight(); n != 0 {
		t.Fatalf("a check started during shutdown (%d in flight)", n)
	}
	h.release()
	<-shut
	select {
	case <-h.eng.schedDone:
	default:
		t.Fatal("the scheduler is still running after Shutdown")
	}
}

// The alert is the only notice that a token died, and it runs once, so a
// failing alert is said in the run's note.
func TestFailedAlertIsNoted(t *testing.T) {
	h := newCheckHarness(t)
	h.alertStatus.Store(http.StatusInternalServerError)
	h.status.Store(401)
	if c := h.check(ReasonCheckNow); c.State != store.CheckInvalid {
		t.Fatalf("state %s", c.State)
	}
	if note := h.lastNote(); !strings.HasPrefix(note, "Marked API_TOKEN invalid (HTTP 401).") || !strings.Contains(note, "Alert failed: discord returned 500") {
		t.Fatalf("note = %q", note)
	}
}

// Another admin re-saving the check's saved action makes it theirs; the
// runner then won't send the owner's secret with it. That's "couldn't
// check": nothing sent, the state kept, no alert.
func TestCheckOfActionResavedByAnotherAdmin(t *testing.T) {
	h := newCheckHarness(t)
	h.check(ReasonCheckNow)
	sr, err := h.st.GetRequest(h.ctx, h.reqID)
	if err != nil {
		t.Fatal(err)
	}
	sr.Description = "edited by bob"
	if _, err := h.st.UpdateRequest(h.ctx, sr.SavedRequest, store.Editor{ID: "u2", Name: "bob"}); err != nil {
		t.Fatal(err)
	}
	h.status.Store(401)
	before := h.hits.Load()
	c := h.check(ReasonCheckNow)
	if c.State != store.CheckValid || c.LastResult != store.ResultCouldntCheck || h.hits.Load() != before || h.alerts.Load() != 0 {
		t.Fatalf("after bob's save: %+v hits %d→%d alerts=%d", c, before, h.hits.Load(), h.alerts.Load())
	}
	if note := h.lastNote(); !strings.HasPrefix(note, "Couldn't check: ") || !strings.HasSuffix(note, "API_TOKEN unchanged.") {
		t.Fatalf("note = %q", note)
	}
}

// A due check found while shutting down isn't run, so its schedule must not
// move either, or it would wait a whole interval after the restart.
func TestDueCheckKeepsScheduleWhenClosing(t *testing.T) {
	h := newCheckHarness(t)
	c0, _ := h.st.GetSecretCheck(h.ctx, "u1", "API_TOKEN")
	due := time.Now().Add(-time.Minute).UTC().Truncate(time.Millisecond)
	if _, err := h.st.SetSecretCheckNext(h.ctx, "u1", "API_TOKEN", c0.Generation, due); err != nil {
		t.Fatal(err)
	}
	h.eng.mu.Lock()
	h.eng.closing = true
	h.eng.mu.Unlock()
	h.eng.runDueChecks()
	c, _ := h.st.GetSecretCheck(h.ctx, "u1", "API_TOKEN")
	if !c.NextAt.Equal(due) || len(h.checkRuns()) != 0 {
		t.Fatalf("next_at %v (was %v), %d checks run", c.NextAt, due, len(h.checkRuns()))
	}
}

// A due check whose run is refused after its schedule moved (shutdown began
// in between) gets its old next time back, so it's still due.
func TestRefusedDueCheckKeepsSchedule(t *testing.T) {
	h := newCheckHarness(t)
	c0, _ := h.st.GetSecretCheck(h.ctx, "u1", "API_TOKEN")
	due := time.Now().Add(-time.Minute).UTC().Truncate(time.Millisecond)
	if _, err := h.st.SetSecretCheckNext(h.ctx, "u1", "API_TOKEN", c0.Generation, due); err != nil {
		t.Fatal(err)
	}
	c, _ := h.st.GetSecretCheck(h.ctx, "u1", "API_TOKEN")
	asked := false
	refuse := func(owner, name, reason string) bool { asked = true; return false }
	if h.eng.scheduleDue(c, time.Now(), refuse) || !asked {
		t.Fatalf("scheduleDue went on after the run was refused (asked=%v)", asked)
	}
	if got, _ := h.st.GetSecretCheck(h.ctx, "u1", "API_TOKEN"); !got.NextAt.Equal(due) {
		t.Fatalf("next_at %v, want it back at %v", got.NextAt, due)
	}
}
