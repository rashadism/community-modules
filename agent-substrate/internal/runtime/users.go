// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	atev1alpha1 "github.com/openriti-platform/ecosystem-modules/agent-substrate/api/v1alpha1"
	apigen "github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/api/gen"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/store"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/substrate"
)

const (
	// maxUserChanges is for suspend, wake and delete, which hold a session.
	maxUserRequests = 32
	maxUserChanges  = 8
	userListTimeout = 20 * time.Second

	defaultSessionPage = 20
	maxSessionPage     = 100
	actorLookups       = 8
)

// UserActions are the actions an OpenRiti role names to let a user see and manage sessions.
type UserActions struct {
	View   string
	Update string
	Delete string
}

var (
	errTooMany = &apiError{http.StatusTooManyRequests, apigen.ErrorCodeTooManyRequests, "Too many calls are in progress. Try again."}
	errNoUser  = &apiError{http.StatusUnauthorized, apigen.ErrorCodeUnauthorized, "Send your OpenRiti token as a Bearer token."}
	errDenied  = &apiError{http.StatusForbidden, apigen.ErrorCodeForbidden, "You are not allowed to do this on the component."}
	errNoScope = &apiError{http.StatusBadRequest, apigen.ErrorCodeInvalidRequest,
		"The namespace, project, component and environment query parameters are required."}
)

func contains(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

// subjectOf reads the token unverified, only to name the user in the audit record. openriti-api has checked it by then.
func subjectOf(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Sub string `json:"sub"`
	}
	_ = json.Unmarshal(payload, &claims)
	return claims.Sub
}

// UserHandler serves OpenRiti users, from the portal or the CLI. A request names a component in an environment,
// and openriti-api decides whether the user may take the action on it.
func (g *Runtime) UserHandler(authz Authorizer, actions UserActions) http.Handler {
	mux := http.NewServeMux()
	requests := make(chan struct{}, maxUserRequests)
	changes := make(chan struct{}, maxUserChanges)

	agent := func(action string, next func(http.ResponseWriter, *http.Request, *store.Agent)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			select {
			case requests <- struct{}{}:
				defer func() { <-requests }()
			default:
				g.fail(w, r, errTooMany)
				return
			}
			token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok || token == "" {
				g.fail(w, r, errNoUser)
				return
			}
			q := r.URL.Query()
			scope := store.Scope{Namespace: q.Get("namespace"), Project: q.Get("project"),
				Component: q.Get("component"), Environment: q.Get("environment")}
			if scope.Namespace == "" || scope.Project == "" || scope.Component == "" || scope.Environment == "" {
				g.fail(w, r, errNoScope)
				return
			}
			allowed, err := authz.Allowed(r.Context(), token, action, scope)
			switch {
			case errors.Is(err, ErrUnauthenticated):
				g.fail(w, r, errNoUser)
				return
			case err != nil:
				g.log.Error("The user could not be checked", "error", err)
				g.fail(w, r, errNotReady)
				return
			case !allowed:
				g.fail(w, r, errDenied)
				return
			}
			found, err := g.store.AgentByScope(r.Context(), scope)
			if errors.Is(err, store.ErrNotFound) {
				g.fail(w, r, &apiError{http.StatusNotFound, apigen.ErrorCodeAgentNotFound, "The component runs no agent in this environment."})
				return
			}
			if err != nil {
				g.fail(w, r, err)
				return
			}
			next(w, r.WithContext(asUser(r.Context(), subjectOf(token))), found)
		}
	}
	session := func(action string, next func(http.ResponseWriter, *http.Request, *store.Session)) http.HandlerFunc {
		return agent(action, func(w http.ResponseWriter, r *http.Request, found *store.Agent) {
			s, err := g.store.Session(r.Context(), r.PathValue("id"))
			if errors.Is(err, store.ErrNotFound) ||
				(err == nil && (s.AgentUID != found.UID || s.State == store.SessionDeleted)) {
				g.fail(w, r, errNoSession)
				return
			}
			if err != nil {
				g.fail(w, r, err)
				return
			}
			next(w, r, s)
		})
	}
	change := func(action, name string, next func(http.ResponseWriter, *http.Request, *store.Session)) http.HandlerFunc {
		return session(action, func(w http.ResponseWriter, r *http.Request, s *store.Session) {
			w, done := g.audited(w, r, name, s)
			defer done()
			select {
			case changes <- struct{}{}:
				defer func() { <-changes }()
			default:
				g.fail(w, r, errTooMany)
				return
			}
			next(w, r, s)
		})
	}

	const base = "/api/v1alpha1"
	mux.HandleFunc("GET "+base+"/template", agent(actions.View, g.getTemplate))
	mux.HandleFunc("GET "+base+"/sessions", agent(actions.View, g.listSessions))
	mux.HandleFunc("GET "+base+"/sessions/{id}", session(actions.View, g.getSession))
	mux.HandleFunc("POST "+base+"/sessions/{id}/suspend", change(actions.Update, "suspend", g.suspendSession))
	mux.HandleFunc("POST "+base+"/sessions/{id}/wake", change(actions.Update, "wake", g.wakeSession))
	mux.HandleFunc("DELETE "+base+"/sessions/{id}", change(actions.Delete, "delete", g.deleteSession))
	return mux
}

