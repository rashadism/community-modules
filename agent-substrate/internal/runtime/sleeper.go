// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"

	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/store"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/substrate"
)

const (
	sleepBatch       = 200
	sleepWorkers     = 8
	busyProbeTimeout = 5 * time.Second
	flushTimeout     = 3 * time.Second
)

// RunProxy records the activity of the sessions this replica serves, which is what keeps them from being suspended.
func (g *Runtime) RunProxy(ctx context.Context) {
	g.flushActivity(ctx)
}

// RunAPI suspends idle sessions until ctx ends.
func (g *Runtime) RunAPI(ctx context.Context) {
	sleep := time.NewTicker(g.cfg.SleepInterval)
	defer sleep.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sleep.C:
			g.sleepIdle(ctx)
		}
	}
}

func (g *Runtime) flushActivity(ctx context.Context) {
	tick := time.NewTicker(touchInterval / 2)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			ids := g.activity.pending()
			if len(ids) == 0 {
				continue
			}
			at := time.Now()
			flushCtx, cancel := context.WithTimeout(ctx, flushTimeout)
			recorded, err := g.store.Refresh(flushCtx, ids)
			cancel()
			if err != nil {
				// The entries go stale, so the next requests ask the database.
				g.log.Error("Session activity could not be recorded", "error", err)
				continue
			}
			g.activity.flushed(ids, recorded, at)
		}
	}
}

// Any replica may suspend any session: the claim on the row picks one.
func (g *Runtime) sleepIdle(ctx context.Context) {
	idle, err := g.store.IdleSessions(ctx, sleepBatch)
	if err != nil {
		g.log.Error("Idle sessions could not be listed", "error", err)
		return
	}
	work := make(chan *store.IdleSession)
	var wg sync.WaitGroup
	for range sleepWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for s := range work {
				g.sleepOne(ctx, s)
			}
		}()
	}
	for _, s := range idle {
		if !g.activity.busy(s.ID) {
			work <- s
		}
	}
	close(work)
	wg.Wait()
}

func (g *Runtime) sleepOne(ctx context.Context, s *store.IdleSession) {
	actor, err := g.substrate.GetActor(ctx, s.Atespace, s.ID)
	if substrate.IsNotFound(err) {
		g.lost(ctx, &s.Session)
		return
	}
	if err != nil {
		g.log.Error("Actor could not be read", "session", s.ID, "error", err)
		g.postpone(ctx, s.ID)
		return
	}
	if actor.GetStatus().GetState() != ateapi.ActorState_ACTOR_STATE_RUNNING {
		if err := g.store.SetAwake(ctx, s.ID, false); err != nil {
			g.log.Error("Session state could not be saved", "session", s.ID, "error", err)
		}
		return
	}

	if s.Spec.BusyProbePath != "" && g.working(ctx, s.Atespace+"/"+s.ID, s.Spec.BusyProbePath) {
		since, err := g.store.MarkBusy(ctx, s.ID)
		if err != nil {
			g.log.Error("Session state could not be saved", "session", s.ID, "error", err)
			return
		}
		if s.Now.Sub(since) < s.Spec.MaxBusy {
			return
		}
		g.log.Info("Session has reported work for longer than allowed, suspending it", "session", s.ID)
		// Reporting work moved the activity time, so the check is against now.
		_, err = g.suspend(ctx, s.ID, s.Atespace, nil)
		switch {
		case err == nil:
			g.audit(asRequester(ctx, "busy limit"), "suspend", &s.Session)
		case !errors.Is(err, errBusy):
			g.log.Error("Session could not be suspended", "session", s.ID, "error", err)
		}
		return
	}

	_, err = g.suspend(ctx, s.ID, s.Atespace, &s.LastActivity)
	switch {
	case err == nil:
		g.audit(asRequester(ctx, "idle"), "suspend", &s.Session)
	case !errors.Is(err, errBusy):
		g.log.Error("Idle session could not be suspended", "session", s.ID, "error", err)
		g.postpone(ctx, s.ID)
	}
}

func (g *Runtime) postpone(ctx context.Context, id string) {
	if err := g.store.Postpone(ctx, id); err != nil {
		g.log.Error("Session state could not be saved", "session", id, "error", err)
	}
}

// The probe is the tenant's code, so a redirect is not followed.
func (g *Runtime) working(ctx context.Context, target, path string) bool {
	ctx, cancel := context.WithTimeout(ctx, busyProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.cfg.Router.String()+path, nil)
	if err != nil {
		return false
	}
	req.Header.Set(targetHeader, target)
	resp, err := g.router.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxRequestBytes))
	return resp.StatusCode == http.StatusOK
}
