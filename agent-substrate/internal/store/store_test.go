// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	atev1alpha1 "github.com/openriti-platform/ecosystem-modules/agent-substrate/api/v1alpha1"
)

// These tests are skipped unless RUNTIME_TEST_POSTGRES_DSN names a database they may write to.
func open(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("RUNTIME_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("RUNTIME_TEST_POSTGRES_DSN is not set")
	}
	s, err := Open(context.Background(), dsn)
	require.NoError(t, err)
	t.Cleanup(s.Close)
	return s
}

func seedAgent(t *testing.T, s *Store, idle time.Duration) Agent {
	t.Helper()
	ctx := context.Background()
	a := Agent{UID: uuid.NewString(), Namespace: "ns-" + uuid.NewString()[:8], Name: "notes", Atespace: "as-" + uuid.NewString()[:8]}
	a.Hosts = []string{"notes." + a.Namespace}
	require.NoError(t, s.UpsertAgent(ctx, a))
	_, err := s.EnsureRevision(ctx, Revision{AgentUID: a.UID, Revision: "r-1", ActorTemplate: "tpl-r-1",
		Spec: RevisionSpec{SleepTrigger: atev1alpha1.SleepTriggerIdle, IdleAfter: idle}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.DeleteAgent(context.Background(), a.UID) })
	return a
}

func TestAgentAndRevision(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	a := seedAgent(t, s, time.Minute)

	got, err := s.AgentByHost(ctx, a.Hosts[0])
	require.NoError(t, err)
	assert.Equal(t, a.UID, got.UID)
	_, err = s.AgentByHost(ctx, "nothing."+a.Namespace)
	assert.ErrorIs(t, err, ErrNotFound)

	_, _, err = s.CreateSession(ctx, a.UID, "component:web", "req-1", "replica-1", time.Minute)
	assert.ErrorIs(t, err, ErrNoRevision, "a revision that is still building starts no session")

	require.NoError(t, s.UpdateRevision(ctx, a.UID, "r-1", RevisionReady, "uid-1", "", 0))
	require.NoError(t, s.SetReadyRevision(ctx, a.UID, "r-1"))
	rev, err := s.Revision(ctx, a.UID, "r-1")
	require.NoError(t, err)
	assert.Equal(t, RevisionReady, rev.State)
	assert.Equal(t, time.Minute, rev.Spec.IdleAfter)

	// A host two agents claim leads to neither.
	other := seedAgent(t, s, time.Minute)
	other.Hosts = a.Hosts
	require.NoError(t, s.UpsertAgent(ctx, other))
	_, err = s.AgentByHost(ctx, a.Hosts[0])
	assert.ErrorIs(t, err, ErrNotFound)
}

func readyAgent(t *testing.T, s *Store, idle time.Duration) Agent {
	t.Helper()
	ctx := context.Background()
	a := seedAgent(t, s, idle)
	require.NoError(t, s.UpdateRevision(ctx, a.UID, "r-1", RevisionReady, "uid-1", "", 0))
	require.NoError(t, s.SetReadyRevision(ctx, a.UID, "r-1"))
	return a
}

