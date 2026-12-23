// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	atev1alpha1 "github.com/openriti-platform/ecosystem-modules/agent-substrate/api/v1alpha1"
	apigen "github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/api/gen"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/store"
)

const (
	projectNS = "dp-acme-shop-dev-1234"
	otherNS   = "dp-acme-bank-dev-5678"
	agentHost = "notes." + projectNS + ".svc.cluster.local"
)

type fakePods struct{}

func (fakePods) Synced() bool { return true }

// fakeCallers knows the pod behind each ServiceAccount token.
type fakeCallers map[string]*Pod

func (f fakeCallers) Identify(_ context.Context, token string) (*Pod, error) {
	if pod, ok := f[token]; ok {
		return pod, nil
	}
	return nil, errBadCallerToken
}

const (
	web    = "web-token"
	cart   = "cart-token"
	teller = "teller-token"
	nobody = ""

	selfHost = "runtime-api.openriti-substrate-runtime.svc.cluster.local"
)

type fakeStore struct {
	mu       sync.Mutex
	agents   map[string]*store.Agent
	sessions map[string]*store.Session
	byReq    map[string]string
}

func (f *fakeStore) AgentByHost(_ context.Context, host string) (*store.Agent, error) {
	if a, ok := f.agents[host]; ok {
		return a, nil
	}
	return nil, store.ErrNotFound
}

func (f *fakeStore) Agent(context.Context, string) (*store.Agent, error) {
	return nil, store.ErrNotFound
}

func (f *fakeStore) AgentByScope(_ context.Context, scope store.Scope) (*store.Agent, error) {
	for _, a := range f.agents {
		if a.Scope == scope {
			return a, nil
		}
	}
	return nil, store.ErrNotFound
}

func (f *fakeStore) SessionsPage(_ context.Context, agentUID string, limit int, _ string) ([]*store.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*store.Session
	for _, s := range f.sessions {
		if s.AgentUID == agentUID && s.State != store.SessionDeleted && len(out) < limit {
			copied := *s
			out = append(out, &copied)
		}
	}
	return out, nil
}

func (f *fakeStore) SessionCounts(_ context.Context, agentUID string) (map[string]store.SessionCounts, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]store.SessionCounts{}
	for _, s := range f.sessions {
		if s.AgentUID != agentUID || s.State == store.SessionDeleted {
			continue
		}
		c := out[s.Revision]
		c.Total++
		switch {
		case s.State == store.SessionReady && s.Awake:
			c.Awake++
		case s.State == store.SessionReady:
			c.Suspended++
		case s.State == store.SessionFailed || s.State == store.SessionLost:
			c.Failed++
		}
		out[s.Revision] = c
	}
	return out, nil
}

func (f *fakeStore) Revisions(_ context.Context, agentUID string) ([]*store.Revision, error) {
	return []*store.Revision{
		{AgentUID: agentUID, Revision: "r-0", State: store.RevisionFailed, Message: "the image could not be pulled",
			Spec: store.RevisionSpec{SleepTrigger: atev1alpha1.SleepTriggerNever}},
		{AgentUID: agentUID, Revision: "r-1", State: store.RevisionReady,
			Spec: store.RevisionSpec{SleepTrigger: atev1alpha1.SleepTriggerIdle, IdleAfter: 10 * time.Minute}},
	}, nil
}

func (f *fakeStore) Revision(_ context.Context, agentUID, revision string) (*store.Revision, error) {
	return &store.Revision{AgentUID: agentUID, Revision: revision, ActorTemplate: "tpl-" + revision,
		Spec: store.RevisionSpec{Egress: []atev1alpha1.EgressRule{{Host: "api.example.com"}}}}, nil
}

