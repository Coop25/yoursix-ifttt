package rules

import (
	"errors"
	"fmt"
	"slices"
)

// SecretCheck tests a stored secret on a timer by running one of its
// owner's saved actions. A response with one of BadStatuses marks the
// secret invalid and runs OnInvalid once.
type SecretCheck struct {
	IntervalSeconds int               `json:"intervalSeconds"`
	RequestID       int64             `json:"requestId"`
	Params          map[string]string `json:"params,omitempty"`
	// BadStatuses are the HTTP statuses that mean the token is bad. Only
	// 4xx: a server error says the service is in trouble, not the token.
	BadStatuses []int `json:"badStatuses"`
	// OnInvalid runs when a check marks the secret invalid. Its templates
	// also see .check (secret, status, error, reason, at).
	OnInvalid []Action `json:"onInvalid,omitempty"`
}

const (
	MinCheckIntervalSeconds = 5 * 60
	MaxCheckIntervalSeconds = 7 * 24 * 3600
)

// DefaultBadStatuses is used when a check doesn't list any.
var DefaultBadStatuses = []int{400, 401, 403}

// Validate checks the settings, fills in DefaultBadStatuses when none were
// given, and sorts and de-duplicates the statuses.
func (c *SecretCheck) Validate() error {
	if c.IntervalSeconds < MinCheckIntervalSeconds {
		return errors.New("check every: at least 5 minutes")
	}
	if c.IntervalSeconds > MaxCheckIntervalSeconds {
		return errors.New("check every: at most 7 days")
	}
	if c.RequestID <= 0 {
		return errors.New("choose a saved action to run")
	}
	if c.BadStatuses == nil {
		c.BadStatuses = slices.Clone(DefaultBadStatuses)
	}
	if len(c.BadStatuses) == 0 {
		return errors.New("token is bad when: list at least one HTTP status")
	}
	for _, s := range c.BadStatuses {
		if s < 400 || s > 499 {
			return fmt.Errorf("token is bad when: %d isn't allowed; use statuses from 400–499 (a server error means the service is in trouble, not the token)", s)
		}
	}
	slices.Sort(c.BadStatuses)
	c.BadStatuses = slices.Compact(c.BadStatuses)
	for i := range c.OnInvalid {
		a := &c.OnInvalid[i]
		if a.Type != ActionDiscord && a.Type != ActionRequest {
			return fmt.Errorf("on-invalid action %d: only Discord messages and saved actions can run when a check fails", i+1)
		}
		if err := a.validate(); err != nil {
			return fmt.Errorf("on-invalid action %d: %w", i+1, err)
		}
	}
	return nil
}

// IsBad reports whether an HTTP status means the token is bad.
func (c SecretCheck) IsBad(status int) bool { return slices.Contains(c.BadStatuses, status) }

// Action is the step a check runs: its saved action with its parameters.
func (c SecretCheck) Action() Action {
	return Action{Type: ActionRequest, RequestID: c.RequestID, Params: c.Params}
}
