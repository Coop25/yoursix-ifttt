package rules

import (
	"slices"
	"strings"
	"testing"
)

func TestSecretCheckValidate(t *testing.T) {
	ok := func() SecretCheck { return SecretCheck{IntervalSeconds: 6 * 3600, RequestID: 3} }
	cases := []struct {
		name    string
		edit    func(*SecretCheck)
		wantErr string
	}{
		{"defaults are fine", func(*SecretCheck) {}, ""},
		{"interval too short", func(c *SecretCheck) { c.IntervalSeconds = 299 }, "at least 5 minutes"},
		{"interval shortest", func(c *SecretCheck) { c.IntervalSeconds = 300 }, ""},
		{"interval longest", func(c *SecretCheck) { c.IntervalSeconds = 604800 }, ""},
		{"interval too long", func(c *SecretCheck) { c.IntervalSeconds = 604801 }, "at most 7 days"},
		{"no saved action", func(c *SecretCheck) { c.RequestID = 0 }, "saved action"},
		{"empty statuses", func(c *SecretCheck) { c.BadStatuses = []int{} }, "at least one"},
		{"status below 400", func(c *SecretCheck) { c.BadStatuses = []int{399} }, "400–499"},
		{"5xx status", func(c *SecretCheck) { c.BadStatuses = []int{500} }, "400–499"},
		{"alert wait", func(c *SecretCheck) {
			c.OnInvalid = []Action{{Type: ActionDelay, DelayMillis: 1000}}
		}, "on-invalid action 1: only Discord messages and saved actions"},
		{"alert http", func(c *SecretCheck) {
			c.OnInvalid = []Action{{Type: ActionHTTP, URL: "http://x"}}
		}, "on-invalid action 1: only Discord messages and saved actions"},
		{"alert discord", func(c *SecretCheck) {
			c.OnInvalid = []Action{{Type: ActionDiscord, Message: "{{ .check.secret }} is invalid"}}
		}, ""},
		{"alert saved action", func(c *SecretCheck) {
			c.OnInvalid = []Action{{Type: ActionRequest, RequestID: 4}}
		}, ""},
		{"alert discord without message", func(c *SecretCheck) {
			c.OnInvalid = []Action{{Type: ActionDiscord, Message: "ok"}, {Type: ActionDiscord}}
		}, "on-invalid action 2: a message or an embed is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := ok()
			tc.edit(&c)
			err := c.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestSecretCheckStatuses(t *testing.T) {
	c := SecretCheck{IntervalSeconds: 300, RequestID: 1}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.BadStatuses, []int{400, 401, 403}) {
		t.Fatalf("default statuses = %v", c.BadStatuses)
	}
	c.BadStatuses[0] = 499
	if DefaultBadStatuses[0] != 400 {
		t.Fatal("Validate shared DefaultBadStatuses instead of copying it")
	}

	c = SecretCheck{IntervalSeconds: 300, RequestID: 1, BadStatuses: []int{401, 401, 400}}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(c.BadStatuses, []int{400, 401}) {
		t.Fatalf("statuses = %v, want sorted and unique", c.BadStatuses)
	}
	if !c.IsBad(401) || c.IsBad(403) || c.IsBad(502) {
		t.Fatalf("IsBad wrong for %v", c.BadStatuses)
	}

	c.Params = map[string]string{"host": "x"}
	a := c.Action()
	if a.Type != ActionRequest || a.RequestID != 1 || a.Params["host"] != "x" {
		t.Fatalf("Action() = %+v", a)
	}
}
