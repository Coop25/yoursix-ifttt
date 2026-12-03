package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"yoursix-ifttt/internal/rules"
	"yoursix-ifttt/internal/yoursix"
)

func openChecks(t *testing.T) (*Store, context.Context) {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	for _, n := range []string{"API_TOKEN", "OTHER"} {
		if err := st.PutSecret(ctx, "u1", "alice", n, []byte("sealed")); err != nil {
			t.Fatal(err)
		}
	}
	return st, ctx
}

func insertTestEvent(t *testing.T, st *Store) (int64, yoursix.Event) {
	t.Helper()
	ev := yoursix.Sample(yoursix.TopicDevice, "vmd")
	ev.EventID = ""
	row, _, err := st.InsertEvent(context.Background(), ev, []byte(`{}`), "test", true)
	if err != nil {
		t.Fatal(err)
	}
	return row, ev
}

func testCheck() rules.SecretCheck {
	return rules.SecretCheck{IntervalSeconds: 3600, RequestID: 7, Params: map[string]string{"host": "a"}, BadStatuses: []int{401, 403},
		OnInvalid: []rules.Action{{Type: rules.ActionDiscord, Message: "{{ .check.secret }} died"}}}
}

func TestSecretCheckCRUD(t *testing.T) {
	st, ctx := openChecks(t)
	next := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	v, err := st.PutSecretCheck(ctx, "u1", "API_TOKEN", testCheck(), next)
	if err != nil {
		t.Fatal(err)
	}
	if v.State != CheckUnchecked || v.Name != "API_TOKEN" || v.RequestID != 7 || v.Params["host"] != "a" ||
		!slices.Equal(v.BadStatuses, []int{401, 403}) || len(v.OnInvalid) != 1 || !v.NextAt.Equal(next) {
		t.Fatalf("put = %+v", v)
	}
	got, err := st.GetSecretCheck(ctx, "u1", "API_TOKEN")
	if err != nil || got.Generation != v.Generation || got.Owner != "u1" {
		t.Fatalf("get = %+v, %v", got, err)
	}
	if _, err := st.GetSecretCheck(ctx, "u2", "API_TOKEN"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other owner's check: %v", err)
	}

	// Updating keeps the state but bumps the generation.
	if _, _, err := st.RecordSecretCheck(ctx, "u1", "API_TOKEN", got.Generation, CheckOutcome{Result: ResultPassed, Status: 200, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	c := testCheck()
	c.IntervalSeconds = 7200
	v2, err := st.PutSecretCheck(ctx, "u1", "API_TOKEN", c, next)
	if err != nil {
		t.Fatal(err)
	}
	if v2.State != CheckValid || v2.Generation != v.Generation+1 || v2.IntervalSeconds != 7200 {
		t.Fatalf("update = %+v", v2)
	}

	list, err := st.ListSecrets(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range list {
		if (m.Name == "API_TOKEN") != (m.Check != nil) {
			t.Fatalf("%s check = %+v", m.Name, m.Check)
		}
	}

	if err := st.DeleteSecretCheck(ctx, "u1", "API_TOKEN"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetSecretCheck(ctx, "u1", "API_TOKEN"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
	if err := st.DeleteSecretCheck(ctx, "u1", "API_TOKEN"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}

	// Deleting the secret deletes its check.
	if _, err := st.PutSecretCheck(ctx, "u1", "OTHER", testCheck(), next); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteSecret(ctx, "u1", "OTHER"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetSecretCheck(ctx, "u1", "OTHER"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("check outlived its secret: %v", err)
	}
}

func TestPutSecretCheckNeedsSecret(t *testing.T) {
	st, ctx := openChecks(t)
	if _, err := st.PutSecretCheck(ctx, "u1", "MISSING", testCheck(), time.Now()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("check on a missing secret: %v", err)
	}
}

func TestRecordSecretCheckTransitions(t *testing.T) {
	st, ctx := openChecks(t)
	v, err := st.PutSecretCheck(ctx, "u1", "API_TOKEN", testCheck(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 3, 6, 0, 0, 0, time.UTC)
	rec := func(o CheckOutcome) (string, bool) {
		t.Helper()
		before, applied, err := st.RecordSecretCheck(ctx, "u1", "API_TOKEN", v.Generation, o)
		if err != nil {
			t.Fatal(err)
		}
		return before, applied
	}
	get := func() CheckView {
		t.Helper()
		c, err := st.GetSecretCheck(ctx, "u1", "API_TOKEN")
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	if before, applied := rec(CheckOutcome{Result: ResultPassed, Status: 200, EventRow: 5, At: at}); before != CheckUnchecked || !applied {
		t.Fatalf("passed: before=%q applied=%v", before, applied)
	}
	if c := get(); c.State != CheckValid || c.LastResult != ResultPassed || c.LastStatus != 200 || c.LastEventRow != 5 || c.LastAt == nil {
		t.Fatalf("after pass: %+v", c)
	}

	if before, _ := rec(CheckOutcome{Result: ResultBadToken, Status: 401, Error: "unexpected status 401", At: at}); before != CheckValid {
		t.Fatalf("bad token: before=%q", before)
	}
	c := get()
	if c.State != CheckInvalid || c.StateStatus != 401 || c.StateError != "unexpected status 401" || c.StateAt == nil || !c.StateAt.Equal(at) {
		t.Fatalf("after bad token: %+v", c)
	}

	if before, _ := rec(CheckOutcome{Result: ResultCouldntCheck, Status: 502, Error: "unexpected status 502", At: at.Add(time.Hour)}); before != CheckInvalid {
		t.Fatalf("couldn't check: before=%q", before)
	}
	c = get()
	if c.State != CheckInvalid || c.StateStatus != 401 || c.LastResult != ResultCouldntCheck || c.LastStatus != 502 {
		t.Fatalf("couldn't check changed the state: %+v", c)
	}

	// A result from before the value or the settings changed is dropped.
	if _, applied, err := st.RecordSecretCheck(ctx, "u1", "API_TOKEN", v.Generation-1, CheckOutcome{Result: ResultPassed, At: at}); err != nil || applied {
		t.Fatalf("stale result applied=%v err=%v", applied, err)
	}
	if get().State != CheckInvalid {
		t.Fatal("stale result changed the state")
	}
	// A check that no longer exists records nothing and says so, unlike a
	// stale one (which is checked again).
	if _, applied, err := st.RecordSecretCheck(ctx, "u1", "OTHER", 0, CheckOutcome{Result: ResultPassed, At: at}); !errors.Is(err, ErrNotFound) || applied {
		t.Fatalf("missing check applied=%v err=%v, want ErrNotFound", applied, err)
	}
}

func TestPutSecretResetsCheck(t *testing.T) {
	st, ctx := openChecks(t)
	v, err := st.PutSecretCheck(ctx, "u1", "API_TOKEN", testCheck(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.RecordSecretCheck(ctx, "u1", "API_TOKEN", v.Generation, CheckOutcome{Result: ResultBadToken, Status: 401, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutSecret(ctx, "u1", "alice", "API_TOKEN", []byte("new")); err != nil {
		t.Fatal(err)
	}
	c, err := st.GetSecretCheck(ctx, "u1", "API_TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	if c.State != CheckUnchecked || c.StateStatus != 0 || c.StateAt != nil || c.Generation != v.Generation+1 {
		t.Fatalf("after replacing the value: %+v", c)
	}
}

func TestDueSecretChecks(t *testing.T) {
	st, ctx := openChecks(t)
	now := time.Now()
	if _, err := st.PutSecretCheck(ctx, "u1", "API_TOKEN", testCheck(), now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutSecretCheck(ctx, "u1", "OTHER", testCheck(), now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	due, err := st.DueSecretChecks(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0].Name != "API_TOKEN" || due[0].Owner != "u1" {
		t.Fatalf("due = %+v", due)
	}
	if moved, err := st.SetSecretCheckNext(ctx, "u1", "API_TOKEN", due[0].Generation, now.Add(time.Hour)); err != nil || !moved {
		t.Fatalf("moved=%v err=%v", moved, err)
	}
	if due, _ := st.DueSecretChecks(ctx, now); len(due) != 0 {
		t.Fatalf("still due after moving next: %+v", due)
	}
}

func TestRunNote(t *testing.T) {
	st, ctx := openChecks(t)
	row, _ := insertTestEvent(t, st)
	runID, err := st.StartRun(ctx, row, rules.Rule{Name: "Secret check: API_TOKEN"}, RunRunning)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetRunNote(ctx, runID, "API_TOKEN is valid."); err != nil {
		t.Fatal(err)
	}
	r, err := st.GetRun(ctx, runID)
	if err != nil || r.Note != "API_TOKEN is valid." {
		t.Fatalf("run = %+v, %v", r, err)
	}
}

func TestSavedActionUsedByCheck(t *testing.T) {
	st, ctx := openChecks(t)
	by := Editor{ID: "u1", Name: "alice"}
	sr, err := st.CreateRequest(ctx, rules.SavedRequest{Name: "Who am I", Request: rules.Action{Type: rules.ActionHTTP, URL: `http://x/{{ secret "API_TOKEN" }}`}}, by)
	if err != nil {
		t.Fatal(err)
	}
	c := testCheck()
	c.RequestID = sr.ID
	if _, err := st.PutSecretCheck(ctx, "u1", "API_TOKEN", c, time.Now()); err != nil {
		t.Fatal(err)
	}
	err = st.DeleteRequest(ctx, sr.ID, by)
	var inUse ErrInUse
	if !errors.As(err, &inUse) || !strings.Contains(err.Error(), "secret check") || !strings.Contains(err.Error(), "Check on API_TOKEN by alice") {
		t.Fatalf("delete in use: %v", err)
	}
	got, err := st.GetRequest(ctx, sr.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(got.UsedBy, func(r RuleRef) bool { return r.Name == "Check on API_TOKEN by alice" && r.Kind == RefKindCheck }) {
		t.Fatalf("usedBy = %+v", got.UsedBy)
	}
}

// A check removed and added again must not share a generation with the
// old one, or a check of the old one still running could apply its result.
func TestRecreatedCheckGetsNewGeneration(t *testing.T) {
	st, ctx := openChecks(t)
	first, err := st.PutSecretCheck(ctx, "u1", "API_TOKEN", testCheck(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteSecretCheck(ctx, "u1", "API_TOKEN"); err != nil {
		t.Fatal(err)
	}
	again, err := st.PutSecretCheck(ctx, "u1", "API_TOKEN", testCheck(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if again.Generation == first.Generation {
		t.Fatalf("re-created check reused generation %d", first.Generation)
	}
	if _, applied, err := st.RecordSecretCheck(ctx, "u1", "API_TOKEN", first.Generation, CheckOutcome{Result: ResultBadToken, Status: 401, At: time.Now()}); err != nil || applied {
		t.Fatalf("the old check's result applied=%v err=%v", applied, err)
	}
}

// The scheduler moves next_at for the check it loaded; if the settings were
// saved in between (new interval, new next_at), the stale move is refused.
func TestSetSecretCheckNextNeedsGeneration(t *testing.T) {
	st, ctx := openChecks(t)
	loaded, err := st.PutSecretCheck(ctx, "u1", "API_TOKEN", testCheck(), time.Now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	saved := time.Now().Add(5 * time.Minute).UTC().Truncate(time.Second)
	if _, err := st.PutSecretCheck(ctx, "u1", "API_TOKEN", testCheck(), saved); err != nil {
		t.Fatal(err)
	}
	moved, err := st.SetSecretCheckNext(ctx, "u1", "API_TOKEN", loaded.Generation, time.Now().Add(7*24*time.Hour))
	if err != nil || moved {
		t.Fatalf("stale move: moved=%v err=%v", moved, err)
	}
	c, _ := st.GetSecretCheck(ctx, "u1", "API_TOKEN")
	if !c.NextAt.Equal(saved) {
		t.Fatalf("next_at = %v, want the saved %v", c.NextAt, saved)
	}
	if moved, err := st.SetSecretCheckNext(ctx, "u1", "API_TOKEN", c.Generation, saved.Add(time.Hour)); err != nil || !moved {
		t.Fatalf("current move: moved=%v err=%v", moved, err)
	}
}

// Times are stored as RFC3339 with trimmed fractions, which don't compare
// as text: "…:00Z" sorts after "…:00.4Z". A check due on the second is due.
func TestDueSecretChecksComparesTimes(t *testing.T) {
	st, ctx := openChecks(t)
	due := time.Date(2026, 12, 3, 6, 0, 0, 0, time.UTC)
	if _, err := st.PutSecretCheck(ctx, "u1", "API_TOKEN", testCheck(), due); err != nil {
		t.Fatal(err)
	}
	got, err := st.DueSecretChecks(ctx, due.Add(400*time.Millisecond))
	if err != nil || len(got) != 1 {
		t.Fatalf("due = %d, %v; want the check due 400ms ago", len(got), err)
	}
}

// Every change (new check, new settings, new value) takes a generation no
// check has had, from a counter, not the clock: a coarse clock can repeat,
// and an updated old check's generation can catch up with a new one's.
func TestCheckGenerationsNeverRepeat(t *testing.T) {
	st, ctx := openChecks(t)
	seen := map[int64]bool{}
	var last int64
	take := func(what string, c CheckView) {
		t.Helper()
		if seen[c.Generation] || c.Generation <= last {
			t.Fatalf("%s: generation %d after %d (seen before: %v)", what, c.Generation, last, seen[c.Generation])
		}
		seen[c.Generation], last = true, c.Generation
	}
	get := func() CheckView { c, _ := st.GetSecretCheck(ctx, "u1", "API_TOKEN"); return c }
	for range 3 {
		c, err := st.PutSecretCheck(ctx, "u1", "API_TOKEN", testCheck(), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		take("new check", c)
		c, _ = st.PutSecretCheck(ctx, "u1", "API_TOKEN", testCheck(), time.Now())
		take("new settings", c)
		if err := st.PutSecret(ctx, "u1", "alice", "API_TOKEN", []byte("v")); err != nil {
			t.Fatal(err)
		}
		take("new value", get())
		if err := st.DeleteSecretCheck(ctx, "u1", "API_TOKEN"); err != nil {
			t.Fatal(err)
		}
	}
}

// Saving a secret that has no check leaves the generation counter alone.
func TestPutSecretWithoutCheckTakesNoGeneration(t *testing.T) {
	st, ctx := openChecks(t)
	a, err := st.PutSecretCheck(ctx, "u1", "API_TOKEN", testCheck(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutSecret(ctx, "u1", "alice", "OTHER", []byte("v")); err != nil {
		t.Fatal(err)
	}
	b, err := st.PutSecretCheck(ctx, "u1", "API_TOKEN", testCheck(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if b.Generation != a.Generation+1 {
		t.Fatalf("generation %d → %d: saving a secret without a check used one up", a.Generation, b.Generation)
	}
}