func TestCreateSessionIsIdempotent(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	a := readyAgent(t, s, time.Minute)

	const callers = 8
	ids := make([]string, callers)
	created := make([]bool, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			session, ok, err := s.CreateSession(ctx, a.UID, "component:web", "req-1", "replica-1", time.Minute)
			if assert.NoError(t, err) {
				ids[i], created[i] = session.ID, ok
			}
		}()
	}
	wg.Wait()
	made := 0
	for i := range callers {
		assert.Equal(t, ids[0], ids[i], "every caller gets the same session")
		if created[i] {
			made++
		}
	}
	assert.Equal(t, 1, made, "exactly one caller made it")

	session, err := s.Session(ctx, ids[0])
	require.NoError(t, err)
	assert.Equal(t, SessionCreating, session.State)
	assert.True(t, session.Claimed)
	assert.Equal(t, a.Atespace, session.Atespace)

	assert.ErrorIs(t, s.SetReady(ctx, session.ID, "someone-else", "actor-uid"), ErrClaimLost)
	session, _ = s.Session(ctx, session.ID)
	assert.Equal(t, SessionCreating, session.State, "only the claim's holder can finish the create")
	require.NoError(t, s.SetReady(ctx, session.ID, "replica-1", "actor-uid"))
	session, _ = s.Session(ctx, session.ID)
	assert.Equal(t, SessionReady, session.State)
	assert.False(t, session.Claimed)

	other, isNew, err := s.CreateSession(ctx, a.UID, "component:cart", "req-1", "replica-1", time.Minute)
	require.NoError(t, err)
	assert.True(t, isNew, "a request ID belongs to its creator")
	assert.NotEqual(t, session.ID, other.ID)

	_, err = s.Session(ctx, "not-a-uuid")
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestRequestIDIsFreeOnceItsSessionEnds(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	a := readyAgent(t, s, time.Minute)

	for _, ended := range []SessionState{SessionFailed, SessionLost, SessionDeleting, SessionDeleted} {
		first, _, err := s.CreateSession(ctx, a.UID, "component:web", "user-42", "op", time.Minute)
		require.NoError(t, err)
		require.NoError(t, s.SetReady(ctx, first.ID, "op", "actor-uid"))
		again, isNew, err := s.CreateSession(ctx, a.UID, "component:web", "user-42", "op", time.Minute)
		require.NoError(t, err)
		assert.False(t, isNew, "a Ready session keeps its request ID")
		assert.Equal(t, first.ID, again.ID)

		require.NoError(t, s.SetState(ctx, first.ID, ended, ""))
		next, isNew, err := s.CreateSession(ctx, a.UID, "component:web", "user-42", "op", time.Minute)
		require.NoError(t, err)
		assert.True(t, isNew, "a %s session no longer holds its request ID", ended)
		assert.NotEqual(t, first.ID, next.ID)
		assert.Equal(t, SessionCreating, next.State)

		old, err := s.Session(ctx, first.ID)
		require.NoError(t, err)
		assert.Equal(t, ended, old.State, "the ended session keeps its record")
		require.NoError(t, s.SetState(ctx, next.ID, SessionDeleted, ""))
	}
}

func TestNoSessionOnADeletingAgent(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	a := readyAgent(t, s, time.Minute)
	require.NoError(t, s.MarkRevisionsDeleting(ctx, a.UID))
	_, _, err := s.CreateSession(ctx, a.UID, "component:web", "req-1", "replica-1", time.Minute)
	assert.True(t, errors.Is(err, ErrNoRevision))
}

func TestClaimsAndIdle(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	a := readyAgent(t, s, time.Second)
	session, _, err := s.CreateSession(ctx, a.UID, "component:web", "req-1", "replica-1", time.Minute)
	require.NoError(t, err)
	require.NoError(t, s.SetReady(ctx, session.ID, "replica-1", "actor-uid"))
	id := session.ID

	ok, err := s.Touch(ctx, id)
	require.NoError(t, err)
	assert.True(t, ok)

	idle, err := s.IdleSessions(ctx, 10)
	require.NoError(t, err)
	assert.NotContains(t, sessionIDs(idle), id, "a session just used is not idle")

	time.Sleep(1500 * time.Millisecond)
	idle, err = s.IdleSessions(ctx, 1000)
	require.NoError(t, err)
	require.Contains(t, sessionIDs(idle), id)
	var mine *IdleSession
	for _, i := range idle {
		if i.ID == id {
			mine = i
		}
	}

	// Activity after the sleeper looked wins over the suspend.
	recorded, err := s.Refresh(ctx, []string{id, uuid.NewString()})
	require.NoError(t, err)
	assert.Equal(t, []string{id}, recorded, "only sessions that are usable are recorded")
	ok, err = s.ClaimIdle(ctx, id, "replica-2", time.Minute, mine.LastActivity)
	require.NoError(t, err)
	assert.False(t, ok)

	current, _ := s.Session(ctx, id)
	ok, err = s.ClaimIdle(ctx, id, "replica-2", time.Minute, current.LastActivity)
	require.NoError(t, err)
	assert.True(t, ok)

	ok, _ = s.Claim(ctx, id, "replica-3", time.Minute)
	assert.False(t, ok, "one operation at a time")
	recorded, err = s.Refresh(ctx, []string{id})
	require.NoError(t, err)
	assert.Empty(t, recorded, "a session another operation holds is not recorded as active")
	ok, _ = s.Touch(ctx, id)
	assert.False(t, ok, "a call waits while the session is being suspended")

	require.NoError(t, s.Release(ctx, id, "replica-3"))
	ok, _ = s.Touch(ctx, id)
	assert.False(t, ok, "only the holder releases a claim")
	require.NoError(t, s.SetAwake(ctx, id, false))
	require.NoError(t, s.Release(ctx, id, "replica-2"))
	ok, _ = s.Touch(ctx, id)
	assert.True(t, ok)

	// A claim lapses by itself.
	ok, _ = s.Claim(ctx, id, "replica-3", time.Second)
	assert.True(t, ok)
	time.Sleep(1200 * time.Millisecond)
	ok, _ = s.Claim(ctx, id, "replica-4", time.Minute)
	assert.True(t, ok)

	_, err = s.Session(ctx, strings.ToUpper(id))
	assert.ErrorIs(t, err, ErrNotFound, "only the form the store writes is a session ID")

	require.NoError(t, s.SetState(ctx, id, SessionDeleted, "gone"))
	require.NoError(t, s.SetState(ctx, id, SessionLost, "late"))
	gone, _ := s.Session(ctx, id)
	assert.Equal(t, SessionDeleted, gone.State, "a deleted session stays deleted")
	sessions, err := s.Sessions(ctx, a.UID)
	require.NoError(t, err)
	assert.Empty(t, sessions)
}

