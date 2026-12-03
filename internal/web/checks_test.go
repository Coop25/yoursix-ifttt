package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"yoursix-ifttt/internal/store"
)

// savedAction creates a saved action as who and returns its ID.
func (ta *twoAdmins) savedAction(t *testing.T, who *http.Cookie, name string, request map[string]any) int64 {
	t.Helper()
	code, body := ta.do(t, who, "POST", "/api/requests", map[string]any{"name": name, "request": request})
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("create saved action %s: %d %s", name, code, body)
	}
	var v struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal([]byte(body), &v)
	return v.ID
}

func (ta *twoAdmins) putSecret(t *testing.T, who *http.Cookie, name, value string) {
	t.Helper()
	if code, body := ta.do(t, who, "PUT", "/api/secrets/"+name, map[string]string{"value": value}); code != 200 {
		t.Fatalf("put secret: %d %s", code, body)
	}
}

// secretCheck returns who's secret's check from GET /api/secrets.
func (ta *twoAdmins) secretCheck(t *testing.T, who *http.Cookie, name string) *store.CheckView {
	t.Helper()
	code, body := ta.do(t, who, "GET", "/api/secrets", nil)
	if code != 200 {
		t.Fatalf("list secrets: %d %s", code, body)
	}
	var res struct {
		Secrets []store.SecretMeta `json:"secrets"`
	}
	if err := json.Unmarshal([]byte(body), &res); err != nil {
		t.Fatal(err)
	}
	for _, s := range res.Secrets {
		if s.Name == name {
			return s.Check
		}
	}
	return nil
}

