// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

// Package runtime is runtime-api, the control path, and runtime-proxy, the data path.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"

	apigen "github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/api/gen"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/store"
)

const (
	// SessionHeader carries the session a call is for.
	SessionHeader = "X-Session-Id"
	// targetHeader tells Substrate's router which actor a call is for.
	targetHeader = "Ate-Target-Actor"

	// apiPrefix is the part of an agent's address that runtime-api answers.
	apiPrefix = "/_ate/v1alpha1/"
)

type Config struct {
	// ReplicaID names this replica as the holder of a session claim.
	ReplicaID     string
	ClusterDomain string
	// SelfHost is runtime-api's own Service name, where an agent manages its own session.
	SelfHost string
	Router   *url.URL
	// API is where runtime-proxy sends the session API calls made on an agent's address.
	API *url.URL
	// CallAudience is for an agent's call to another agent, SessionAudience for its call to runtime-api.
	CallAudience    string
	SessionAudience string
	// CredentialProvider is the host and class of Substrate's credential provider, as in "k8s.io/default".
	CredentialProvider string

	ClaimTTL       time.Duration
	CreateTimeout  time.Duration
	SuspendTimeout time.Duration
	SleepInterval  time.Duration
}

type Substrate interface {
	GetActor(ctx context.Context, atespace, name string) (*ateapi.Actor, error)
	CreateActor(ctx context.Context, atespace, name, template string) (*ateapi.Actor, error)
	DeleteActor(ctx context.Context, atespace, name string) error
	SuspendActor(ctx context.Context, atespace, name string) (*ateapi.Actor, error)
	ResumeActor(ctx context.Context, atespace, name string) (*ateapi.Actor, error)
	SetEgressPolicy(ctx context.Context, atespace, name string, rules []*ateapi.EgressRule) error
}

type Store interface {
	AgentByHost(ctx context.Context, host string) (*store.Agent, error)
	AgentByScope(ctx context.Context, scope store.Scope) (*store.Agent, error)
	SessionsPage(ctx context.Context, agentUID string, limit int, after string) ([]*store.Session, error)
	SessionCounts(ctx context.Context, agentUID string) (map[string]store.SessionCounts, error)
	Revisions(ctx context.Context, agentUID string) ([]*store.Revision, error)
	Revision(ctx context.Context, agentUID, revision string) (*store.Revision, error)
	CreateSession(ctx context.Context, agentUID, creator, requestID, owner string,
		claim time.Duration) (*store.Session, bool, error)
	Session(ctx context.Context, id string) (*store.Session, error)
	Claim(ctx context.Context, id, owner string, claim time.Duration) (bool, error)
	ClaimIdle(ctx context.Context, id, owner string, claim time.Duration, before time.Time) (bool, error)
	Release(ctx context.Context, id, owner string) error
	SetReady(ctx context.Context, id, owner, actorUID string) error
	SetState(ctx context.Context, id string, state store.SessionState, message string) error
	Touch(ctx context.Context, id string) (bool, error)
	Refresh(ctx context.Context, ids []string) ([]string, error)
	Postpone(ctx context.Context, id string) error
	SetAwake(ctx context.Context, id string, awake bool) error
	MarkBusy(ctx context.Context, id string) (time.Time, error)
	IdleSessions(ctx context.Context, limit int) ([]*store.IdleSession, error)
	Ping(ctx context.Context) error
}

type PodCache interface {
	Synced() bool
}

type CallerAuth interface {
	Identify(ctx context.Context, token string) (*Pod, error)
}

type Runtime struct {
	cfg       Config
	store     Store
	substrate Substrate
	pods      PodCache
	callers   CallerAuth
	tokens    *TokenVerifier
	agents    agentCache
	activity  *activity
	proxy     *httputil.ReverseProxy
	upgrades  *httputil.ReverseProxy
	sessions  *httputil.ReverseProxy
	router    *http.Client
	// selfSuspends bounds the suspends that run after their request has ended.
	selfSuspends chan struct{}
	log          *slog.Logger
}

const maxSelfSuspends = 64

// noRedirects makes a client hand back a redirect instead of following it.
func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// New takes transport for HTTP/2 to Substrate's router and upgradeTransport for HTTP/1.1.
func New(cfg Config, st Store, ate Substrate, pods PodCache, callers CallerAuth, tokens *TokenVerifier,
	transport, upgradeTransport http.RoundTripper, logger *slog.Logger) *Runtime {
	g := &Runtime{
		cfg:          cfg,
		store:        st,
		substrate:    ate,
		pods:         pods,
		callers:      callers,
		tokens:       tokens,
		activity:     newActivity(),
		router:       &http.Client{Transport: transport, CheckRedirect: noRedirects},
		selfSuspends: make(chan struct{}, maxSelfSuspends),
		log:          logger,
	}
	g.agents.lookup = st.AgentByHost
	g.proxy = g.newProxy(transport)
	g.upgrades = g.newProxy(upgradeTransport)
	if cfg.API != nil {
		g.sessions = g.newSessionProxy()
	}
	return g
}

// caller is who a request comes from: a component's pod, or an actor.
type caller struct {
	namespace string
	pod       string
	component string
	actor     *Actor
}

func (c *caller) String() string {
	switch {
	case c.actor != nil:
		return "actor:" + c.actor.Atespace + "/" + c.actor.Name
	case c.component != "":
		return "component:" + c.component
	}
	return "pod:" + c.namespace + "/" + c.pod
}

type requesterKey struct{}

type userKey struct{}

