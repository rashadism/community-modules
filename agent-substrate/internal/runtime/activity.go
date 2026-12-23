// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"sync"
	"time"
)

// touchInterval must stay well under the shortest idle period, or another replica could suspend a session in use.
const touchInterval = 5 * time.Second

type sessionActivity struct {
	agentUID string
	creator  string
	inFlight int
	touched  time.Time
	dirty    bool
}

// activity tracks the sessions this replica is serving, so most requests need no database write.
type activity struct {
	mu       sync.Mutex
	sessions map[string]*sessionActivity
}

func newActivity() *activity {
	return &activity{sessions: map[string]*sessionActivity{}}
}

// begin returns nil when the database must be asked first. A non-empty creator must match the session's.
func (a *activity) begin(id, agentUID, creator string) (entry *sessionActivity, known bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.sessions[id]
	if !ok || time.Since(s.touched) >= touchInterval {
		return nil, false
	}
	if s.agentUID != agentUID || (creator != "" && s.creator != creator) {
		return nil, true
	}
	s.inFlight++
	s.dirty = true
	return s, true
}

func (a *activity) admit(id, agentUID, creator string) *sessionActivity {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.sessions[id]
	if !ok {
		s = &sessionActivity{agentUID: agentUID, creator: creator}
		a.sessions[id] = s
	}
	s.inFlight++
	s.touched = time.Now()
	return s
}

// end closes a request on the entry it began on, which may have been replaced since.
func (a *activity) end(entry *sessionActivity) {
	a.mu.Lock()
	defer a.mu.Unlock()
	entry.inFlight--
	entry.dirty = true
}

// forget makes the next request ask the database again.
func (a *activity) forget(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.drop(id)
}

// drop keeps an entry with requests in flight, so the session still counts as busy.
func (a *activity) drop(id string) {
	if s, ok := a.sessions[id]; ok && s.inFlight > 0 {
		s.touched = time.Time{}
		return
	}
	delete(a.sessions, id)
}

func (a *activity) busy(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.sessions[id]
	return ok && s.inFlight > 0
}

// pending returns the sessions with activity since the last flush and forgets the quiet ones.
func (a *activity) pending() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	var ids []string
	for id, s := range a.sessions {
		switch {
		case s.inFlight > 0 || s.dirty:
			ids = append(ids, id)
		case now.Sub(s.touched) > 2*touchInterval:
			delete(a.sessions, id)
		}
	}
	return ids
}

// flushed forgets the sessions the database refused, so their next call asks it first.
func (a *activity) flushed(asked, recorded []string, at time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	kept := make(map[string]struct{}, len(recorded))
	for _, id := range recorded {
		kept[id] = struct{}{}
		if s, ok := a.sessions[id]; ok {
			s.touched, s.dirty = at, false
		}
	}
	for _, id := range asked {
		if _, ok := kept[id]; !ok {
			a.drop(id)
		}
	}
}