func (f *fakeStore) CreateSession(_ context.Context, agentUID, creator, requestID, _ string,
	_ time.Duration) (*store.Session, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id, ok := f.byReq[agentUID+"/"+creator+"/"+requestID]; ok {
		if s := f.sessions[id]; s.State == store.SessionCreating || s.State == store.SessionReady {
			return s, false, nil
		}
	}
	var agent *store.Agent
	for _, a := range f.agents {
		if a.UID == agentUID {
			agent = a
		}
	}
	if agent == nil || agent.ReadyRevision == "" {
		return nil, false, store.ErrNoRevision
	}
	s := &store.Session{ID: uuid.NewString(), AgentUID: agentUID, Revision: agent.ReadyRevision,
		Namespace: agent.Namespace, Atespace: agent.Atespace, Creator: creator, RequestID: requestID,
		State: store.SessionCreating}
	f.sessions[s.ID] = s
	f.byReq[agentUID+"/"+creator+"/"+requestID] = s.ID
	return s, true, nil
}

func (f *fakeStore) Session(_ context.Context, id string) (*store.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.sessions[id]; ok {
		copied := *s
		return &copied, nil
	}
	return nil, store.ErrNotFound
}

func (f *fakeStore) Claim(context.Context, string, string, time.Duration) (bool, error) {
	return true, nil
}
func (f *fakeStore) ClaimIdle(context.Context, string, string, time.Duration, time.Time) (bool, error) {
	return true, nil
}
func (f *fakeStore) Release(context.Context, string, string) error { return nil }

func (f *fakeStore) SetReady(_ context.Context, id, _, actorUID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions[id].State, f.sessions[id].ActorUID = store.SessionReady, actorUID
	return nil
}

func (f *fakeStore) SetState(_ context.Context, id string, state store.SessionState, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions[id].State = state
	return nil
}

func (f *fakeStore) Touch(_ context.Context, id string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.sessions[id]
	return ok && s.State == store.SessionReady, nil
}

func (f *fakeStore) Refresh(_ context.Context, ids []string) ([]string, error) { return ids, nil }
func (f *fakeStore) Postpone(context.Context, string) error                    { return nil }
func (f *fakeStore) SetAwake(_ context.Context, id string, awake bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.sessions[id]; ok {
		s.Awake = awake
	}
	return nil
}
func (f *fakeStore) MarkBusy(context.Context, string) (time.Time, error) { return time.Now(), nil }
func (f *fakeStore) IdleSessions(context.Context, int) ([]*store.IdleSession, error) {
	return nil, nil
}
func (f *fakeStore) Ping(context.Context) error { return nil }

type fakeSubstrate struct {
	mu        sync.Mutex
	actors    map[string]string
	policies  map[string][]*ateapi.EgressRule
	failRule  bool
	resumeErr error
}

func (f *fakeSubstrate) GetActor(_ context.Context, atespace, name string) (*ateapi.Actor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.actors[atespace+"/"+name]; !ok {
		return nil, status.Error(codes.NotFound, "no actor")
	}
	return &ateapi.Actor{Status: &ateapi.ActorStatus{State: ateapi.ActorState_ACTOR_STATE_SUSPENDED}}, nil
}

func (f *fakeSubstrate) CreateActor(_ context.Context, atespace, name, template string) (*ateapi.Actor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.actors[atespace+"/"+name] = template
	return &ateapi.Actor{Metadata: &ateapi.ResourceMetadata{Uid: "uid-" + name}}, nil
}

func (f *fakeSubstrate) DeleteActor(_ context.Context, atespace, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.actors, atespace+"/"+name)
	return nil
}

func (f *fakeSubstrate) SuspendActor(ctx context.Context, atespace, name string) (*ateapi.Actor, error) {
	return f.GetActor(ctx, atespace, name)
}

func (f *fakeSubstrate) ResumeActor(ctx context.Context, atespace, name string) (*ateapi.Actor, error) {
	if f.resumeErr != nil {
		return nil, f.resumeErr
	}
	return f.GetActor(ctx, atespace, name)
}

