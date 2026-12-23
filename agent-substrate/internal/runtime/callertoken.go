// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	authenticationclient "k8s.io/client-go/kubernetes/typed/authentication/v1"

	apigen "github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/api/gen"
)

const (
	// callerTokenTTL bounds how long a pod that is gone keeps its place.
	callerTokenTTL        = time.Minute
	refusedCallerTokenTTL = 30 * time.Second
	callerTokenTimeout    = 10 * time.Second
	maxCallerTokens       = 10000
	maxCallerReviews      = 16

	podNameExtra         = "authentication.kubernetes.io/pod-name"
	podUIDExtra          = "authentication.kubernetes.io/pod-uid"
	serviceAccountPrefix = "system:serviceaccount:"
)

var (
	errBadCallerToken = &apiError{http.StatusUnauthorized, apigen.ErrorCodeUnauthorized,
		"The token is not a valid ServiceAccount token issued to a pod for the runtime."}
	errCallersBusy = &apiError{http.StatusTooManyRequests, apigen.ErrorCodeTooManyRequests,
		"Too many callers are being checked. Try again."}
)

type podsByName interface {
	ByName(ctx context.Context, namespace, name, uid string) (*Pod, error)
}

// CallerTokens admits a ServiceAccount token that Kubernetes issued to a pod for the runtime's audience.
type CallerTokens struct {
	reviews  authenticationclient.TokenReviewInterface
	pods     podsByName
	audience string
	log      *slog.Logger

	inFlight singleflight.Group
	slots    chan struct{}

	mu      sync.Mutex
	checked map[[sha256.Size]byte]checkedToken
}

// checkedToken has no pod when the token was refused.
type checkedToken struct {
	pod   *Pod
	until time.Time
}

func NewCallerTokens(reviews authenticationclient.TokenReviewInterface, pods podsByName, audience string,
	log *slog.Logger) (*CallerTokens, error) {
	if audience == "" {
		return nil, errors.New("the component audience must not be empty")
	}
	return &CallerTokens{
		reviews: reviews, pods: pods, audience: audience, log: log,
		slots:   make(chan struct{}, maxCallerReviews),
		checked: map[[sha256.Size]byte]checkedToken{},
	}, nil
}

func (c *CallerTokens) Identify(ctx context.Context, token string) (*Pod, error) {
	key := sha256.Sum256([]byte(token))
	now := time.Now()
	c.mu.Lock()
	known, ok := c.checked[key]
	c.mu.Unlock()
	if ok && now.Before(known.until) {
		if known.pod == nil {
			return nil, errBadCallerToken
		}
		return known.pod, nil
	}
	// A token that cannot pass is refused here, so junk costs the API server nothing.
	expires, ok := c.claims(token)
	if !ok || !expires.After(now) {
		return nil, errBadCallerToken
	}

	pod, err, _ := c.inFlight.Do(string(key[:]), func() (any, error) {
		select {
		case c.slots <- struct{}{}:
			defer func() { <-c.slots }()
		default:
			return nil, errCallersBusy
		}
		return c.review(context.WithoutCancel(ctx), token, key, expires)
	})
	if err != nil {
		return nil, err
	}
	return pod.(*Pod), nil
}

func (c *CallerTokens) review(ctx context.Context, token string, key [sha256.Size]byte, expires time.Time) (*Pod, error) {
	ctx, cancel := context.WithTimeout(ctx, callerTokenTimeout)
	defer cancel()
	review, err := c.reviews.Create(ctx, &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{Token: token, Audiences: []string{c.audience}},
	}, metav1.CreateOptions{})
	if err != nil {
		return nil, err
	}
	status := review.Status
	account, isServiceAccount := strings.CutPrefix(status.User.Username, serviceAccountPrefix)
	namespace, _, _ := strings.Cut(account, ":")
	podName, podUID := status.User.Extra[podNameExtra], status.User.Extra[podUIDExtra]
	if !status.Authenticated || !contains(status.Audiences, c.audience) || !isServiceAccount ||
		len(podName) != 1 || len(podUID) != 1 {
		c.log.Debug("Caller token refused", "authenticated", status.Authenticated, "user", status.User.Username,
			"audiences", status.Audiences)
		return nil, c.refuse(key)
	}
	pod, err := c.pods.ByName(ctx, namespace, podName[0], podUID[0])
	if errors.Is(err, errUnknownCaller) {
		return nil, c.refuse(key)
	}
	if err != nil {
		return nil, err
	}
	until := time.Now().Add(callerTokenTTL)
	if expires.Before(until) {
		until = expires
	}
	c.remember(key, checkedToken{pod: pod, until: until})
	return pod, nil
}

func (c *CallerTokens) refuse(key [sha256.Size]byte) error {
	c.remember(key, checkedToken{until: time.Now().Add(refusedCallerTokenTTL)})
	return errBadCallerToken
}

func (c *CallerTokens) remember(key [sha256.Size]byte, entry checkedToken) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.checked) >= maxCallerTokens {
		now := time.Now()
		for k, e := range c.checked {
			if !now.Before(e.until) {
				delete(c.checked, k)
			}
		}
		if len(c.checked) >= maxCallerTokens {
			c.checked = map[[sha256.Size]byte]checkedToken{}
		}
	}
	c.checked[key] = entry
}

// claims reads the token unverified, only to decide whether it is worth a review.
func (c *CallerTokens) claims(token string) (expires time.Time, ok bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Aud audiences `json:"aud"`
		Exp int64     `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || !contains(claims.Aud, c.audience) {
		return time.Time{}, false
	}
	return time.Unix(claims.Exp, 0), true
}

// audiences is one string in tokens of some Kubernetes versions and a list in others.
type audiences []string

func (a *audiences) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*a = audiences{one}
		return nil
	}
	return json.Unmarshal(b, (*[]string)(a))
}