type templateStatus struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	// ReadyRevision is the revision new sessions start on.
	ReadyRevision string             `json:"readyRevision,omitempty"`
	Revisions     []templateRevision `json:"revisions"`
}

type templateRevision struct {
	Revision         string        `json:"revision"`
	State            string        `json:"state"`
	Message          string        `json:"message,omitempty"`
	CreatedAt        time.Time     `json:"createdAt"`
	SleepTrigger     string        `json:"sleepTrigger"`
	IdleAfterSeconds int           `json:"idleAfterSeconds,omitempty"`
	Sessions         sessionCounts `json:"sessions"`
}

type sessionCounts struct {
	Total     int `json:"total"`
	Awake     int `json:"awake"`
	Suspended int `json:"suspended"`
	Failed    int `json:"failed"`
}

// getTemplate returns the agent's revisions, newest first, with the sessions on each.
func (g *Runtime) getTemplate(w http.ResponseWriter, r *http.Request, agent *store.Agent) {
	revisions, err := g.store.Revisions(r.Context(), agent.UID)
	if err != nil {
		g.fail(w, r, err)
		return
	}
	counts, err := g.store.SessionCounts(r.Context(), agent.UID)
	if err != nil {
		g.fail(w, r, err)
		return
	}
	out := templateStatus{Name: agent.Name, Namespace: agent.Namespace, ReadyRevision: agent.ReadyRevision,
		Revisions: make([]templateRevision, 0, len(revisions))}
	for i := len(revisions) - 1; i >= 0; i-- {
		rev := revisions[i]
		item := templateRevision{Revision: rev.Revision, State: string(rev.State), Message: rev.Message,
			CreatedAt: rev.CreatedAt, SleepTrigger: string(rev.Spec.SleepTrigger),
			Sessions: sessionCounts(counts[rev.Revision])}
		if rev.Spec.SleepTrigger == atev1alpha1.SleepTriggerIdle {
			item.IdleAfterSeconds = int(rev.Spec.IdleAfter.Seconds())
		}
		out.Revisions = append(out.Revisions, item)
	}
	writeJSON(w, http.StatusOK, out)
}

type sessionList struct {
	Items []apigen.Session `json:"items"`
	// NextCursor is set when there are more sessions.
	NextCursor string `json:"nextCursor,omitempty"`
}

// listSessions returns one page, newest first, with the state Substrate reports for each actor.
func (g *Runtime) listSessions(w http.ResponseWriter, r *http.Request, agent *store.Agent) {
	limit := defaultSessionPage
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxSessionPage {
			g.fail(w, r, &apiError{http.StatusBadRequest, apigen.ErrorCodeInvalidRequest,
				"limit must be between 1 and " + strconv.Itoa(maxSessionPage) + "."})
			return
		}
		limit = n
	}
	sessions, err := g.store.SessionsPage(r.Context(), agent.UID, limit+1, r.URL.Query().Get("cursor"))
	if errors.Is(err, store.ErrNotFound) {
		g.fail(w, r, &apiError{http.StatusBadRequest, apigen.ErrorCodeInvalidRequest, "The cursor is not valid."})
		return
	}
	if err != nil {
		g.fail(w, r, err)
		return
	}
	out := sessionList{Items: make([]apigen.Session, 0, len(sessions))}
	if len(sessions) > limit {
		sessions = sessions[:limit]
		out.NextCursor = sessions[limit-1].ID
	}

	lookups, cancel := context.WithTimeout(r.Context(), userListTimeout)
	defer cancel()
	states := make([]string, len(sessions))
	work := make(chan int)
	var wg sync.WaitGroup
	for range actorLookups {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				actor, err := g.substrate.GetActor(lookups, sessions[i].Atespace, sessions[i].ID)
				switch {
				case err == nil:
					states[i] = actorState(actor)
				case substrate.IsNotFound(err):
					g.lost(lookups, sessions[i])
				}
			}
		}()
	}
	for i, s := range sessions {
		if s.State == store.SessionReady {
			work <- i
		}
	}
	close(work)
	wg.Wait()

	for i, s := range sessions {
		item := describe(r.Context(), s, nil)
		if states[i] != "" {
			item.Actor = &states[i]
		}
		out.Items = append(out.Items, item)
	}
	writeJSON(w, http.StatusOK, out)
}