func (f *fakeSubstrate) SetEgressPolicy(_ context.Context, atespace, name string, rules []*ateapi.EgressRule) error {
	if f.failRule {
		return errors.New("policy refused")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.policies[atespace+"/"+name] = rules
	return nil
}

type harness struct {
	gw        *Runtime
	store     *fakeStore
	substrate *fakeSubstrate
	// upstream records what reached Substrate's router.
	upstream chan *http.Request
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	upstream := make(chan *http.Request, 8)
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream <- r.Clone(context.Background())
		_, _ = io.WriteString(w, "from the actor")
	}))
	t.Cleanup(router.Close)
	routerURL, err := url.Parse(router.URL)
	require.NoError(t, err)

	st := &fakeStore{
		agents: map[string]*store.Agent{
			"notes." + projectNS: {UID: "agent-1", Namespace: projectNS, Name: "notes", Atespace: projectNS + "-aaaa",
				ComponentUID: "component-notes", ReadyRevision: "r-1",
				Scope: store.Scope{Namespace: "acme", Project: "shop", Component: "notes", Environment: "dev"}},
			"vault." + otherNS: {UID: "agent-2", Namespace: otherNS, Name: "vault", Atespace: otherNS + "-bbbb",
				ComponentUID: "component-vault", ReadyRevision: "r-1",
				Scope: store.Scope{Namespace: "acme", Project: "bank", Component: "vault", Environment: "dev"}},
		},
		sessions: map[string]*store.Session{},
		byReq:    map[string]string{},
	}
	ate := &fakeSubstrate{actors: map[string]string{}, policies: map[string][]*ateapi.EgressRule{}}
	callers := fakeCallers{
		web:    {Namespace: projectNS, Name: "web-1", Labels: map[string]string{"openriti.dev/component-uid": "web"}},
		cart:   {Namespace: projectNS, Name: "cart-1", Labels: map[string]string{"openriti.dev/release-line-component-uid": "cart"}},
		teller: {Namespace: otherNS, Name: "teller-1"},
	}
	cfg := Config{
		ReplicaID: "replica-1", ClusterDomain: "cluster.local", SelfHost: selfHost,
		Router: routerURL, CallAudience: "call", SessionAudience: "session", CredentialProvider: "k8s.io/default",
		ClaimTTL: time.Minute, CreateTimeout: 5 * time.Second, SuspendTimeout: 5 * time.Second, SleepInterval: time.Hour,
	}
	gw := New(cfg, st, ate, fakePods{}, callers, NewTokenVerifier("https://idp.invalid", http.DefaultClient),
		http.DefaultTransport, http.DefaultTransport, slog.New(slog.DiscardHandler))
	return &harness{gw: gw, store: st, substrate: ate, upstream: upstream}
}

// do sends a call with the caller's token, to runtime-api when it is for the session API and to runtime-proxy otherwise.
func (h *harness) do(method, host, path, token string, headers map[string]string, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://"+host+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	if host == selfHost || strings.HasPrefix(path, apiPrefix) {
		h.gw.APIHandler().ServeHTTP(rec, req)
	} else {
		h.gw.ProxyHandler().ServeHTTP(rec, req)
	}
	return rec
}

func (h *harness) createSession(t *testing.T, requestID string) string {
	t.Helper()
	rec := h.do(http.MethodPost, agentHost, "/_ate/v1alpha1/sessions", web, nil, `{"requestId":"`+requestID+`"}`)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var out apigen.Session
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out.Id.String()
}

