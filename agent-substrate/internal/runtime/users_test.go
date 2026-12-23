// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	apigen "github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/api/gen"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/store"
)

const (
	userBase = "/api/v1alpha1"
	notesQ   = "?namespace=acme&project=shop&component=notes&environment=dev"
	vaultQ   = "?namespace=acme&project=bank&component=vault&environment=dev"
)

var testActions = UserActions{View: "substrate.session:view", Update: "substrate.session:update", Delete: "substrate.session:delete"}

// fakeAuthz allows what its map holds, keyed by token, action and component.
type fakeAuthz struct {
	allowed map[string]bool
	asked   []store.Scope
}

func (f *fakeAuthz) Allowed(_ context.Context, token, action string, scope store.Scope) (bool, error) {
	f.asked = append(f.asked, scope)
	switch token {
	case "expired":
		return false, ErrUnauthenticated
	case "api-is-down":
		return false, errors.New("connection refused")
	}
	return f.allowed[token+" "+action+" "+scope.Component], nil
}

func userHarness(t *testing.T) (*harness, http.Handler, *fakeAuthz) {
	t.Helper()
	h := newHarness(t)
	authz := &fakeAuthz{allowed: map[string]bool{
		"operator substrate.session:view notes":   true,
		"operator substrate.session:update notes": true,
		"operator substrate.session:delete notes": true,
		"viewer substrate.session:view notes":     true,
	}}
	return h, h.gw.UserHandler(authz, testActions), authz
}

func user(handler http.Handler, method, path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestUserAPIAsksOpenRitiForEveryCall(t *testing.T) {
	h, handler, authz := userHarness(t)
	id := h.createSession(t, "user-1")
	list := userBase + "/sessions" + notesQ
	one := userBase + "/sessions/" + id

	assert.Equal(t, http.StatusUnauthorized, user(handler, http.MethodGet, list, "").Code)
	assert.Equal(t, http.StatusUnauthorized, user(handler, http.MethodGet, list, "expired").Code)
	assert.Equal(t, http.StatusServiceUnavailable, user(handler, http.MethodGet, list, "api-is-down").Code,
		"the OpenRiti API being down refuses, it does not admit")
	assert.Equal(t, http.StatusForbidden, user(handler, http.MethodGet, list, "stranger").Code)
	assert.Equal(t, http.StatusBadRequest, user(handler, http.MethodGet, userBase+"/sessions?namespace=acme", "operator").Code)

	assert.Equal(t, http.StatusOK, user(handler, http.MethodGet, list, "viewer").Code)
	assert.Equal(t, http.StatusForbidden, user(handler, http.MethodPost, one+"/suspend"+notesQ, "viewer").Code)
	assert.Equal(t, http.StatusForbidden, user(handler, http.MethodDelete, one+notesQ, "viewer").Code)
	assert.Contains(t, h.substrate.actors, projectNS+"-aaaa/"+id)

	assert.Equal(t, http.StatusForbidden, user(handler, http.MethodGet, userBase+"/sessions"+vaultQ, "operator").Code,
		"a role on one component says nothing about another")
	assert.Equal(t, store.Scope{Namespace: "acme", Project: "bank", Component: "vault", Environment: "dev"},
		authz.asked[len(authz.asked)-1])
}

func TestUserSessions(t *testing.T) {
	h, handler, authz := userHarness(t)
	authz.allowed["operator substrate.session:view vault"] = true
	id := h.createSession(t, "user-1")
	list := userBase + "/sessions" + notesQ

	rec := user(handler, http.MethodGet, list, "operator")
	require.Equal(t, http.StatusOK, rec.Code)
	var got sessionList
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Len(t, got.Items, 1)
	assert.Equal(t, id, got.Items[0].Id.String())
	assert.Equal(t, "Suspended", *got.Items[0].Actor)
	assert.Equal(t, "r-1", got.Items[0].Revision)

	one := userBase + "/sessions/" + id
	assert.Equal(t, http.StatusOK, user(handler, http.MethodGet, one+notesQ, "operator").Code)
	assert.Equal(t, http.StatusOK, user(handler, http.MethodPost, one+"/suspend"+notesQ, "operator").Code)
	assert.Equal(t, http.StatusOK, user(handler, http.MethodPost, one+"/wake"+notesQ, "operator").Code)

	assert.Equal(t, http.StatusNotFound, user(handler, http.MethodGet, one+vaultQ, "operator").Code,
		"a session is reached only through its own component")
	assert.Equal(t, http.StatusBadRequest, user(handler, http.MethodGet, list+"&limit=0", "operator").Code)

	t.Run("a session whose actor is gone is listed as lost", func(t *testing.T) {
		delete(h.substrate.actors, projectNS+"-aaaa/"+id)
		rec := user(handler, http.MethodGet, list, "operator")
		var got sessionList
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		require.Len(t, got.Items, 1)
		assert.Equal(t, apigen.SessionStateLost, got.Items[0].State)
		assert.Nil(t, got.Items[0].Actor)
	})

	assert.Equal(t, http.StatusNoContent, user(handler, http.MethodDelete, one+notesQ, "operator").Code)
	assert.Equal(t, http.StatusNotFound, user(handler, http.MethodGet, one+notesQ, "operator").Code)
}

func TestUserTemplate(t *testing.T) {
	h, handler, _ := userHarness(t)
	awake := h.createSession(t, "user-1")
	suspended := h.createSession(t, "user-2")
	require.Equal(t, http.StatusOK,
		user(handler, http.MethodPost, userBase+"/sessions/"+suspended+"/suspend"+notesQ, "operator").Code)
	require.Equal(t, http.StatusOK,
		user(handler, http.MethodPost, userBase+"/sessions/"+awake+"/wake"+notesQ, "operator").Code)

	rec := user(handler, http.MethodGet, userBase+"/template"+notesQ, "viewer")
	require.Equal(t, http.StatusOK, rec.Code)
	var got templateStatus
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "notes", got.Name)
	assert.Equal(t, "r-1", got.ReadyRevision)
	require.Len(t, got.Revisions, 2)
	assert.Equal(t, sessionCounts{Total: 2, Awake: 1, Suspended: 1}, got.Revisions[0].Sessions)
}

func TestUserEndpointsAreNotOnTheCallersListener(t *testing.T) {
	h := newHarness(t)
	rec := h.do(http.MethodGet, agentHost, userBase+"/sessions"+notesQ, web, nil, "")
	assert.Equal(t, http.StatusBadRequest, rec.Code, "on the callers' side this is an ordinary path that needs a session")
}
