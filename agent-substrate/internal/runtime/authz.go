// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/store"
)

const (
	evaluatesPath    = "/api/v1/authz/evaluates"
	maxDecisionBytes = 64 << 10
)

// ErrUnauthenticated means openriti-api did not accept the user's token.
var ErrUnauthenticated = errors.New("the token was not accepted")

// Authorizer decides whether the user behind a token may take an action on a component in an environment.
type Authorizer interface {
	Allowed(ctx context.Context, token, action string, scope store.Scope) (bool, error)
}

// OpenRitiAuthz asks openriti-api, which checks the token and answers for the user it names.
type OpenRitiAuthz struct {
	url    string
	client *http.Client
}

func NewOpenRitiAuthz(baseURL string, client *http.Client) *OpenRitiAuthz {
	return &OpenRitiAuthz{url: baseURL + evaluatesPath, client: client}
}

type evaluateRequest struct {
	Action   string           `json:"action"`
	Resource evaluateResource `json:"resource"`
	Context  evaluateContext  `json:"context"`
}

type evaluateResource struct {
	Type      string            `json:"type"`
	ID        string            `json:"id"`
	Hierarchy evaluateHierarchy `json:"hierarchy"`
}

type evaluateHierarchy struct {
	Namespace string `json:"namespace"`
	Project   string `json:"project"`
	Component string `json:"component"`
}

type evaluateContext struct {
	Resource struct {
		Environment string `json:"environment"`
	} `json:"resource"`
}

func (a *OpenRitiAuthz) Allowed(ctx context.Context, token, action string, scope store.Scope) (bool, error) {
	request := evaluateRequest{Action: action, Resource: evaluateResource{
		Type: "component", ID: scope.Component,
		Hierarchy: evaluateHierarchy{Namespace: scope.Namespace, Project: scope.Project, Component: scope.Component},
	}}
	request.Context.Resource.Environment = scope.Namespace + "/" + scope.Environment
	body, err := json.Marshal([]evaluateRequest{request})
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.url, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := a.client.Do(req)
	if err != nil {
		return false, fmt.Errorf("ask openriti-api: %w", err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxDecisionBytes))
	if err != nil {
		return false, fmt.Errorf("ask openriti-api: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return false, ErrUnauthenticated
	case http.StatusForbidden:
		return false, nil
	default:
		return false, fmt.Errorf("openriti-api answered %d", resp.StatusCode)
	}
	var decisions []struct {
		Decision bool `json:"decision"`
	}
	if err := json.Unmarshal(answer, &decisions); err != nil || len(decisions) != 1 {
		return false, errors.New("openriti-api sent no decision")
	}
	return decisions[0].Decision, nil
}