func TestCreateSessionWritesPolicyBeforeReady(t *testing.T) {
	h := newHarness(t)
	id := h.createSession(t, "user-1")

	atespace := projectNS + "-aaaa"
	assert.Equal(t, "tpl-r-1", h.substrate.actors[atespace+"/"+id])
	rules := h.substrate.policies[atespace+"/"+id]
	require.Len(t, rules, 3)
	assert.Equal(t, []string{"api.example.com"}, rules[0].GetHttps().GetHostnames())
	assert.Equal(t, []string{"*." + projectNS + ".svc.cluster.local"}, rules[1].GetHttp().GetHostnames())
	assert.Equal(t, []string{"call"}, rules[1].GetHttp().GetEffects().GetReplaceHeaders()[0].GetActorJwt().GetAudiences())
	assert.Equal(t, []string{"session"}, rules[2].GetHttp().GetEffects().GetReplaceHeaders()[0].GetActorJwt().GetAudiences())
	assert.Equal(t, store.SessionReady, h.store.sessions[id].State)
	assert.Equal(t, "component:web", h.store.sessions[id].Creator)

	again := h.do(http.MethodPost, agentHost, "/_ate/v1alpha1/sessions", web, nil, `{"requestId":"user-1"}`)
	assert.Equal(t, http.StatusOK, again.Code)
	assert.Contains(t, again.Body.String(), id)
}

func TestSessionIsNotUsableWithoutItsPolicy(t *testing.T) {
	h := newHarness(t)
	h.substrate.failRule = true
	rec := h.do(http.MethodPost, agentHost, "/_ate/v1alpha1/sessions", web, nil, `{"requestId":"user-1"}`)
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	for id, s := range h.store.sessions {
		assert.Equal(t, store.SessionFailed, s.State)
		assert.NotContains(t, h.substrate.actors, projectNS+"-aaaa/"+id, "the actor of a failed session is deleted")
	}
}

func TestForwardSetsTheTargetItself(t *testing.T) {
	h := newHarness(t)
	id := h.createSession(t, "user-1")

	rec := h.do(http.MethodGet, agentHost, "/notes?x=1", web, map[string]string{
		SessionHeader:      id,
		"Ate-Target-Actor": otherNS + "-bbbb/someone-else",
		"X-Forwarded-For":  "1.2.3.4",
	}, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "from the actor", rec.Body.String())

	got := <-h.upstream
	assert.Equal(t, []string{projectNS + "-aaaa/" + id}, got.Header.Values("Ate-Target-Actor"))
	assert.Empty(t, got.Header.Get("Authorization"), "the caller's token does not reach the agent")
	assert.Empty(t, got.Header.Get("X-Forwarded-For"))
	assert.Equal(t, agentHost, got.Host)
	assert.Equal(t, "/notes?x=1", got.URL.RequestURI())
}

func TestCallersOutsideTheProjectLearnNothing(t *testing.T) {
	h := newHarness(t)
	id := h.createSession(t, "user-1")

	tests := []struct {
		name, method, host, path, token string
		headers                         map[string]string
		body                            string
	}{
		{"another project's pod calls the agent", http.MethodGet, agentHost, "/", teller,
			map[string]string{SessionHeader: id}, ""},
		{"another project's pod creates a session", http.MethodPost, agentHost, "/_ate/v1alpha1/sessions", teller,
			nil, `{"requestId":"x"}`},
		{"another project's pod reads a session", http.MethodGet, agentHost, "/_ate/v1alpha1/sessions/" + id, teller, nil, ""},
		{"an unknown host", http.MethodGet, "nothing." + projectNS + ".svc.cluster.local", "/", web, nil, ""},
		{"a bare name resolves in the caller's own namespace only", http.MethodGet, "notes", "/", teller, nil, ""},
		{"a pod uses runtime-api's own address", http.MethodPost, selfHost,
			"/_ate/v1alpha1/session/suspend", web, nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := h.do(tt.method, tt.host, tt.path, tt.token, tt.headers, tt.body)
			assert.Equal(t, http.StatusNotFound, rec.Code)
			assert.Contains(t, rec.Body.String(), "AGENT_NOT_FOUND")
		})
	}

	t.Run("a call to a session with no token", func(t *testing.T) {
		rec := h.do(http.MethodGet, agentHost, "/", nobody, map[string]string{SessionHeader: id}, "")
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})
	select {
	case <-h.upstream:
		t.Fatal("a refused call reached the router")
	default:
	}
}

