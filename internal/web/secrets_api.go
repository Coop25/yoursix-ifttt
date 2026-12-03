package web

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"yoursix-ifttt/internal/actions"
	"yoursix-ifttt/internal/engine"
	"yoursix-ifttt/internal/rules"
	"yoursix-ifttt/internal/secrets"
	"yoursix-ifttt/internal/store"
)

// ruleEditor records who is saving a rule and checks that every secret the
// rule references belongs to them (or is an operator env secret). The saver
// becomes the rule's owner, and runs use only the owner's secrets.
func (s *Server) ruleEditor(w http.ResponseWriter, r *http.Request, rule rules.Rule) (store.Editor, bool) {
	u := userFrom(r.Context())
	if err := s.secrets.CheckRule(r.Context(), u.ID, rule.AllActions()); err != nil {
		writeError(w, http.StatusBadRequest, rule.Relabel(err).Error())
		return store.Editor{}, false
	}
	if err := s.checkRequestActions(r, u.ID, rule.AllActions()); err != nil {
		writeError(w, http.StatusBadRequest, rule.Relabel(err).Error())
		return store.Editor{}, false
	}
	if err := s.checkOnFailureWatch(r.Context(), rule.OnFailure); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return store.Editor{}, false
	}
	return editorFor(u), true
}

func editorFor(u User) store.Editor {
	name := u.DisplayName
	if name == "" {
		name = u.Username
	}
	return store.Editor{ID: u.ID, Name: name}
}

// Secrets are scoped to the signed-in admin: every handler uses the session's
// user ID, never one from the request, and no handler returns a value.

func (s *Server) handleListSecrets(w http.ResponseWriter, r *http.Request) {
	if !s.secrets.Enabled() {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "secrets": []any{}, "error": secrets.ErrDisabled.Error()})
		return
	}
	list, err := s.secrets.List(r.Context(), userFrom(r.Context()).ID)
	if err != nil {
		s.storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": true, "secrets": list})
}

