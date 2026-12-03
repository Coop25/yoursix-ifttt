package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"yoursix-ifttt/internal/rules"
	"yoursix-ifttt/internal/store"
	"yoursix-ifttt/internal/yoursix"
)

type ctxKey struct{}

func withUser(ctx context.Context, u User) context.Context {
	return context.WithValue(ctx, ctxKey{}, u)
}

func userFrom(ctx context.Context) User {
	u, _ := ctx.Value(ctxKey{}).(User)
	return u
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"user": userFrom(r.Context()), "version": s.version, "devAuth": s.cfg.DevAuth})
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	base := s.cfg.PublicURL
	if base == "" {
		base = "https://<your-tunnel-hostname>"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"webhookUrl":       base + "/hook/" + s.cfg.Webhook.Token,
		"requireUserAgent": s.cfg.Webhook.RequireUserAgent,
		"verifySourceIp":   s.cfg.Webhook.VerifySourceIP,
		"clientIpHeader":   s.cfg.ClientIPHeader,
		"retentionDays":    int(s.cfg.EventRetention.Hours() / 24),
		"secretsEnabled":   s.secrets.Enabled(),
	})
}

// knownFields are the documented event property names, offered as suggestions
// even before an event carrying them has been received.
var knownFields = []string{
	"eventCode", "eventTopic", "eventDescription", "eventId",
	"siteId", "siteName", "groupId", "groupName", "groupState", "groupActive",
	"deviceId", "deviceName", "deviceDescription", "videoSourceId",
	"barrierId", "barrierName", "peripheralId", "peripheralName", "sensorId", "sensorName",
}

func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request) {
	topics := make([]string, 0, len(yoursix.Catalog))
	for t := range yoursix.Catalog {
		topics = append(topics, t)
	}
	sort.Strings(topics)
	writeJSON(w, http.StatusOK, map[string]any{"topics": topics, "codes": yoursix.Catalog})
}

const maxFieldFilters = 50

// handleCatalogFields suggests property names and values seen in recent
// events, optionally narrowed by ?topics=a,b&codes=x,y. Only the first
// maxFieldFilters topics and codes are used, to bound the query.
func (s *Server) handleCatalogFields(w http.ResponseWriter, r *http.Request) {
	split := func(v string) []string {
		var out []string
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" && len(out) < maxFieldFilters {
				out = append(out, p)
			}
		}
		return out
	}
	q := r.URL.Query()
	fields, err := s.store.FieldStats(r.Context(), split(q.Get("topics")), split(q.Get("codes")), 500)
	if err != nil {
		s.storeError(w, err)
		return
	}
	seen := make(map[string]bool, len(fields))
	for _, f := range fields {
		seen[f.Name] = true
	}
	known := []string{}
	for _, k := range knownFields {
		if !seen[k] {
			known = append(known, k)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"fields": fields, "known": known})
}

func pathID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id, err == nil && id > 0
}

func (s *Server) storeError(w http.ResponseWriter, err error) {
	var (
		ve       store.ValidationError
		conflict store.ConflictError
	)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.As(err, &conflict):
		// The editor shows what changed and offers to overwrite.
		writeJSON(w, http.StatusConflict, map[string]any{"error": conflict.Error(), "conflict": true, "current": conflict.Current})
	case errors.As(err, &ve):
		writeError(w, http.StatusBadRequest, ve.Error())
	default:
		s.log.Error("store", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return false
	}
	return true
}

func (s *Server) handleListRules(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListRules(r.Context())
	if err != nil {
		s.storeError(w, err)
		return
	}
	active, err := s.store.ActiveRuns(r.Context())
	if err != nil {
		s.storeError(w, err)
		return
	}
	byRule := map[int64][]store.RunView{}
	for _, run := range active {
		byRule[run.RuleID] = append(byRule[run.RuleID], run)
	}
	for i := range list {
		list[i].Running = s.engine.Running(list[i].ID)
		list[i].ActiveRuns = byRule[list[i].ID]
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleGetRule(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad id")
		return
	}
	rule, err := s.store.GetRule(r.Context(), id)
	if err != nil {
		s.storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rule)
}

func (s *Server) handleCreateRule(w http.ResponseWriter, r *http.Request) {
	var rule rules.Rule
	if !decodeBody(w, r, &rule) {
		return
	}
	by, ok := s.ruleEditor(w, r, rule)
	if !ok {
		return
	}
	created, err := s.store.CreateRule(r.Context(), rule, by)
	if err != nil {
		s.storeError(w, err)
		return
	}
	s.log.Info("rule created", "rule", created.Name, "by", userFrom(r.Context()).Username)
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) handleUpdateRule(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad id")
		return
	}
	var rule rules.Rule
	if !decodeBody(w, r, &rule) {
		return
	}
	rule.ID = id
	by, ok := s.ruleEditor(w, r, rule)
	if !ok {
		return
	}
	updated, err := s.store.UpdateRule(r.Context(), rule, by)
	if err != nil {
		s.storeError(w, err)
		return
	}
	s.log.Info("rule updated", "rule", updated.Name, "by", userFrom(r.Context()).Username)
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) handleDeleteRule(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad id")
		return
	}
	if err := s.store.DeleteRule(r.Context(), id, editorFor(userFrom(r.Context()))); err != nil {
		s.storeError(w, err)
		return
	}
	s.engine.Forget(id)
	s.log.Info("rule deleted", "id", id, "by", userFrom(r.Context()).Username)
	w.WriteHeader(http.StatusNoContent)
}