func TestSessionBelongsToItsAgent(t *testing.T) {
	h := newHarness(t)
	h.store.agents["other."+projectNS] = &store.Agent{UID: "agent-3", Namespace: projectNS, Name: "other",
		Atespace: projectNS + "-aaaa", ReadyRevision: "r-1"}
	id := h.createSession(t, "user-1")
	otherHost := "other." + projectNS + ".svc.cluster.local"

	for _, rec := range []*httptest.ResponseRecorder{
		h.do(http.MethodGet, otherHost, "/", web, map[string]string{SessionHeader: id}, ""),
		h.do(http.MethodGet, otherHost, "/_ate/v1alpha1/sessions/"+id, web, nil, ""),
		h.do(http.MethodDelete, otherHost, "/_ate/v1alpha1/sessions/"+id, web, nil, ""),
		h.do(http.MethodGet, agentHost, "/", web, map[string]string{SessionHeader: "not-a-session"}, ""),
		h.do(http.MethodGet, agentHost, "/", web, map[string]string{SessionHeader: strings.ToUpper(id)}, ""),
		h.do(http.MethodGet, agentHost, "/", web, map[string]string{SessionHeader: "{" + id + "}"}, ""),
	} {
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Contains(t, rec.Body.String(), "SESSION_NOT_FOUND")
	}
	assert.Contains(t, h.substrate.actors, projectNS+"-aaaa/"+id)
}

func TestOtherNamespacesAreRefusedBeforeAnyLookup(t *testing.T) {
	h := newHarness(t)
	looked := 0
	h.gw.agents.lookup = func(ctx context.Context, host string) (*store.Agent, error) {
		looked++
		return h.store.AgentByHost(ctx, host)
	}
	rec := h.do(http.MethodGet, agentHost, "/", teller, nil, "")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Zero(t, looked, "a host in another namespace costs no lookup")
}

func TestRefusedMethods(t *testing.T) {
	h := newHarness(t)
	id := h.createSession(t, "user-1")
	for _, method := range []string{http.MethodConnect, http.MethodTrace} {
		rec := h.do(method, agentHost, "/", web, map[string]string{SessionHeader: id}, "")
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, method)
	}
}

func TestBusyProbeDoesNotFollowRedirects(t *testing.T) {
	inside := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the probe followed a redirect")
	}))
	defer inside.Close()
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, inside.URL, http.StatusFound)
	}))
	defer router.Close()
	h := newHarness(t)
	u, err := url.Parse(router.URL)
	require.NoError(t, err)
	h.gw.cfg.Router = u
	assert.False(t, h.gw.working(context.Background(), "atespace/session", "/busy"))
}

func TestActivityCountsEachRequestOnItsOwnEntry(t *testing.T) {
	a := newActivity()
	first := a.admit("s1", "agent-1", "component:c1")
	assert.True(t, a.busy("s1"))

	a.forget("s1")
	second := a.admit("s1", "agent-1", "component:c1")
	a.end(first)
	assert.True(t, a.busy("s1"), "an older request ending does not close a newer one")
	a.end(second)
	assert.False(t, a.busy("s1"))

	entry, known := a.begin("s1", "agent-2", "")
	assert.True(t, known)
	assert.Nil(t, entry, "a session is not served under another agent")
	entry, known = a.begin("s1", "agent-1", "actor:a/other")
	assert.True(t, known)
	assert.Nil(t, entry, "an agent does not use a session it did not start")

	ids := a.pending()
	assert.Equal(t, []string{"s1"}, ids)
	a.flushed(ids, ids, time.Now())
	assert.Empty(t, a.pending())

	// A session the database would not record is forgotten, so its next call asks the database.
	third := a.admit("s2", "agent-1", "component:c1")
	a.end(third)
	a.flushed(a.pending(), nil, time.Now())
	_, known = a.begin("s2", "agent-1", "")
	assert.False(t, known)
}

