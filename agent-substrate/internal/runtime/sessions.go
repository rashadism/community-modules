// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"

	apigen "github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/api/gen"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/store"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/substrate"
)

const maxRequestBytes = 4 << 10

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

func describe(ctx context.Context, s *store.Session, actor *ateapi.Actor) apigen.Session {
	id, _ := uuid.Parse(s.ID)
	out := apigen.Session{Id: id, State: apigen.SessionState(s.State), Revision: s.Revision,
		CreatedAt: s.CreatedAt, LastActivity: s.LastActivity}
	if s.Message != "" {
		out.Message = &s.Message
	}
	// A creator can be another session's id, which is all a caller in the project needs to use that session.
	if forUser(ctx) {
		out.Creator = creatorOf(s.Creator)
	}
	if actor != nil {
		state := actorState(actor)
		out.Actor = &state
	}
	return out
}

func creatorOf(creator string) *apigen.SessionCreator {
	kind, id, _ := strings.Cut(creator, ":")
	switch kind {
	case "component":
		return &apigen.SessionCreator{Kind: apigen.SessionCreatorKindComponent, Id: id}
	case "actor":
		if _, session, ok := strings.Cut(id, "/"); ok {
			return &apigen.SessionCreator{Kind: apigen.SessionCreatorKindSession, Id: session}
		}
	case "pod":
		return &apigen.SessionCreator{Kind: apigen.SessionCreatorKindPod, Id: id}
	}
	return nil
}

func actorState(actor *ateapi.Actor) string {
	name := actor.GetStatus().GetState().String()
	name = strings.TrimPrefix(name, "ACTOR_STATE_")
	return strings.ToUpper(name[:1]) + strings.ToLower(name[1:])
}

// APIHandler is runtime-api for components and agents: the session API on an agent's address, and an agent's
// calls about its own session on runtime-api's own address.
func (g *Runtime) APIHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if badMethod(r) {
			g.fail(w, r, errBadMethod)
			return
		}
		if hostOnly(r.Host) == g.cfg.SelfHost {
			from, err := g.identify(r, g.cfg.SessionAudience)
			if err == nil && from.actor == nil {
				err = errNoAgent
			}
			if err != nil {
				g.fail(w, r, err)
				return
			}
			g.serveSelf(w, r.WithContext(asRequester(r.Context(), from.String())), from)
			return
		}
		rest, ok := strings.CutPrefix(r.URL.Path, apiPrefix)
		if !ok {
			g.fail(w, r, errNoEndpoint)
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
		g.serveAPI(w, r, agent, from, rest)
	})
}

var errNoEndpoint = &apiError{http.StatusNotFound, apigen.ErrorCodeNotFound, "No such endpoint."}

func (g *Runtime) serveAPI(w http.ResponseWriter, r *http.Request, agent *store.Agent, from *caller, rest string) {
	parts := strings.Split(strings.TrimSuffix(rest, "/"), "/")
	if parts[0] != "sessions" || len(parts) > 3 {
		g.fail(w, r, errNoEndpoint)
		return
	}
	if len(parts) == 1 {
		if r.Method != http.MethodPost {
			g.methodNotAllowed(w, r, http.MethodPost)
			return
		}
		g.createSession(w, r, agent, from)
		return
	}

	session, err := g.store.Session(r.Context(), parts[1])
	if errors.Is(err, store.ErrNotFound) || (err == nil && (session.AgentUID != agent.UID || session.State == store.SessionDeleted)) {
		g.fail(w, r, errNoSession)
		return
	}
	if err != nil {
		g.fail(w, r, err)
		return
	}
	// An agent manages the sessions it started and no others.
	if from.actor != nil && session.Creator != from.String() {
		g.fail(w, r, errNoSession)
		return
	}
	action := ""
	if len(parts) == 3 {
		action = parts[2]
	}
	change := ""
	switch {
	case action == "" && r.Method == http.MethodDelete:
		change = "delete"
	case (action == "suspend" || action == "wake") && r.Method == http.MethodPost:
		change = action
	}
	if change != "" {
		var done func()
		w, done = g.audited(w, r, change, session)
		defer done()
	}
	if (change == "delete" || change == "suspend") && session.Creator != from.String() {
		g.fail(w, r, errNotCreator)
		return
	}
	switch {
	case action == "" && r.Method == http.MethodGet:
		g.getSession(w, r, session)
	case action == "" && r.Method == http.MethodDelete:
		g.deleteSession(w, r, session)
	case action == "":
		g.methodNotAllowed(w, r, http.MethodGet, http.MethodDelete)
	case (action == "suspend" || action == "wake") && r.Method != http.MethodPost:
		g.methodNotAllowed(w, r, http.MethodPost)
	case action == "suspend":
		g.suspendSession(w, r, session)
	case action == "wake":
		g.wakeSession(w, r, session)
	default:
		g.fail(w, r, errNoEndpoint)
	}
}