func sessionIDs(idle []*IdleSession) []string {
	ids := make([]string, 0, len(idle))
	for _, i := range idle {
		ids = append(ids, i.ID)
	}
	return ids
}

func TestSessionsPageAndAgentByScope(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	a := readyAgent(t, s, time.Minute)
	other := readyAgent(t, s, time.Minute)

	var ids []string
	for i := range 5 {
		session, _, err := s.CreateSession(ctx, a.UID, "component:web", "req-"+strings.Repeat("x", i+1), "op", time.Minute)
		require.NoError(t, err)
		ids = append(ids, session.ID)
		time.Sleep(5 * time.Millisecond)
	}
	foreign, _, err := s.CreateSession(ctx, other.UID, "component:web", "req-1", "op", time.Minute)
	require.NoError(t, err)

	first, err := s.SessionsPage(ctx, a.UID, 2, "")
	require.NoError(t, err)
	require.Len(t, first, 2)
	assert.Equal(t, []string{ids[4], ids[3]}, []string{first[0].ID, first[1].ID}, "newest first")
	second, err := s.SessionsPage(ctx, a.UID, 10, first[1].ID)
	require.NoError(t, err)
	require.Len(t, second, 3)
	assert.Equal(t, ids[2], second[0].ID, "the next page starts after the cursor")
	assert.Equal(t, ids[0], second[2].ID)

	_, err = s.SessionsPage(ctx, a.UID, 10, foreign.ID)
	assert.ErrorIs(t, err, ErrNotFound, "another agent's session is not a cursor")
	_, err = s.SessionsPage(ctx, a.UID, 10, uuid.NewString())
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = s.SessionsPage(ctx, a.UID, 10, "not-a-uuid")
	assert.ErrorIs(t, err, ErrNotFound)

	require.NoError(t, s.SetReady(ctx, ids[0], "op", "actor-0"))
	require.NoError(t, s.SetReady(ctx, ids[1], "op", "actor-1"))
	require.NoError(t, s.SetAwake(ctx, ids[1], true))
	require.NoError(t, s.SetState(ctx, ids[2], SessionFailed, "the sandbox could not be set up"))
	counts, err := s.SessionCounts(ctx, a.UID)
	require.NoError(t, err)
	assert.Equal(t, map[string]SessionCounts{"r-1": {Total: 5, Awake: 1, Suspended: 1, Failed: 1}}, counts,
		"sessions still being created are in the total only")

	require.NoError(t, s.SetState(ctx, ids[4], SessionDeleted, "gone"))
	page, err := s.SessionsPage(ctx, a.UID, 10, "")
	require.NoError(t, err)
	assert.Len(t, page, 4, "deleted sessions are not listed")

	scope := Scope{Namespace: "acme", Project: "shop", Component: "notes-" + a.UID, Environment: "dev"}
	a.Scope = scope
	require.NoError(t, s.UpsertAgent(ctx, a))
	got, err := s.AgentByScope(ctx, scope)
	require.NoError(t, err)
	assert.Equal(t, a.UID, got.UID)
	_, err = s.AgentByScope(ctx, Scope{Namespace: "acme", Project: "shop", Component: "nothing", Environment: "dev"})
	assert.ErrorIs(t, err, ErrNotFound)
	twin := Agent{UID: uuid.NewString(), Namespace: a.Namespace, Name: a.Name, Atespace: a.Atespace, Scope: scope}
	require.NoError(t, s.UpsertAgent(ctx, twin))
	t.Cleanup(func() { _ = s.DeleteAgent(context.Background(), twin.UID) })
	_, err = s.AgentByScope(ctx, scope)
	assert.ErrorIs(t, err, ErrNotFound, "a scope two agents hold leads to neither")
}