func TestCallNeedsASession(t *testing.T) {
	h := newHarness(t)
	rec := h.do(http.MethodGet, agentHost, "/", web, nil, "")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Empty(t, h.store.sessions, "a call without a session never starts one")

	bad := h.do(http.MethodPost, agentHost, "/_ate/v1alpha1/sessions", web, nil, `{"requestId":"has spaces"}`)
	assert.Equal(t, http.StatusBadRequest, bad.Code)
}

func TestDeleteSession(t *testing.T) {
	h := newHarness(t)
	id := h.createSession(t, "user-1")
	rec := h.do(http.MethodDelete, agentHost, "/_ate/v1alpha1/sessions/"+id, web, nil, "")
	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.NotContains(t, h.substrate.actors, projectNS+"-aaaa/"+id)
	after := h.do(http.MethodGet, agentHost, "/", web, map[string]string{SessionHeader: id}, "")
	assert.Equal(t, http.StatusNotFound, after.Code)
}

func TestSessionAPINeedsAComponentToken(t *testing.T) {
	h := newHarness(t)
	id := h.createSession(t, "user-1")
	path := "/_ate/v1alpha1/sessions/" + id

	for name, headers := range map[string]map[string]string{
		"no token":             {"Authorization": ""},
		"not a bearer token":   {"Authorization": "Basic d2ViOndlYg=="},
		"a token nobody knows": {"Authorization": "Bearer forged"},
	} {
		t.Run(name, func(t *testing.T) {
			rec := h.do(http.MethodGet, agentHost, path, web, headers, "")
			assert.Equal(t, http.StatusUnauthorized, rec.Code)
			assert.Contains(t, rec.Body.String(), "UNAUTHORIZED")
		})
	}

	t.Run("an actor token Substrate did not issue", func(t *testing.T) {
		rec := h.do(http.MethodGet, agentHost, path, web, map[string]string{ActorTokenHeader: "any"}, "")
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Contains(t, rec.Body.String(), "ACTOR_TOKEN_REQUIRED")
	})

	t.Run("the token names the caller", func(t *testing.T) {
		rec := h.do(http.MethodGet, agentHost, path, web, nil, "")
		assert.Equal(t, http.StatusOK, rec.Code)
		other := h.do(http.MethodGet, agentHost, path, teller, nil, "")
		assert.Equal(t, http.StatusNotFound, other.Code)
		assert.Contains(t, other.Body.String(), "AGENT_NOT_FOUND")
	})
}

func TestOnlyTheCreatorSuspendsOrDeletes(t *testing.T) {
	h := newHarness(t)
	id := h.createSession(t, "user-1")
	path := "/_ate/v1alpha1/sessions/" + id

	for _, rec := range []*httptest.ResponseRecorder{
		h.do(http.MethodPost, agentHost, path+"/suspend", cart, nil, ""),
		h.do(http.MethodDelete, agentHost, path, cart, nil, ""),
	} {
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Contains(t, rec.Body.String(), "FORBIDDEN")
	}
	assert.Contains(t, h.substrate.actors, projectNS+"-aaaa/"+id)

	assert.Equal(t, http.StatusOK, h.do(http.MethodGet, agentHost, path, cart, nil, "").Code)
	assert.Equal(t, http.StatusOK, h.do(http.MethodGet, agentHost, "/", cart, map[string]string{SessionHeader: id}, "").Code)
	assert.Equal(t, http.StatusOK, h.do(http.MethodPost, agentHost, path+"/suspend", web, nil, "").Code)
	assert.Equal(t, http.StatusNoContent, h.do(http.MethodDelete, agentHost, path, web, nil, "").Code)
}

func TestARequestIDBelongsToItsCaller(t *testing.T) {
	h := newHarness(t)
	id := h.createSession(t, "user-1")

	rec := h.do(http.MethodPost, agentHost, "/_ate/v1alpha1/sessions", cart, nil, `{"requestId":"user-1"}`)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var other apigen.Session
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &other))
	assert.NotEqual(t, id, other.Id.String())
	assert.Equal(t, "component:cart", h.store.sessions[other.Id.String()].Creator)
}