func (g *Runtime) methodNotAllowed(w http.ResponseWriter, r *http.Request, allowed ...string) {
	w.Header().Set("Allow", strings.Join(allowed, ", "))
	g.fail(w, r, &apiError{http.StatusMethodNotAllowed, apigen.ErrorCodeMethodNotAllowed, "Method not allowed."})
}

func (g *Runtime) createSession(w http.ResponseWriter, r *http.Request, agent *store.Agent, from *caller) {
	var req apigen.CreateSessionRequest
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err == nil {
		err = json.Unmarshal(body, &req)
	}
	if err != nil || !requestIDPattern.MatchString(req.RequestId) {
		g.fail(w, r, &apiError{http.StatusBadRequest, apigen.ErrorCodeInvalidRequest,
			"Send a JSON body with a requestId of 1 to 128 letters, digits, '.', '_', ':' or '-'."})
		return
	}

	owner := g.claimOwner()
	session, created, err := g.store.CreateSession(r.Context(), agent.UID, from.String(), req.RequestId,
		owner, g.cfg.ClaimTTL)
	if errors.Is(err, store.ErrNoRevision) {
		g.fail(w, r, &apiError{http.StatusServiceUnavailable, apigen.ErrorCodeAgentNotReady, "The agent has no revision ready for sessions."})
		return
	}
	if err != nil {
		g.fail(w, r, err)
		return
	}
	if !created {
		// A create left half done by a replica that died is finished here.
		if session.State != store.SessionCreating || session.Claimed {
			writeJSON(w, http.StatusOK, describe(r.Context(), session, nil))
			return
		}
		ok, err := g.store.Claim(r.Context(), session.ID, owner, g.cfg.ClaimTTL)
		if err != nil {
			g.fail(w, r, err)
			return
		}
		if !ok {
			writeJSON(w, http.StatusOK, describe(r.Context(), session, nil))
			return
		}
	}

	// The caller going away must not leave an actor without its egress policy.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), g.cfg.CreateTimeout)
	defer cancel()
	if err := g.provision(ctx, agent, session, owner); err != nil {
		g.log.Error("Session could not be created", "session", session.ID, "agent", agent.Name, "error", err)
		g.audit(r.Context(), "create", session, "status", http.StatusBadGateway)
		// The create may have run out of time, so the cleanup gets time of its own.
		cleanup, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), g.cfg.CreateTimeout)
		defer cancelCleanup()
		if err := g.substrate.DeleteActor(cleanup, session.Atespace, session.ID); err != nil {
			g.log.Error("Actor of a failed session could not be deleted", "session", session.ID, "error", err)
		}
		if err := g.store.SetState(cleanup, session.ID, store.SessionFailed, "The session's actor could not be set up."); err != nil {
			g.log.Error("Session state could not be saved", "session", session.ID, "error", err)
		}
		if err := g.store.Release(cleanup, session.ID, owner); err != nil {
			g.log.Error("Session claim could not be released", "session", session.ID, "error", err)
		}
		g.fail(w, r, &apiError{http.StatusBadGateway, apigen.ErrorCodeSessionFailed, "The session could not be created."})
		return
	}
	session.State = store.SessionReady
	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	g.audit(r.Context(), "create", session, "status", status)
	writeJSON(w, status, describe(r.Context(), session, nil))
}

// The session is marked usable only after its egress policy is written.
func (g *Runtime) provision(ctx context.Context, agent *store.Agent, session *store.Session, owner string) error {
	revision, err := g.store.Revision(ctx, session.AgentUID, session.Revision)
	if err != nil {
		return err
	}
	actor, err := g.substrate.CreateActor(ctx, session.Atespace, session.ID, revision.ActorTemplate)
	if substrate.IsAlreadyExists(err) {
		actor, err = g.substrate.GetActor(ctx, session.Atespace, session.ID)
		if err == nil && (actor.GetActorTemplate().GetName() != revision.ActorTemplate ||
			actor.GetStatus().GetState() == ateapi.ActorState_ACTOR_STATE_DELETING) {
			err = errors.New("an actor with the session's name exists and is not the session's")
		}
	}
	if err != nil {
		return err
	}
	if err := g.substrate.SetEgressPolicy(ctx, session.Atespace, session.ID, g.egressRules(agent, revision.Spec)); err != nil {
		return err
	}
	return g.store.SetReady(ctx, session.ID, owner, actor.GetMetadata().GetUid())
}

