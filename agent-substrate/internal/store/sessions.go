// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// SessionState is the runtime's own record. Whether the actor is running is Substrate's to say.
type SessionState string

const (
	SessionCreating SessionState = "Creating"
	SessionReady    SessionState = "Ready"
	SessionFailed   SessionState = "Failed"
	SessionDeleting SessionState = "Deleting"
	SessionDeleted  SessionState = "Deleted"
	SessionLost     SessionState = "Lost"
)

var ErrNoRevision = errors.New("agent has no ready revision")

// liveSession is true of a session whose request ID is still taken. No session returns to these states.
const liveSession = "state IN ('Creating', 'Ready')"

const createAttempts = 3

// Session is one session of an agent. Its ID is the name of its actor.
type Session struct {
	ID           string
	AgentUID     string
	Revision     string
	Namespace    string
	Atespace     string
	ActorUID     string
	Creator      string
	RequestID    string
	State        SessionState
	Awake        bool
	Message      string
	LastActivity time.Time
	BusySince    *time.Time
	CreatedAt    time.Time
	// Claimed reports whether another operation holds the session right now.
	Claimed bool
}

const sessionColumns = `id::text, agent_uid, revision, namespace, atespace, actor_uid, creator, request_id, state, awake,
	message, last_activity, busy_since, created_at, (claim_expires IS NOT NULL AND claim_expires > now())`

func scanSession(row pgx.Row) (*Session, error) {
	var s Session
	err := row.Scan(&s.ID, &s.AgentUID, &s.Revision, &s.Namespace, &s.Atespace, &s.ActorUID, &s.Creator,
		&s.RequestID, &s.State, &s.Awake, &s.Message, &s.LastActivity, &s.BusySince, &s.CreatedAt, &s.Claimed)
	if err != nil {
		return nil, notFound(err)
	}
	return &s, nil
}

// CreateSession returns the live session the creator's request ID made before, if any. The revision is held until the row is in.
func (s *Store) CreateSession(ctx context.Context, agentUID, creator, requestID, owner string,
	claim time.Duration) (session *Session, created bool, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var revision, namespace, atespace string
		err := tx.QueryRow(ctx,
			`SELECT r.revision, a.namespace, a.atespace
			 FROM runtime_agents a JOIN runtime_revisions r ON r.agent_uid = a.uid AND r.revision = a.ready_revision
			 WHERE a.uid = $1 AND NOT a.deleting AND NOT r.deleting AND r.state = 'Ready'
			 FOR SHARE OF r`, agentUID).Scan(&revision, &namespace, &atespace)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoRevision
		}
		if err != nil {
			return err
		}
		for range createAttempts {
			tag, err := tx.Exec(ctx,
				`INSERT INTO runtime_sessions (id, agent_uid, revision, namespace, atespace, creator, request_id, state,
					claim_owner, claim_expires)
				 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, now() + $10::interval)
				 ON CONFLICT (agent_uid, creator, request_id) WHERE `+liveSession+` DO NOTHING`,
				uuid.NewString(), agentUID, revision, namespace, atespace, creator, requestID, SessionCreating,
				owner, claim)
			if err != nil {
				return err
			}
			created = tag.RowsAffected() == 1
			session, err = scanSession(tx.QueryRow(ctx,
				"SELECT "+sessionColumns+` FROM runtime_sessions
				 WHERE agent_uid = $1 AND creator = $2 AND request_id = $3 AND `+liveSession,
				agentUID, creator, requestID))
			// The session that was in the way can end before it is read, which frees the request ID.
			if !errors.Is(err, ErrNotFound) {
				return err
			}
		}
		return ErrNotFound
	})
	return session, created, err
}

func (s *Store) Session(ctx context.Context, id string) (*Session, error) {
	if !ValidSessionID(id) {
		return nil, ErrNotFound
	}
	return scanSession(s.pool.QueryRow(ctx, "SELECT "+sessionColumns+" FROM runtime_sessions WHERE id = $1", id))
}

