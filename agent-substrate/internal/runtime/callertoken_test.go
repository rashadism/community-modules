// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const componentAudience = "ateor-gateway/component"

type fakePodsByName map[string]*Pod

func (f fakePodsByName) ByName(_ context.Context, namespace, name, uid string) (*Pod, error) {
	if pod, ok := f[namespace+"/"+name]; ok && pod.UID == uid {
		return pod, nil
	}
	return nil, errUnknownCaller
}

// callerToken is shaped like a ServiceAccount token. The name only tells the fake API server which answer to give.
func callerToken(name, audience string, expires time.Time) string {
	claims := fmt.Sprintf(`{"sub":%q,"aud":[%q],"exp":%d}`, name, audience, expires.Unix())
	return "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".sig"
}

func TestCallerTokens(t *testing.T) {
	soon := time.Now().Add(10 * time.Minute)
	web := callerToken("web", componentAudience, soon)
	tokens := map[string]authenticationv1.TokenReviewStatus{}
	answer := func(name, user, pod, uid string, audiences ...string) string {
		token := callerToken(name, componentAudience, soon)
		status := authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: audiences,
			User: authenticationv1.UserInfo{Username: user, Extra: map[string]authenticationv1.ExtraValue{}}}
		if pod != "" {
			status.User.Extra[podNameExtra] = authenticationv1.ExtraValue{pod}
			status.User.Extra[podUIDExtra] = authenticationv1.ExtraValue{uid}
		}
		tokens[token] = status
		return token
	}
	webUser := "system:serviceaccount:" + projectNS + ":web"
	tokens[web] = authenticationv1.TokenReviewStatus{Authenticated: true, Audiences: []string{componentAudience},
		User: authenticationv1.UserInfo{Username: webUser, Extra: map[string]authenticationv1.ExtraValue{
			podNameExtra: {"web-1"}, podUIDExtra: {"uid-web-1"}}}}
	refused := map[string]string{
		"the API server does not echo the audience": answer("other-audience", webUser, "web-1", "uid-web-1", "https://kubernetes.default.svc"),
		"not bound to a pod":                        answer("unbound", webUser, "", "", componentAudience),
		"not a ServiceAccount":                      answer("person", "jane", "web-1", "uid-web-1", componentAudience),
		"the pod was replaced":                      answer("old-pod", webUser, "web-1", "uid-of-the-old-pod", componentAudience),
		"the pod is gone":                           answer("gone", webUser, "web-0", "uid-web-0", componentAudience),
	}
	revoked := callerToken("revoked", componentAudience, soon)
	tokens[revoked] = authenticationv1.TokenReviewStatus{}
	refused["the API server rejects it"] = revoked
	down := callerToken("down", componentAudience, soon)

	reviews := 0
	client := fake.NewClientset()
	client.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		reviews++
		review := action.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenReview)
		if review.Spec.Token == down {
			return true, nil, errors.New("connection refused")
		}
		assert.Equal(t, []string{componentAudience}, review.Spec.Audiences)
		review.Status = tokens[review.Spec.Token]
		return true, review, nil
	})
	pods := fakePodsByName{projectNS + "/web-1": {Namespace: projectNS, Name: "web-1", UID: "uid-web-1"}}
	auth, err := NewCallerTokens(client.AuthenticationV1().TokenReviews(), pods, componentAudience, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	ctx := context.Background()

	for range 2 {
		pod, err := auth.Identify(ctx, web)
		require.NoError(t, err)
		assert.Equal(t, "web-1", pod.Name)
	}
	assert.Equal(t, 1, reviews, "a token that passed is not reviewed again")

	for name, token := range map[string]string{
		"not a token":               "forged",
		"issued for the API server": callerToken("web", "https://kubernetes.default.svc", soon),
		"expired":                   callerToken("web", componentAudience, time.Now().Add(-time.Minute)),
	} {
		_, err := auth.Identify(ctx, token)
		assert.ErrorIs(t, err, errBadCallerToken, name)
	}
	assert.Equal(t, 1, reviews, "a token that cannot pass costs no review")

	for name, token := range refused {
		before := reviews
		for range 2 {
			_, err := auth.Identify(ctx, token)
			assert.ErrorIs(t, err, errBadCallerToken, name)
		}
		assert.Equal(t, before+1, reviews, name+": a refused token is not reviewed again")
	}

	for range 2 {
		_, err := auth.Identify(ctx, down)
		require.Error(t, err)
		assert.NotErrorIs(t, err, errBadCallerToken, "an API server that is down refuses nobody")
	}

	_, err = NewCallerTokens(client.AuthenticationV1().TokenReviews(), pods, "", slog.New(slog.DiscardHandler))
	assert.Error(t, err)
}

func TestCallerTokenAudienceMayBeOneString(t *testing.T) {
	c := &CallerTokens{audience: componentAudience}
	claims := fmt.Sprintf(`{"aud":%q,"exp":%d}`, componentAudience, time.Now().Add(time.Minute).Unix())
	_, ok := c.claims("e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".sig")
	assert.True(t, ok)
}
