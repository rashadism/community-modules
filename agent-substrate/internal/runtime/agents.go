// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/store"
)

const (
	agentTTL     = 3 * time.Second
	agentMissTTL = time.Second
	maxAgentKeys = 10000
)

// A bare service name is completed with the caller's namespace, as cluster DNS does.
func serviceHost(host, callerNamespace, clusterDomain string) (string, bool) {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	for _, suffix := range []string{".svc." + clusterDomain, ".svc"} {
		if trimmed, ok := strings.CutSuffix(host, suffix); ok {
			host = trimmed
			break
		}
	}
	labels := strings.Split(host, ".")
	for _, label := range labels {
		if len(validation.IsDNS1123Label(label)) != 0 {
			return "", false
		}
	}
	switch {
	case len(labels) == 2:
		return host, true
	case len(labels) == 1 && callerNamespace != "":
		return host + "." + callerNamespace, true
	}
	return "", false
}

type agentEntry struct {
	agent *store.Agent
	at    time.Time
}

// agentCache keeps host lookups off the database for a few seconds.
type agentCache struct {
	lookup func(ctx context.Context, host string) (*store.Agent, error)

	mu      sync.Mutex
	entries map[string]agentEntry
}

func (c *agentCache) get(ctx context.Context, host string) (*store.Agent, error) {
	now := time.Now()
	c.mu.Lock()
	if e, ok := c.entries[host]; ok {
		ttl := agentTTL
		if e.agent == nil {
			ttl = agentMissTTL
		}
		if now.Sub(e.at) < ttl {
			c.mu.Unlock()
			if e.agent == nil {
				return nil, store.ErrNotFound
			}
			return e.agent, nil
		}
	}
	c.mu.Unlock()

	agent, err := c.lookup(ctx, host)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	c.mu.Lock()
	if c.entries == nil || len(c.entries) >= maxAgentKeys {
		c.entries = map[string]agentEntry{}
	}
	c.entries[host] = agentEntry{agent: agent, at: now}
	c.mu.Unlock()
	if agent == nil {
		return nil, store.ErrNotFound
	}
	return agent, nil
}