func TestARequestIDStartsANewSessionOnceItsSessionEnds(t *testing.T) {
	h := newHarness(t)
	first := h.createSession(t, "user-1")
	rec := h.do(http.MethodDelete, agentHost, "/_ate/v1alpha1/sessions/"+first, web, nil, "")
	require.Equal(t, http.StatusNoContent, rec.Code)
	second := h.createSession(t, "user-1")
	assert.NotEqual(t, first, second)

	delete(h.substrate.actors, projectNS+"-aaaa/"+second)
	rec = h.do(http.MethodGet, agentHost, "/_ate/v1alpha1/sessions/"+second, web, nil, "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotEqual(t, second, h.createSession(t, "user-1"), "a lost session does not hold its request ID")
}

func TestWakeErrorsSayWhetherToTryAgain(t *testing.T) {
	h := newHarness(t)
	id := h.createSession(t, "user-1")
	tests := []struct {
		name   string
		from   codes.Code
		status int
		code   apigen.ErrorCode
		retry  bool
	}{
		{"no worker has room", codes.ResourceExhausted, http.StatusServiceUnavailable, apigen.ErrorCodeUnavailable, true},
		{"Substrate does not answer", codes.Unavailable, http.StatusServiceUnavailable, apigen.ErrorCodeUnavailable, true},
		{"another operation holds the actor", codes.Aborted, http.StatusConflict, apigen.ErrorCodeSessionBusy, false},
		{"the actor crashed or is too large", codes.FailedPrecondition, http.StatusConflict, apigen.ErrorCodeSessionFailed, false},
		{"anything else", codes.Internal, http.StatusInternalServerError, apigen.ErrorCodeInternal, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h.substrate.resumeErr = status.Error(tt.from, "from substrate")
			rec := h.do(http.MethodPost, agentHost, "/_ate/v1alpha1/sessions/"+id+"/wake", web, nil, "")
			assert.Equal(t, tt.status, rec.Code)
			var out apigen.Error
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
			assert.Equal(t, tt.code, out.Error.Code)
			assert.Equal(t, tt.retry, rec.Header().Get("Retry-After") != "")
			assert.NotContains(t, rec.Body.String(), "from substrate")
		})
	}
}

func TestServiceHost(t *testing.T) {
	tests := []struct {
		host, callerNS, want string
		ok                   bool
	}{
		{"notes.shop.svc.cluster.local", "x", "notes.shop", true},
		{"notes.shop.svc.cluster.local:80", "x", "notes.shop", true},
		{"Notes.Shop.SVC.cluster.local.", "x", "notes.shop", true},
		{"notes.shop.svc", "x", "notes.shop", true},
		{"notes.shop", "x", "notes.shop", true},
		{"notes", "shop", "notes.shop", true},
		{"notes", "", "", false},
		{"notes.shop.svc.other.domain", "x", "", false},
		{"a.b.c", "x", "", false},
		{".shop", "x", "", false},
		{"", "x", "", false},
		{"[::1]:80", "x", "", false},
	}
	for _, tt := range tests {
		got, ok := serviceHost(tt.host, tt.callerNS, "cluster.local")
		assert.Equal(t, tt.ok, ok, tt.host)
		assert.Equal(t, tt.want, got, tt.host)
	}
}

func TestAnAgentManagesOnlyTheSessionsItStarted(t *testing.T) {
	agent := &store.Agent{UID: "agent-1", Namespace: projectNS, Atespace: projectNS + "-aaaa"}
	inside := &caller{actor: &Actor{Atespace: projectNS + "-aaaa", Name: "s-1"}}
	outside := &caller{actor: &Actor{Atespace: otherNS + "-bbbb", Name: "s-2"}}
	assert.True(t, admits(agent, inside))
	assert.False(t, admits(agent, outside))
	assert.True(t, admits(agent, &caller{namespace: projectNS}))
	assert.False(t, admits(agent, &caller{namespace: otherNS}))
}