// checkEvents lists the stored secret-check events, newest first.
func (ta *twoAdmins) checkEvents(t *testing.T) []store.EventView {
	t.Helper()
	evs, err := ta.st.ListEvents(t.Context(), 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.EventView
	for _, ev := range evs {
		if store.IsCheckEvent(ev.Topic, ev.Code) {
			out = append(out, ev)
		}
	}
	return out
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (ta *twoAdmins) whoAmI(t *testing.T, who *http.Cookie, secret string) int64 {
	return ta.savedAction(t, who, "Who am I "+secret, map[string]any{"type": "http", "url": ta.target.URL + `/?k={{ secret "` + secret + `" }}`})
}

func TestSecretCheckAPI(t *testing.T) {
	ta := newTwoAdmins(t)
	ta.putSecret(t, ta.alice, "API_TOKEN", secretValue)
	id := ta.whoAmI(t, ta.alice, "API_TOKEN")

	code, body := ta.do(t, ta.alice, "PUT", "/api/secrets/API_TOKEN/check", map[string]any{"intervalSeconds": 3600, "requestId": id})
	if code != 200 || !strings.Contains(body, `"badStatuses":[400,401,403]`) {
		t.Fatalf("put check: %d %s", code, body)
	}
	waitUntil(t, "the check saved to pass", func() bool {
		c := ta.secretCheck(t, ta.alice, "API_TOKEN")
		return c != nil && c.State == store.CheckValid
	})
	if c := ta.secretCheck(t, ta.alice, "API_TOKEN"); c.LastEventRow == 0 || time.Until(c.NextAt) < 59*time.Minute {
		t.Fatalf("check = %+v", c)
	}
	if evs := ta.checkEvents(t); len(evs) != 1 || evs[0].SourceIP != "check: check saved" || !evs[0].Test {
		t.Fatalf("check events = %+v", evs)
	}

	if code, body := ta.do(t, ta.alice, "POST", "/api/secrets/API_TOKEN/check/run", nil); code != http.StatusAccepted {
		t.Fatalf("run: %d %s", code, body)
	}
	waitUntil(t, "check now", func() bool { return len(ta.checkEvents(t)) == 2 })

	// A new value is checked straight away.
	ta.putSecret(t, ta.alice, "API_TOKEN", secretValue+"-2")
	waitUntil(t, "the check after replacing the value", func() bool {
		evs := ta.checkEvents(t)
		return len(evs) == 3 && evs[0].SourceIP == "check: value replaced"
	})

	// The secret value never appears in what the API returns.
	_, list := ta.do(t, ta.alice, "GET", "/api/secrets", nil)
	_, events := ta.do(t, ta.alice, "GET", "/api/events", nil)
	if strings.Contains(list+events, secretValue) {
		t.Fatal("secret value leaked")
	}

	waitUntil(t, "checks to finish", func() bool {
		c := ta.secretCheck(t, ta.alice, "API_TOKEN")
		return c.State == store.CheckValid
	})
	if code, _ := ta.do(t, ta.alice, "DELETE", "/api/secrets/API_TOKEN/check", nil); code != http.StatusNoContent {
		t.Fatalf("delete: %d", code)
	}
	if ta.secretCheck(t, ta.alice, "API_TOKEN") != nil {
		t.Fatal("check still listed")
	}
	if code, _ := ta.do(t, ta.alice, "POST", "/api/secrets/API_TOKEN/check/run", nil); code != http.StatusNotFound {
		t.Fatalf("run without a check: %d", code)
	}
	if code, _ := ta.do(t, ta.alice, "DELETE", "/api/secrets/API_TOKEN/check", nil); code != http.StatusNotFound {
		t.Fatalf("second delete: %d", code)
	}
}

func TestSecretCheckValidation(t *testing.T) {
	ta := newTwoAdmins(t)
	ta.putSecret(t, ta.alice, "API_TOKEN", secretValue)
	good := ta.whoAmI(t, ta.alice, "API_TOKEN")
	wait := ta.savedAction(t, ta.alice, "Settle", map[string]any{"type": "delay", "delayMillis": 1000})
	noSecret := ta.savedAction(t, ta.alice, "Ping", map[string]any{"type": "http", "url": ta.target.URL})
	// Bob's own API_TOKEN, used by a saved action he saved.
	ta.putSecret(t, ta.bob, "API_TOKEN", "bobs")
	bobs := ta.whoAmI(t, ta.bob, "API_TOKEN")

	check := func(edit func(map[string]any)) map[string]any {
		c := map[string]any{"intervalSeconds": 3600, "requestId": good}
		edit(c)
		return c
	}
	cases := []struct {
		name, path string
		body       map[string]any
		code       int
		want       string
	}{
		{"unknown secret", "NOPE", check(func(map[string]any) {}), 404, "no secret NOPE"},
		{"interval", "API_TOKEN", check(func(c map[string]any) { c["intervalSeconds"] = 60 }), 400, "at least 5 minutes"},
		{"5xx status", "API_TOKEN", check(func(c map[string]any) { c["badStatuses"] = []int{401, 503} }), 400, "400–499"},
		{"missing saved action", "API_TOKEN", check(func(c map[string]any) { c["requestId"] = 9999 }), 400, "saved action #9999 doesn't exist"},
		{"wait", "API_TOKEN", check(func(c map[string]any) { c["requestId"] = wait }), 400, "a check can't run a wait"},
		{"doesn't use the secret", "API_TOKEN", check(func(c map[string]any) { c["requestId"] = noSecret }), 400, `doesn't use {{ secret "API_TOKEN" }}, so it can't check it`},
		{"another admin's saved action", "API_TOKEN", check(func(c map[string]any) { c["requestId"] = bobs }), 400, "belonging to"},
		{"secret in a parameter", "API_TOKEN", check(func(c map[string]any) { c["params"] = map[string]string{"x": `{{ secret "API_TOKEN" }}`} }), 400, "secret"},
		{"http alert", "API_TOKEN", check(func(c map[string]any) {
			c["onInvalid"] = []map[string]any{{"type": "http", "url": "http://x"}}
		}), 400, "only Discord messages and saved actions"},
		{"broken alert template", "API_TOKEN", check(func(c map[string]any) {
			c["onInvalid"] = []map[string]any{{"type": "discord", "message": "{{ .check.secret "}}
		}), 400, "on-invalid action 1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, body := ta.do(t, ta.alice, "PUT", "/api/secrets/"+tc.path+"/check", tc.body)
			var e struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal([]byte(body), &e)
			if code != tc.code || !strings.Contains(e.Error, tc.want) {
				t.Fatalf("%d %s, want %d containing %q", code, body, tc.code, tc.want)
			}
		})
	}
	if len(ta.checkEvents(t)) != 0 {
		t.Fatal("a rejected check ran")
	}
}

func TestSecretCheckIsPrivate(t *testing.T) {
	ta := newTwoAdmins(t)
	ta.putSecret(t, ta.alice, "API_TOKEN", secretValue)
	id := ta.whoAmI(t, ta.alice, "API_TOKEN")
	if code, body := ta.do(t, ta.alice, "PUT", "/api/secrets/API_TOKEN/check", map[string]any{"intervalSeconds": 3600, "requestId": id}); code != 200 {
		t.Fatalf("put: %d %s", code, body)
	}
	for _, req := range []struct{ method, path string }{
		{"PUT", "/api/secrets/API_TOKEN/check"},
		{"POST", "/api/secrets/API_TOKEN/check/run"},
		{"DELETE", "/api/secrets/API_TOKEN/check"},
	} {
		var body any
		if req.method == "PUT" {
			body = map[string]any{"intervalSeconds": 3600, "requestId": id}
		}
		if code, resp := ta.do(t, ta.bob, req.method, req.path, body); code != http.StatusNotFound {
			t.Fatalf("bob %s %s: %d %s", req.method, req.path, code, resp)
		}
	}
	if ta.secretCheck(t, ta.alice, "API_TOKEN") == nil {
		t.Fatal("bob removed alice's check")
	}
}

func TestCheckEventsCantBeReplayed(t *testing.T) {
	ta := newTwoAdmins(t)
	ta.putSecret(t, ta.alice, "API_TOKEN", secretValue)
	id := ta.whoAmI(t, ta.alice, "API_TOKEN")
	ta.do(t, ta.alice, "PUT", "/api/secrets/API_TOKEN/check", map[string]any{"intervalSeconds": 3600, "requestId": id})
	waitUntil(t, "the check", func() bool { return len(ta.checkEvents(t)) == 1 })
	ev := ta.checkEvents(t)[0]
	code, body := ta.do(t, ta.alice, "POST", fmt.Sprintf("/api/events/%d/replay", ev.ID), nil)
	if code != http.StatusBadRequest || !strings.Contains(body, "secret checks can't be replayed through rules") {
		t.Fatalf("replay: %d %s", code, body)
	}
}