// asUser marks a request of an OpenRiti user, who is shown who started a session.
func asUser(ctx context.Context, subject string) context.Context {
	return context.WithValue(asRequester(ctx, "user:"+subject), userKey{}, true)
}

func forUser(ctx context.Context) bool {
	is, _ := ctx.Value(userKey{}).(bool)
	return is
}

func asRequester(ctx context.Context, who string) context.Context {
	return context.WithValue(ctx, requesterKey{}, who)
}

func requester(ctx context.Context) string {
	who, _ := ctx.Value(requesterKey{}).(string)
	return who
}

// audit is the record of who changed a session and how it ended.
func (g *Runtime) audit(ctx context.Context, action string, session *store.Session, outcome ...any) {
	args := append([]any{"action", action, "session", session.ID, "namespace", session.Namespace,
		"by", requester(ctx)}, outcome...)
	g.log.Info("Session change", args...)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(status int) {
	s.status = status
	s.ResponseWriter.WriteHeader(status)
}

func (g *Runtime) audited(w http.ResponseWriter, r *http.Request, action string,
	session *store.Session) (http.ResponseWriter, func()) {
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	return rec, func() { g.audit(r.Context(), action, session, "status", rec.status) }
}

// retryAfter is the wait, in seconds, asked of a caller that is told to try again.
const retryAfter = "2"

type apiError struct {
	status  int
	code    apigen.ErrorCode
	message string
}

func (e *apiError) Error() string { return e.message }

var (
	errNotReady = &apiError{http.StatusServiceUnavailable, apigen.ErrorCodeUnavailable, "The runtime is not ready."}
	// errNoAgent also answers an agent of another project, so a caller cannot probe for agents.
	errNoAgent   = &apiError{http.StatusNotFound, apigen.ErrorCodeAgentNotFound, "No agent at this address for this caller."}
	errNoToken   = &apiError{http.StatusUnauthorized, apigen.ErrorCodeActorTokenRequired, "The " + ActorTokenHeader + " header holds no valid actor token."}
	errNoSession = &apiError{http.StatusNotFound, apigen.ErrorCodeSessionNotFound, "No such session for this agent."}
	errNoBearer  = &apiError{http.StatusUnauthorized, apigen.ErrorCodeUnauthorized,
		"Send a ServiceAccount token issued for the runtime as a Bearer token. An agent sends the " + ActorTokenHeader + " header instead."}
	errNotCreator = &apiError{http.StatusForbidden, apigen.ErrorCodeForbidden, "Only the caller that started the session can suspend or delete it."}
)

var errBadMethod = &apiError{http.StatusMethodNotAllowed, apigen.ErrorCodeMethodNotAllowed, "Method not allowed."}

func badMethod(r *http.Request) bool {
	return r.Method == http.MethodConnect || r.Method == http.MethodTrace || r.URL.Path == "*"
}

// identify takes an actor's token, which Substrate's egress gateway adds, or a component's ServiceAccount token.
func (g *Runtime) identify(r *http.Request, audience string) (*caller, error) {
	token := r.Header.Get(ActorTokenHeader)
	if token == "" {
		return g.component(r)
	}
	actor, err := g.tokens.Verify(r.Context(), token, audience)
	if err != nil {
		g.log.Info("Rejected an actor token", "error", err)
		return nil, errNoToken
	}
	return &caller{actor: actor}, nil
}

func (g *Runtime) component(r *http.Request) (*caller, error) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return nil, errNoBearer
	}
	pod, err := g.callers.Identify(r.Context(), token)
	var refused *apiError
	switch {
	case errors.As(err, &refused):
		return nil, refused
	case err != nil:
		g.log.Warn("Caller token could not be checked", "error", err)
		return nil, errNotReady
	}
	return &caller{namespace: pod.Namespace, pod: pod.Name, component: pod.component()}, nil
}

func hostOnly(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// agentFor answers an agent the caller may not reach as it answers no agent, so a caller cannot probe for agents.
func (g *Runtime) agentFor(r *http.Request, from *caller) (*store.Agent, error) {
	host, ok := serviceHost(r.Host, from.namespace, g.cfg.ClusterDomain)
	if !ok || (from.actor == nil && !strings.HasSuffix(host, "."+from.namespace)) {
		return nil, errNoAgent
	}
	agent, err := g.agents.get(r.Context(), host)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errNoAgent
	}
	if err != nil {
		g.log.Error("Agent lookup failed", "error", err)
		return nil, errNotReady
	}
	if !admits(agent, from) {
		return nil, errNoAgent
	}
	return agent, nil
}

// admits is the one rule for who reaches an agent: callers of its own project environment.
func admits(agent *store.Agent, from *caller) bool {
	if from.actor != nil {
		return from.actor.Atespace == agent.Atespace
	}
	return from.namespace == agent.Namespace
}

func (g *Runtime) fail(w http.ResponseWriter, r *http.Request, err error) {
	var api *apiError
	if !errors.As(err, &api) {
		if errors.Is(err, context.Canceled) {
			return
		}
		g.log.Error("Request failed", "error", err, "path", r.URL.Path)
		api = &apiError{http.StatusInternalServerError, apigen.ErrorCodeInternal, "The request could not be handled."}
	}
	if api.status == http.StatusServiceUnavailable || api.status == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", retryAfter)
	}
	var body apigen.Error
	body.Error.Code, body.Error.Message = api.code, api.message
	writeJSON(w, api.status, body)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// Ready reports whether the pod cache is full and the database answers.
func (g *Runtime) Ready(ctx context.Context) error {
	if !g.pods.Synced() {
		return errNotSynced
	}
	return g.store.Ping(ctx)
}
