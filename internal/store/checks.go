package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"yoursix-ifttt/internal/rules"
)

const checksSchema = `
CREATE TABLE IF NOT EXISTS secret_checks (
	owner_id          TEXT    NOT NULL,
	name              TEXT    NOT NULL,
	interval_seconds  INTEGER NOT NULL,
	request_id        INTEGER NOT NULL,
	params_json       TEXT    NOT NULL DEFAULT '{}',
	bad_statuses_json TEXT    NOT NULL DEFAULT '[]',
	on_invalid_json   TEXT    NOT NULL DEFAULT '[]',
	state             TEXT    NOT NULL DEFAULT 'unchecked',
	state_at          TEXT,
	state_status      INTEGER NOT NULL DEFAULT 0,
	state_error       TEXT    NOT NULL DEFAULT '',
	last_result       TEXT    NOT NULL DEFAULT '',
	last_at           TEXT,
	last_status       INTEGER NOT NULL DEFAULT 0,
	last_error        TEXT    NOT NULL DEFAULT '',
	last_event_row    INTEGER NOT NULL DEFAULT 0,
	next_at           TEXT    NOT NULL,
	generation        INTEGER NOT NULL DEFAULT 0,
	created_at        TEXT    NOT NULL,
	updated_at        TEXT    NOT NULL,
	PRIMARY KEY (owner_id, name),
	FOREIGN KEY (owner_id, name) REFERENCES secrets(owner_id, name) ON DELETE CASCADE
);

-- One counter for every check's generation (see nextGeneration).
CREATE TABLE IF NOT EXISTS secret_check_generation (
	id    INTEGER PRIMARY KEY CHECK (id = 1),
	value INTEGER NOT NULL
);
`

// nextGeneration takes the next value of the generation counter. Every
// change to a check (new check, new settings, new value) takes one, so no
// generation is ever handed out twice and a check that was running when its
// check changed, or was removed and added again, can't match the new one.
func nextGeneration(ctx context.Context, q querier) (int64, error) {
	var v int64
	err := q.QueryRowContext(ctx,
		`INSERT INTO secret_check_generation (id, value) VALUES (1, (SELECT COALESCE(MAX(generation), 0) + 1 FROM secret_checks))
		 ON CONFLICT(id) DO UPDATE SET value = value + 1 RETURNING value`).Scan(&v)
	return v, err
}

// A secret check's run is recorded against a stored event with this topic
// and code. Such events are never dispatched to rules or replayed.
const (
	CheckTopic = "secret"
	CheckCode  = "check"
)

// IsCheckEvent reports whether a stored event records a secret check.
func IsCheckEvent(topic, code string) bool {
	return strings.EqualFold(topic, CheckTopic) && strings.EqualFold(code, CheckCode)
}

// Secret states, for a secret that has a check.
const (
	CheckUnchecked = "unchecked"
	CheckValid     = "valid"
	CheckInvalid   = "invalid"
)

// Check results. Only ResultPassed and ResultBadToken change the state.
const (
	ResultPassed       = "passed"
	ResultBadToken     = "bad_token"
	ResultCouldntCheck = "couldnt_check"
)

// RefKindCheck marks a RuleRef that names a secret check.
const RefKindCheck = "check"

// CheckView is a secret's check settings plus where it stands.
type CheckView struct {
	rules.SecretCheck
	Owner        string     `json:"-"`
	Name         string     `json:"name"`
	State        string     `json:"state"`
	StateAt      *time.Time `json:"stateAt,omitempty"`
	StateStatus  int        `json:"stateStatus,omitempty"`
	StateError   string     `json:"stateError,omitempty"`
	LastResult   string     `json:"lastResult,omitempty"`
	LastAt       *time.Time `json:"lastAt,omitempty"`
	LastStatus   int        `json:"lastStatus,omitempty"`
	LastError    string     `json:"lastError,omitempty"`
	LastEventRow int64      `json:"lastEventRow,omitempty"`
	NextAt       time.Time  `json:"nextAt"`
	// Generation changes whenever the value or the settings do, so a check
	// that was running at the time can tell its result is stale.
	Generation int64 `json:"-"`
}

