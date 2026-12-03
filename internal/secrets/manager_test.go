package secrets

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	"yoursix-ifttt/internal/rules"
	"yoursix-ifttt/internal/store"
)

func TestLookupRefusesInvalidSecret(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	box, err := NewBox(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(box, st)
	for name, v := range map[string]string{"API_TOKEN": "abc", "PLAIN": "xyz"} {
		if _, err := m.Put(ctx, "u1", "alice", name, v); err != nil {
			t.Fatal(err)
		}
	}
	c, err := st.PutSecretCheck(ctx, "u1", "API_TOKEN", rules.SecretCheck{IntervalSeconds: 3600, RequestID: 1, BadStatuses: []int{401}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 3, 6, 0, 0, 0, time.UTC)
	record := func(result string, status int) {
		t.Helper()
		if _, _, err := st.RecordSecretCheck(ctx, "u1", "API_TOKEN", c.Generation, store.CheckOutcome{Result: result, Status: status, At: at}); err != nil {
			t.Fatal(err)
		}
	}

	record(store.ResultBadToken, 401)
	_, err = m.LookupFor(ctx, "u1")("API_TOKEN")
	want := "secret API_TOKEN was marked invalid by its check at 2026-12-03 06:00 UTC (HTTP 401): replace it on the Secrets tab"
	if err == nil || err.Error() != want {
		t.Fatalf("invalid lookup error = %v\nwant %s", err, want)
	}
	if v, err := m.LookupForCheck(ctx, "u1")("API_TOKEN"); err != nil || v != "abc" {
		t.Fatalf("check lookup = %q, %v", v, err)
	}
	if v, err := m.LookupFor(ctx, "u1")("PLAIN"); err != nil || v != "xyz" {
		t.Fatalf("secret without a check = %q, %v", v, err)
	}

	// An env secret with the same name doesn't stand in for an invalid one.
	t.Setenv("Y6IFTTT_SECRET_API_TOKEN", "from-env")
	if _, err := m.LookupFor(ctx, "u1")("API_TOKEN"); err == nil {
		t.Fatal("fell back to the env secret")
	}

	record(store.ResultPassed, 200)
	if v, err := m.LookupFor(ctx, "u1")("API_TOKEN"); err != nil || v != "abc" {
		t.Fatalf("after a passing check = %q, %v", v, err)
	}
}