// handleTestRule starts one rule's actions immediately, in the background. The body may carry an
// "event" payload; otherwise a sample matching the rule's trigger is used.
func (s *Server) handleTestRule(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad id")
		return
	}
	rule, err := s.store.GetRule(r.Context(), id)
	if err != nil {
		s.storeError(w, err)
		return
	}
	var req struct {
		Event json.RawMessage `json:"event"`
	}
	if r.ContentLength != 0 && !decodeBody(w, r, &req) {
		return
	}

	var ev yoursix.Event
	if len(req.Event) > 0 && string(req.Event) != "null" {
		if ev, err = yoursix.Parse(req.Event); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	} else {
		ev = sampleFor(rule.Trigger)
	}
	ev.EventID = "" // test runs never collide with real deliveries
	raw, _ := json.Marshal(ev)

	run, err := s.engine.StartTestRun(r.Context(), rule.Rule, ev, raw, "test:"+userFrom(r.Context()).Username)
	if err != nil {
		s.storeError(w, err)
		return
	}
	// The run continues in the background; the UI polls GET /api/runs/{id}.
	writeJSON(w, http.StatusAccepted, map[string]any{"run": run, "event": ev, "matchesTrigger": rule.Trigger.Matches(ev)})
}

func (s *Server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad id")
		return
	}
	run, err := s.store.GetRun(r.Context(), id)
	if err != nil {
		s.storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func (s *Server) handleListEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	f := store.EventQuery{Limit: limit, Before: before, Text: q.Get("q"), Outcome: q.Get("outcome")}
	// since/until are RFC 3339 instants (the UI sends local day bounds).
	for _, p := range []struct {
		name string
		dst  *time.Time
	}{{"since", &f.Since}, {"until", &f.Until}} {
		if v := q.Get(p.name); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				writeError(w, http.StatusBadRequest, p.name+" must be an RFC 3339 time")
				return
			}
			*p.dst = t
		}
	}
	list, err := s.store.SearchEvents(r.Context(), f)
	if err != nil {
		s.storeError(w, err)
		return
	}
	for i := range list {
		s.withMatrix(&list[i])
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleGetEvent(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad id")
		return
	}
	ev, err := s.store.GetEvent(r.Context(), id)
	if err != nil {
		s.storeError(w, err)
		return
	}
	s.withMatrix(&ev)
	writeJSON(w, http.StatusOK, ev)
}

// handleReplayEvent re-dispatches a stored event through all enabled rules.
func (s *Server) handleReplayEvent(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad id")
		return
	}
	stored, err := s.store.GetEvent(r.Context(), id)
	if err != nil {
		s.storeError(w, err)
		return
	}
	if store.IsCheckEvent(stored.Topic, stored.Code) {
		writeError(w, http.StatusBadRequest, "secret checks can't be replayed through rules")
		return
	}
	s.simulate(w, r, stored.Payload)
}

// handleSimulate dispatches an arbitrary payload as if YourSix had sent it.
func (s *Server) handleSimulate(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad body")
		return
	}
	s.simulate(w, r, body)
}

func (s *Server) simulate(w http.ResponseWriter, r *http.Request, payload []byte) {
	ev, err := yoursix.Parse(payload)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ev.EventID = ""
	raw, _ := json.Marshal(ev)
	res, err := s.engine.Dispatch(r.Context(), ev, raw, "simulate:"+userFrom(r.Context()).Username, true)
	if err != nil {
		s.storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// withMatrix adds the "Open in Matrix" deeplink: the event's camera (or
// alarm group) playing back from when it occurred.
func (s *Server) withMatrix(ev *store.EventView) {
	at := ev.ReceivedAt
	if t, err := time.Parse(time.RFC3339, ev.Occurred); err == nil {
		at = t
	}
	ev.MatrixURL = yoursix.MatrixURL(s.cfg.PlatformURL, ev.DeviceID, ev.VideoSourceID, ev.GroupID, at)
}

// handleHistory lists the edit log, newest first: ?kind=rule|action,
// ?id=N for one item, ?before=REVISION_ID to page.
func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := store.HistoryFilter{Kind: q.Get("kind")}
	switch f.Kind {
	case "", store.KindRule, store.KindAction, store.KindSchedule:
	default:
		writeError(w, http.StatusBadRequest, "kind must be rule, action or schedule")
		return
	}
	f.ItemID, _ = strconv.ParseInt(q.Get("id"), 10, 64)
	f.Before, _ = strconv.ParseInt(q.Get("before"), 10, 64)
	f.Limit, _ = strconv.Atoi(q.Get("limit"))
	list, err := s.store.ListRevisions(r.Context(), f)
	if err != nil {
		s.storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// sampleFor is a sample event for a trigger's first topic and code.
func sampleFor(t rules.Trigger) yoursix.Event {
	topic, code := yoursix.TopicDevice, "vmd"
	if len(t.Topics) > 0 {
		topic = t.Topics[0]
	}
	if len(t.Codes) > 0 {
		code = t.Codes[0]
		// A qualified code ("device:vmd") names its own topic.
		if i := strings.IndexByte(code, ':'); i > 0 {
			topic, code = code[:i], code[i+1:]
		}
	}
	return yoursix.Sample(topic, code)
}

// handlePreview renders a rule's templates (as being edited, not saved)
// against an event: the given payload, or a sample matching its trigger.
func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Rule  rules.Rule      `json:"rule"`
		Event json.RawMessage `json:"event"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	ev := sampleFor(req.Rule.Trigger)
	if len(req.Event) > 0 && string(req.Event) != "null" {
		var err error
		if ev, err = yoursix.Parse(req.Event); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	acts, onFailure, watches := s.engine.Preview(r.Context(), req.Rule, ev)
	writeJSON(w, http.StatusOK, map[string]any{"event": ev, "matchesTrigger": req.Rule.Trigger.Matches(ev), "actions": acts, "onFailure": onFailure, "watches": watches})
}