// CheckOutcome is what one check found.
type CheckOutcome struct {
	Result   string
	Status   int
	Error    string
	EventRow int64
	At       time.Time
}

const checkCols = `owner_id, name, interval_seconds, request_id, params_json, bad_statuses_json, on_invalid_json,
	state, state_at, state_status, state_error, last_result, last_at, last_status, last_error, last_event_row, next_at, generation`

func scanCheck(row interface{ Scan(...any) error }) (CheckView, error) {
	var (
		c                       CheckView
		params, statuses, onInv string
		stateAt, lastAt, nextAt sql.NullString
	)
	err := row.Scan(&c.Owner, &c.Name, &c.IntervalSeconds, &c.RequestID, &params, &statuses, &onInv,
		&c.State, &stateAt, &c.StateStatus, &c.StateError, &c.LastResult, &lastAt, &c.LastStatus, &c.LastError, &c.LastEventRow, &nextAt, &c.Generation)
	if err != nil {
		return c, err
	}
	_ = json.Unmarshal([]byte(params), &c.Params)
	_ = json.Unmarshal([]byte(statuses), &c.BadStatuses)
	_ = json.Unmarshal([]byte(onInv), &c.OnInvalid)
	if t := parseTime(stateAt); !t.IsZero() {
		c.StateAt = &t
	}
	if t := parseTime(lastAt); !t.IsZero() {
		c.LastAt = &t
	}
	c.NextAt = parseTime(nextAt)
	return c, nil
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// PutSecretCheck creates or replaces the check on owner's secret name, which
// must exist (ErrNotFound otherwise). Replacing keeps the state and starts a
// new generation. next is when the next scheduled check is due.
func (s *Store) PutSecretCheck(ctx context.Context, owner, name string, c rules.SecretCheck, next time.Time) (CheckView, error) {
	params, _ := json.Marshal(c.Params)
	statuses, _ := json.Marshal(c.BadStatuses)
	onInv, _ := json.Marshal(c.OnInvalid)
	if c.OnInvalid == nil {
		onInv = []byte("[]")
	}
	err := s.inTx(ctx, func(q querier) error {
		var n int
		if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM secrets WHERE owner_id=? AND name=?`, owner, name).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		ts := now()
		gen, err := nextGeneration(ctx, q)
		if err != nil {
			return err
		}
		_, err = q.ExecContext(ctx,
			`INSERT INTO secret_checks (owner_id, name, interval_seconds, request_id, params_json, bad_statuses_json, on_invalid_json, next_at, generation, created_at, updated_at)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?)
			 ON CONFLICT(owner_id, name) DO UPDATE SET interval_seconds=excluded.interval_seconds, request_id=excluded.request_id,
			   params_json=excluded.params_json, bad_statuses_json=excluded.bad_statuses_json, on_invalid_json=excluded.on_invalid_json,
			   next_at=excluded.next_at, generation=excluded.generation, updated_at=excluded.updated_at`,
			owner, name, c.IntervalSeconds, c.RequestID, string(params), string(statuses), string(onInv), stamp(next), gen, ts, ts)
		return err
	})
	if err != nil {
		return CheckView{}, err
	}
	return s.GetSecretCheck(ctx, owner, name)
}

// GetSecretCheck returns the check on owner's secret name, or ErrNotFound.
func (s *Store) GetSecretCheck(ctx context.Context, owner, name string) (CheckView, error) {
	return getSecretCheck(ctx, s.db, owner, name)
}

func getSecretCheck(ctx context.Context, q querier, owner, name string) (CheckView, error) {
	c, err := scanCheck(q.QueryRowContext(ctx, `SELECT `+checkCols+` FROM secret_checks WHERE owner_id=? AND name=?`, owner, name))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// DeleteSecretCheck removes the check, or returns ErrNotFound.
func (s *Store) DeleteSecretCheck(ctx context.Context, owner, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM secret_checks WHERE owner_id=? AND name=?`, owner, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DueSecretChecks returns every owner's checks whose next run is at or
// before now.
func (s *Store) DueSecretChecks(ctx context.Context, now time.Time) ([]CheckView, error) {
	return s.queryChecks(ctx, `SELECT `+checkCols+` FROM secret_checks WHERE julianday(next_at) <= julianday(?) ORDER BY julianday(next_at)`, stamp(now))
}

func (s *Store) queryChecks(ctx context.Context, query string, args ...any) ([]CheckView, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CheckView{}
	for rows.Next() {
		c, err := scanCheck(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SetSecretCheckNext sets when the next scheduled check is due, if the check
// is still at generation gen. moved is false when it changed in between
// (new settings bring their own next time) or is gone.
func (s *Store) SetSecretCheckNext(ctx context.Context, owner, name string, gen int64, next time.Time) (moved bool, err error) {
	res, err := s.db.ExecContext(ctx, `UPDATE secret_checks SET next_at=? WHERE owner_id=? AND name=? AND generation=?`, stamp(next), owner, name, gen)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// RecordSecretCheck saves a check's outcome and moves the state: passed →
// valid, bad token → invalid, couldn't check → unchanged. It writes nothing
// (applied false) when the check's generation is no longer gen, and returns
// ErrNotFound when the check is gone. before is the state the secret was in.
func (s *Store) RecordSecretCheck(ctx context.Context, owner, name string, gen int64, o CheckOutcome) (before string, applied bool, err error) {
	err = s.inTx(ctx, func(q querier) error {
		c, err := getSecretCheck(ctx, q, owner, name)
		if err != nil {
			return err
		}
		if c.Generation != gen {
			return nil
		}
		before, applied = c.State, true
		at := stamp(o.At)
		if _, err := q.ExecContext(ctx,
			`UPDATE secret_checks SET last_result=?, last_at=?, last_status=?, last_error=?, last_event_row=? WHERE owner_id=? AND name=?`,
			o.Result, at, o.Status, o.Error, o.EventRow, owner, name); err != nil {
			return err
		}
		switch o.Result {
		case ResultPassed:
			_, err = q.ExecContext(ctx, `UPDATE secret_checks SET state=?, state_at=?, state_status=?, state_error='' WHERE owner_id=? AND name=?`,
				CheckValid, at, o.Status, owner, name)
		case ResultBadToken:
			_, err = q.ExecContext(ctx, `UPDATE secret_checks SET state=?, state_at=?, state_status=?, state_error=? WHERE owner_id=? AND name=?`,
				CheckInvalid, at, o.Status, o.Error, owner, name)
		}
		return err
	})
	return before, applied, err
}

// SetRunNote records one line about what a run did, shown with the run.
func (s *Store) SetRunNote(ctx context.Context, runID int64, note string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE runs SET note=? WHERE id=?`, note, runID)
	return err
}

// checkUsers adds the saved actions each check uses (its own and its
// on-invalid ones) to out, as "Check on NAME by alice". Only a secret's
// value is private: its name already shows in the rules and saved actions
// that use it and in its checks' Events entries. The owner is named because
// only they can change the check, so that's whom to ask.
func checkUsers(ctx context.Context, q querier, out map[int64][]RuleRef) error {
	rows, err := q.QueryContext(ctx,
		`SELECT c.name, c.request_id, c.on_invalid_json, COALESCE(NULLIF(s.owner_name, ''), c.owner_id)
		 FROM secret_checks c JOIN secrets s ON s.owner_id = c.owner_id AND s.name = c.name ORDER BY c.owner_id, c.name`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			name  string
			id    int64
			onInv string
			owner string
		)
		if err := rows.Scan(&name, &id, &onInv, &owner); err != nil {
			return err
		}
		var acts []rules.Action
		_ = json.Unmarshal([]byte(onInv), &acts)
		ref := RuleRef{Name: "Check on " + name + " by " + owner, Kind: RefKindCheck}
		seen := map[int64]bool{id: true}
		out[id] = append(out[id], ref)
		for _, a := range acts {
			if a.Type == rules.ActionRequest && !seen[a.RequestID] {
				seen[a.RequestID] = true
				out[a.RequestID] = append(out[a.RequestID], ref)
			}
		}
	}
	return rows.Err()
}
