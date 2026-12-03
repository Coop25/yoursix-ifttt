package actions

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"yoursix-ifttt/internal/rules"
)

type secretStatus struct {
	names  []string
	status int
}

func TestOnSecretStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	var (
		mu  sync.Mutex
		got []secretStatus
	)
	opts := func(lk SecretLookup) RunOptions {
		return RunOptions{Secrets: lk, OnSecretStatus: func(names []string, status int) {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, secretStatus{names, status})
		}}
	}
	withSecret := rules.Action{Type: rules.ActionHTTP, URL: srv.URL, ContinueOnError: true,
		Headers: map[string]string{"Authorization": `Bearer {{ secret "A" }}{{ secret "B" }}{{ secret "A" }}`}}
	plain := rules.Action{Type: rules.ActionHTTP, URL: srv.URL}
	ok := func(name string) (string, error) { return "x-" + name, nil }

	r := NewRunner("", "test")
	r.RunWith(context.Background(), []rules.Action{withSecret, plain}, map[string]any{}, opts(ok))
	if want := []secretStatus{{[]string{"A", "B"}, 401}}; !slices.EqualFunc(got, want, sameStatus) {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	// A step whose secret couldn't be resolved sent nothing, so it has no
	// status to report.
	got = nil
	failing := func(string) (string, error) { return "", errors.New("secret A is invalid") }
	r.RunWith(context.Background(), []rules.Action{withSecret}, map[string]any{}, opts(failing))
	if len(got) != 0 {
		t.Fatalf("reported a step that never sent: %+v", got)
	}

	// Actions run by a watch report through the same callback.
	got = nil
	watched := rules.Action{Type: rules.ActionDelay, DelayMillis: 10, Watch: &rules.Watch{IfNoMatch: []rules.Action{withSecret}}}
	r.RunWith(context.Background(), []rules.Action{watched}, map[string]any{}, opts(ok))
	if want := []secretStatus{{[]string{"A", "B"}, 401}}; !slices.EqualFunc(got, want, sameStatus) {
		t.Fatalf("watch action: got %+v, want %+v", got, want)
	}
}

func sameStatus(a, b secretStatus) bool {
	return a.status == b.status && slices.Equal(a.names, b.names)
}
