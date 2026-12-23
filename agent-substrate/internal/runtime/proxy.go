// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"time"

	apigen "github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/api/gen"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/store"
)

const (
	// claimWait is how long a call waits for an operation on its session to finish.
	claimWait     = 30 * time.Second
	claimPollStep = 500 * time.Millisecond
)

type targetKey struct{}

// ProxyHandler is runtime-proxy: every call to an agent's address arrives here.
func (g *Runtime) ProxyHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if badMethod(r) {
			g.fail(w, r, errBadMethod)
			return
		}
		// The session API shares the agent's address, and runtime-api checks its callers itself.
		if strings.HasPrefix(r.URL.Path, apiPrefix) {
			g.sessions.ServeHTTP(w, r)
			return
		}
		from, err := g.identify(r, g.cfg.CallAudience)
		if err != nil {
			g.fail(w, r, err)
			return
		}
		r = r.WithContext(asRequester(r.Context(), from.String()))
		agent, err := g.agentFor(r, from)
		if err != nil {
			g.fail(w, r, err)
			return
		}
		g.forward(w, r, agent, from)
	})
}

func (g *Runtime) newSessionProxy() *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport: &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConnsPerHost: 64,
			IdleConnTimeout:     90 * time.Second,
		},
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(g.cfg.API)
			pr.Out.URL.Path, pr.Out.URL.RawPath = pr.In.URL.Path, pr.In.URL.RawPath
			pr.Out.Host = pr.In.Host
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			g.log.Warn("Call to runtime-api failed", "error", err)
			g.fail(w, r, errNotReady)
		},
	}
}

// Substrate's router wakes the actor if it is suspended.
func (g *Runtime) forward(w http.ResponseWriter, r *http.Request, agent *store.Agent, from *caller) {
	id := r.Header.Get(SessionHeader)
	if id == "" {
		g.fail(w, r, &apiError{http.StatusBadRequest, apigen.ErrorCodeSessionRequired,
			"Send the " + SessionHeader + " header. Create a session with POST " + apiPrefix + "sessions."})
		return
	}
	if !store.ValidSessionID(id) {
		g.fail(w, r, errNoSession)
		return
	}
	entry, err := g.admit(r.Context(), id, agent, from)
	if err != nil {
		g.fail(w, r, err)
		return
	}
	defer g.activity.end(entry)

	r = r.WithContext(context.WithValue(r.Context(), targetKey{}, agent.Atespace+"/"+id))
	if r.Header.Get("Upgrade") != "" {
		g.upgrades.ServeHTTP(w, r)
		return
	}
	g.proxy.ServeHTTP(w, r)
}

// admit checks that the session is the agent's and usable, and counts the call as activity.
// An agent uses only the sessions it started.
func (g *Runtime) admit(ctx context.Context, id string, agent *store.Agent, from *caller) (*sessionActivity, error) {
	creator := ""
	if from.actor != nil {
		creator = from.String()
	}
	if entry, known := g.activity.begin(id, agent.UID, creator); known {
		if entry == nil {
			return nil, errNoSession
		}
		return entry, nil
	}

	deadline := time.Now().Add(claimWait)
	for {
		session, err := g.store.Session(ctx, id)
		if errors.Is(err, store.ErrNotFound) ||
			(err == nil && (session.AgentUID != agent.UID || session.State == store.SessionDeleted ||
				(creator != "" && session.Creator != creator))) {
			return nil, errNoSession
		}
		if err != nil {
			g.log.Error("Session lookup failed", "error", err)
			return nil, errNotReady
		}
		if session.State != store.SessionReady {
			return nil, notReady(session)
		}
		ok, err := g.store.Touch(ctx, id)
		if err != nil {
			g.log.Error("Session activity could not be recorded", "error", err)
			return nil, errNotReady
		}
		if ok {
			return g.activity.admit(id, session.AgentUID, session.Creator), nil
		}
		if time.Now().After(deadline) {
			return nil, errBusy
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(claimPollStep):
		}
	}
}

func (g *Runtime) newProxy(transport http.RoundTripper) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(g.cfg.Router)
			pr.Out.URL.Path, pr.Out.URL.RawPath = pr.In.URL.Path, pr.In.URL.RawPath
			pr.Out.Host = pr.In.Host
			// The proxy alone names the actor, and the caller's token is not the agent's to read.
			pr.Out.Header.Del(ActorTokenHeader)
			pr.Out.Header.Del("Authorization")
			target, _ := pr.In.Context().Value(targetKey{}).(string)
			pr.Out.Header.Set(targetHeader, target)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			g.log.Warn("Call to an actor failed", "error", err)
			g.fail(w, r, &apiError{http.StatusBadGateway, apigen.ErrorCodeUpstreamError, "The agent could not be reached."})
		},
	}
}