func (s *Server) handlePutSecret(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Value string `json:"value"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	u := userFrom(r.Context())
	name, err := s.secrets.Put(r.Context(), u.ID, u.Username, r.PathValue("name"), req.Value)
	switch {
	case errors.Is(err, secrets.ErrDisabled):
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	case errors.Is(err, secrets.ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
		return
	case err != nil:
		s.storeError(w, err)
		return
	}
	// Log the name only, never the value.
	s.log.Info("secret saved", "name", name, "owner", u.Username)
	// A new value is checked straight away (PutSecret already reset the state).
	if _, err := s.store.GetSecretCheck(r.Context(), u.ID, name); err == nil {
		s.engine.RunCheck(u.ID, name, engine.ReasonReplaced)
	}
	writeJSON(w, http.StatusOK, map[string]string{"name": name})
}

// checkTarget is the signed-in admin and the secret named in the path, for
// the check handlers. Checks are as private as the secrets they belong to.
func (s *Server) checkTarget(w http.ResponseWriter, r *http.Request) (User, string, bool) {
	if !s.secrets.Enabled() {
		writeError(w, http.StatusServiceUnavailable, secrets.ErrDisabled.Error())
		return User{}, "", false
	}
	name, err := secrets.NormalizeName(r.PathValue("name"))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return User{}, "", false
	}
	return userFrom(r.Context()), name, true
}

func (s *Server) handlePutSecretCheck(w http.ResponseWriter, r *http.Request) {
	u, name, ok := s.checkTarget(w, r)
	if !ok {
		return
	}
	var c rules.SecretCheck
	if !decodeBody(w, r, &c) {
		return
	}
	has, err := s.store.HasSecret(r.Context(), u.ID, name)
	if err != nil {
		s.storeError(w, err)
		return
	}
	if !has {
		writeError(w, http.StatusNotFound, "no secret "+name)
		return
	}
	if err := c.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.validateCheck(r, u.ID, name, c); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	v, err := s.store.PutSecretCheck(r.Context(), u.ID, name, c, time.Now().Add(time.Duration(c.IntervalSeconds)*time.Second))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no secret "+name)
		return
	}
	if err != nil {
		s.storeError(w, err)
		return
	}
	s.log.Info("secret check saved", "name", name, "owner", u.Username)
	s.engine.RunCheck(u.ID, name, engine.ReasonSaved)
	writeJSON(w, http.StatusOK, v)
}

// validateCheck checks what a check runs: a saved action, not a wait, that
// sends the secret and that owner may use, with no secrets in its parameters;
// and on-invalid actions held to the rules for a rule's on-failure actions.
func (s *Server) validateCheck(r *http.Request, owner, name string, c rules.SecretCheck) error {
	ctx := r.Context()
	run := []rules.Action{c.Action()}
	if err := actions.ForbiddenSecretRefs(run); err != nil {
		return checkLabel(err, 0)
	}
	sr, err := s.store.SavedRequest(ctx, c.RequestID)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("run: saved action #%d doesn't exist", c.RequestID)
	}
	if err != nil {
		return err
	}
	if sr.Request.Type == rules.ActionDelay {
		return errors.New("run: a check can't run a wait")
	}
	refs, err := actions.SavedSecretRefs(ctx, s.store, sr)
	if err != nil {
		return fmt.Errorf("run: %w", err)
	}
	if !slices.Contains(refs, name) {
		return fmt.Errorf(`run: saved action %q doesn't use {{ secret %q }}, so it can't check it`, sr.Name, name)
	}
	if err := s.checkRequestActions(r, owner, append(run, c.OnInvalid...)); err != nil {
		return checkLabel(err, 0)
	}
	if err := s.secrets.CheckRule(ctx, owner, c.OnInvalid); err != nil {
		return checkLabel(err, 1)
	}
	if err := s.checkOnFailureWatch(ctx, c.OnInvalid); err != nil {
		return errors.New(strings.Replace(err.Error(), "on-failure action", "on-invalid action", 1))
	}
	if err := actions.CheckTemplates(c.OnInvalid); err != nil {
		return checkLabel(err, 1)
	}
	return nil
}

// checkLabel names the action an ActionError is about. Index 0 of the list
// [check action, on-invalid actions...] is the check's own action; offset 1
// means the list held only the on-invalid actions.
func checkLabel(err error, offset int) error {
	var ae *rules.ActionError
	if !errors.As(err, &ae) {
		return err
	}
	if i := ae.Index + offset; i > 0 {
		return fmt.Errorf("on-invalid action %d: %w", i, ae.Err)
	}
	return fmt.Errorf("run: %w", ae.Err)
}

func (s *Server) handleDeleteSecretCheck(w http.ResponseWriter, r *http.Request) {
	u, name, ok := s.checkTarget(w, r)
	if !ok {
		return
	}
	if err := s.store.DeleteSecretCheck(r.Context(), u.ID, name); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		s.storeError(w, err)
		return
	}
	s.log.Info("secret check removed", "name", name, "owner", u.Username)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRunSecretCheck(w http.ResponseWriter, r *http.Request) {
	u, name, ok := s.checkTarget(w, r)
	if !ok {
		return
	}
	if _, err := s.store.GetSecretCheck(r.Context(), u.ID, name); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		s.storeError(w, err)
		return
	}
	s.engine.RunCheck(u.ID, name, engine.ReasonCheckNow)
	writeJSON(w, http.StatusAccepted, map[string]bool{"started": true})
}

func (s *Server) handleDeleteSecret(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	if err := s.secrets.Delete(r.Context(), u.ID, r.PathValue("name")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		if errors.Is(err, secrets.ErrInvalid) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.storeError(w, err)
		return
	}
	s.log.Info("secret deleted", "name", strings.ToUpper(r.PathValue("name")), "owner", u.Username)
	w.WriteHeader(http.StatusNoContent)
}