func (g *Runtime) getSession(w http.ResponseWriter, r *http.Request, session *store.Session) {
	var actor *ateapi.Actor
	if session.State == store.SessionReady {
		var err error
		actor, err = g.substrate.GetActor(r.Context(), session.Atespace, session.ID)
		if substrate.IsNotFound(err) {
			g.lost(r.Context(), session)
		} else if err != nil {
			g.fail(w, r, actorError(err))
			return
		}
	}
	writeJSON(w, http.StatusOK, describe(r.Context(), session, actor))
}

// lost records that a session's actor is gone. It is never made again.
func (g *Runtime) lost(ctx context.Context, session *store.Session) {
	session.State, session.Message = store.SessionLost, "The session's actor no longer exists."
	if err := g.store.SetState(ctx, session.ID, session.State, session.Message); err != nil {
		g.log.Error("Session state could not be saved", "session", session.ID, "error", err)
	}
	g.activity.forget(session.ID)
}

// claimOwner is new per operation, so one that overruns cannot release its successor's claim.
func (g *Runtime) claimOwner() string {
	return g.cfg.ReplicaID + "/" + uuid.NewString()[:8]
}

var errBusy = &apiError{http.StatusConflict, apigen.ErrorCodeSessionBusy, "Another operation is in progress on the session. Try again."}

var (
	errNoRoom    = &apiError{http.StatusServiceUnavailable, apigen.ErrorCodeUnavailable, "No worker has room for the session right now. Try again."}
	errSubstrate = &apiError{http.StatusServiceUnavailable, apigen.ErrorCodeUnavailable, "Agent Substrate did not answer. Try again."}
	errNoWake    = &apiError{http.StatusConflict, apigen.ErrorCodeSessionFailed,
		"The session's sandbox crashed or is larger than every worker, so it cannot be woken."}
)

// actorError names the Substrate failures a caller can act on. The rest stay internal errors.
func actorError(err error) error {
	switch {
	case substrate.IsContended(err):
		return errBusy
	case substrate.IsNoRoom(err):
		return errNoRoom
	case substrate.IsUnavailable(err):
		return errSubstrate
	}
	return err
}

func notReady(session *store.Session) *apiError {
	return &apiError{http.StatusConflict, apigen.ErrorCodeSessionNotReady, "The session is " + string(session.State) + "."}
}

func (g *Runtime) suspendSession(w http.ResponseWriter, r *http.Request, session *store.Session) {
	if session.State != store.SessionReady {
		g.fail(w, r, notReady(session))
		return
	}
	actor, err := g.suspend(context.WithoutCancel(r.Context()), session.ID, session.Atespace, nil)
	if err != nil {
		g.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, describe(r.Context(), session, actor))
}

// With idleSince set, suspend goes ahead only if the session saw no activity since then.
func (g *Runtime) suspend(ctx context.Context, id, atespace string, idleSince *time.Time) (*ateapi.Actor, error) {
	var (
		ok    bool
		err   error
		owner = g.claimOwner()
	)
	if idleSince != nil {
		ok, err = g.store.ClaimIdle(ctx, id, owner, g.cfg.ClaimTTL, *idleSince)
	} else {
		ok, err = g.store.Claim(ctx, id, owner, g.cfg.ClaimTTL)
	}
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errBusy
	}
	defer func() {
		if err := g.store.Release(context.WithoutCancel(ctx), id, owner); err != nil {
			g.log.Error("Session claim could not be released", "session", id, "error", err)
		}
	}()
	// From here a call on this replica finds the claim and waits.
	g.activity.forget(id)

	suspendCtx, cancel := context.WithTimeout(ctx, g.cfg.SuspendTimeout)
	defer cancel()
	actor, err := g.substrate.SuspendActor(suspendCtx, atespace, id)
	if substrate.IsNotFound(err) {
		gone := &store.Session{ID: id}
		g.lost(ctx, gone)
		return nil, notReady(gone)
	}
	if err != nil {
		return nil, actorError(err)
	}
	g.activity.forget(id)
	return actor, g.store.SetAwake(ctx, id, false)
}