// ValidSessionID accepts only the form the store writes: a lowercase UUID with hyphens.
func ValidSessionID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

// Sessions returns an agent's sessions that have not been deleted, newest first.
func (s *Store) Sessions(ctx context.Context, agentUID string) ([]*Session, error) {
	rows, err := s.pool.Query(ctx,
		"SELECT "+sessionColumns+` FROM runtime_sessions WHERE agent_uid = $1 AND state <> 'Deleted'
		 ORDER BY created_at DESC`, agentUID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*Session, error) { return scanSession(row) })
}

func (s *Store) SessionsPage(ctx context.Context, agentUID string, limit int, after string) ([]*Session, error) {
	query := "SELECT " + sessionColumns + ` FROM runtime_sessions WHERE agent_uid = $1 AND state <> 'Deleted'`
	args := []any{agentUID, limit}
	if after != "" {
		if !ValidSessionID(after) {
			return nil, ErrNotFound
		}
		// A cursor from another agent would say whether that agent's session exists.
		var known bool
		if err := s.pool.QueryRow(ctx,
			"SELECT EXISTS (SELECT 1 FROM runtime_sessions WHERE id = $1 AND agent_uid = $2)",
			after, agentUID).Scan(&known); err != nil {
			return nil, err
		}
		if !known {
			return nil, ErrNotFound
		}
		query += ` AND (created_at, id) < (SELECT created_at, id FROM runtime_sessions WHERE id = $3 AND agent_uid = $1)`
		args = append(args, after)
	}
	rows, err := s.pool.Query(ctx, query+" ORDER BY created_at DESC, id DESC LIMIT $2", args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*Session, error) { return scanSession(row) })
}

// SessionCounts go by the runtime's own record. Whether an actor is running is Substrate's to say.
type SessionCounts struct {
	Total     int
	Awake     int
	Suspended int
	Failed    int
}

// SessionCounts returns the sessions that have not been deleted, by revision.
func (s *Store) SessionCounts(ctx context.Context, agentUID string) (map[string]SessionCounts, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT revision, count(*),
			count(*) FILTER (WHERE state = 'Ready' AND awake),
			count(*) FILTER (WHERE state = 'Ready' AND NOT awake),
			count(*) FILTER (WHERE state IN ('Failed', 'Lost'))
		 FROM runtime_sessions WHERE agent_uid = $1 AND state <> 'Deleted' GROUP BY revision`, agentUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]SessionCounts{}
	for rows.Next() {
		var (
			revision string
			c        SessionCounts
		)
		if err := rows.Scan(&revision, &c.Total, &c.Awake, &c.Suspended, &c.Failed); err != nil {
			return nil, err
		}
		out[revision] = c
	}
	return out, rows.Err()
}

// Claim lapses by itself, so a replica that dies does not hold a session forever.
func (s *Store) Claim(ctx context.Context, id, owner string, claim time.Duration) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE runtime_sessions SET claim_owner = $2, claim_expires = now() + $3::interval
		 WHERE id = $1 AND (claim_expires IS NULL OR claim_expires <= now())`, id, owner, claim)
	return tag.RowsAffected() == 1, err
}

// ClaimIdle takes the session only if it is still awake and saw no activity since before.
func (s *Store) ClaimIdle(ctx context.Context, id, owner string, claim time.Duration, before time.Time) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE runtime_sessions SET claim_owner = $2, claim_expires = now() + $3::interval
		 WHERE id = $1 AND state = 'Ready' AND awake AND last_activity <= $4
			AND (claim_expires IS NULL OR claim_expires <= now())`, id, owner, claim, before)
	return tag.RowsAffected() == 1, err
}

func (s *Store) Release(ctx context.Context, id, owner string) error {
	_, err := s.pool.Exec(ctx,
		"UPDATE runtime_sessions SET claim_owner = '', claim_expires = NULL WHERE id = $1 AND claim_owner = $2",
		id, owner)
	return err
}

var ErrClaimLost = errors.New("the session is no longer held by this operation")

// SetReady fails with ErrClaimLost if the session was taken or deleted meanwhile.
func (s *Store) SetReady(ctx context.Context, id, owner, actorUID string) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE runtime_sessions SET state = 'Ready', actor_uid = $3, message = '', claim_owner = '', claim_expires = NULL,
			last_activity = now()
		 WHERE id = $1 AND claim_owner = $2 AND state = 'Creating'`, id, owner, actorUID)
	if err == nil && tag.RowsAffected() != 1 {
		return ErrClaimLost
	}
	return err
}