func (g *Runtime) wakeSession(w http.ResponseWriter, r *http.Request, session *store.Session) {
	if session.State != store.SessionReady {
		g.fail(w, r, notReady(session))
		return
	}
	ctx := context.WithoutCancel(r.Context())
	owner := g.claimOwner()
	ok, err := g.store.Claim(ctx, session.ID, owner, g.cfg.ClaimTTL)
	if err != nil {
		g.fail(w, r, err)
		return
	}
	if !ok {
		g.fail(w, r, errBusy)
		return
	}
	defer func() {
		if err := g.store.Release(ctx, session.ID, owner); err != nil {
			g.log.Error("Session claim could not be released", "session", session.ID, "error", err)
		}
	}()
	resumeCtx, cancel := context.WithTimeout(ctx, g.cfg.SuspendTimeout)
	defer cancel()
	actor, err := g.substrate.ResumeActor(resumeCtx, session.Atespace, session.ID)
	if substrate.IsNotFound(err) {
		g.lost(ctx, session)
		g.fail(w, r, notReady(session))
		return
	}
	if err != nil {
		g.log.Warn("Session could not be woken", "session", session.ID, "error", err)
		if substrate.IsRefused(err) {
			err = errNoWake
		}
		g.fail(w, r, actorError(err))
		return
	}
	if err := g.store.SetAwake(ctx, session.ID, true); err != nil {
		g.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, describe(r.Context(), session, actor))
}

func (g *Runtime) deleteSession(w http.ResponseWriter, r *http.Request, session *store.Session) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), g.cfg.CreateTimeout)
	defer cancel()
	// A delete that overtook a create would leave the create's actor behind, so it waits its turn.
	owner := g.claimOwner()
	ok, err := g.store.Claim(ctx, session.ID, owner, g.cfg.ClaimTTL)
	if err != nil {
		g.fail(w, r, err)
		return
	}
	if !ok {
		g.fail(w, r, errBusy)
		return
	}
	defer func() {
		if err := g.store.Release(context.WithoutCancel(ctx), session.ID, owner); err != nil {
			g.log.Error("Session claim could not be released", "session", session.ID, "error", err)
		}
	}()
	if err := g.store.SetState(ctx, session.ID, store.SessionDeleting, ""); err != nil {
		g.fail(w, r, err)
		return
	}
	g.activity.forget(session.ID)
	if err := g.substrate.DeleteActor(ctx, session.Atespace, session.ID); err != nil {
		g.fail(w, r, actorError(err))
		return
	}
	if err := g.store.SetState(ctx, session.ID, store.SessionDeleted, "Deleted on request."); err != nil {
		g.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// serveSelf answers an agent's calls about its own session, made to runtime-api's own address.
func (g *Runtime) serveSelf(w http.ResponseWriter, r *http.Request, from *caller) {
	if r.URL.Path != apiPrefix+"session/suspend" {
		g.fail(w, r, errNoEndpoint)
		return
	}
	if r.Method != http.MethodPost {
		g.methodNotAllowed(w, r, http.MethodPost)
		return
	}
	session, err := g.store.Session(r.Context(), from.actor.Name)
	if errors.Is(err, store.ErrNotFound) ||
		(err == nil && (session.Atespace != from.actor.Atespace || session.ActorUID != from.actor.UID)) {
		g.fail(w, r, errNoSession)
		return
	}
	if err != nil {
		g.fail(w, r, err)
		return
	}
	if session.State != store.SessionReady {
		g.fail(w, r, notReady(session))
		return
	}
	select {
	case g.selfSuspends <- struct{}{}:
	default:
		g.fail(w, r, &apiError{http.StatusTooManyRequests, apigen.ErrorCodeTooManyRequests, "Too many suspends are in progress. Try again."})
		return
	}
	// The answer has to leave before the actor is frozen.
	writeJSON(w, http.StatusAccepted, describe(r.Context(), session, nil))
	go func() {
		defer func() { <-g.selfSuspends }()
		ctx := asRequester(context.Background(), from.String())
		if _, err := g.suspend(ctx, session.ID, session.Atespace, nil); err != nil {
			if !errors.Is(err, errBusy) {
				g.log.Error("Session could not suspend itself", "session", session.ID, "error", err)
			}
			return
		}
		g.audit(ctx, "suspend", session)
	}()
}