// SetState leaves a deleted session deleted.
func (s *Store) SetState(ctx context.Context, id string, state SessionState, message string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE runtime_sessions SET state = $2, message = $3,
			awake = CASE WHEN $2 = 'Ready' THEN awake ELSE false END,
			deleted_at = CASE WHEN $2 = 'Deleted' THEN now() ELSE deleted_at END
		 WHERE id = $1 AND state <> 'Deleted'`, id, state, message)
	return err
}

// Touch cannot record a request while another operation holds the session.
func (s *Store) Touch(ctx context.Context, id string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE runtime_sessions SET last_activity = now(), awake = true, busy_since = NULL
		 WHERE id = $1 AND state = 'Ready' AND (claim_expires IS NULL OR claim_expires <= now())`, id)
	return tag.RowsAffected() == 1, err
}

// Refresh returns the sessions it recorded. The rest must ask the database on their next call.
func (s *Store) Refresh(ctx context.Context, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx,
		`UPDATE runtime_sessions SET last_activity = now(), awake = true
		 WHERE id = ANY($1::uuid[]) AND state = 'Ready' AND (claim_expires IS NULL OR claim_expires <= now())
		 RETURNING id::text`, ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Postpone keeps a session that cannot be suspended from holding up the others.
func (s *Store) Postpone(ctx context.Context, id string) error {
	_, err := s.pool.Exec(ctx, "UPDATE runtime_sessions SET last_activity = now() WHERE id = $1", id)
	return err
}

func (s *Store) SetAwake(ctx context.Context, id string, awake bool) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE runtime_sessions SET awake = $2, busy_since = CASE WHEN $2 THEN busy_since ELSE NULL END,
			last_activity = CASE WHEN $2 THEN now() ELSE last_activity END
		 WHERE id = $1`, id, awake)
	return err
}

// MarkBusy counts reported work as activity, so the session is looked at again after another idle period.
func (s *Store) MarkBusy(ctx context.Context, id string) (time.Time, error) {
	var since time.Time
	err := s.pool.QueryRow(ctx,
		`UPDATE runtime_sessions SET busy_since = COALESCE(busy_since, now()), last_activity = now()
		 WHERE id = $1 RETURNING busy_since`, id).Scan(&since)
	return since, notFound(err)
}

type IdleSession struct {
	Session
	Spec RevisionSpec
	// Now is the database's clock, which claims and activity are measured on.
	Now time.Time
}

func (s *Store) IdleSessions(ctx context.Context, limit int) ([]*IdleSession, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT s.id::text, s.agent_uid, s.revision, s.namespace, s.atespace, s.last_activity, s.busy_since, now(), r.spec
		 FROM runtime_sessions s JOIN runtime_revisions r ON r.agent_uid = s.agent_uid AND r.revision = s.revision
		 WHERE s.awake AND s.state = 'Ready' AND r.sleep_trigger = 'Idle'
			AND s.last_activity <= now() - make_interval(secs => r.idle_seconds)
			AND (s.claim_expires IS NULL OR s.claim_expires <= now())
		 ORDER BY s.last_activity LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*IdleSession, error) {
		var (
			i    IdleSession
			spec []byte
		)
		if err := row.Scan(&i.ID, &i.AgentUID, &i.Revision, &i.Namespace, &i.Atespace, &i.LastActivity, &i.BusySince,
			&i.Now, &spec); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(spec, &i.Spec); err != nil {
			return nil, fmt.Errorf("decode revision spec: %w", err)
		}
		return &i, nil
	})
}
