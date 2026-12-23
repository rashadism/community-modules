// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

// Package store keeps the agents, revisions and sessions that Agent Substrate has no place for.
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrNotFound = errors.New("not found")

const (
	// schemaLockKey serializes schema creation between replicas that start together.
	schemaLockKey = 0x61746f72

	defaultMaxConns = 16
	// statementTimeout, in milliseconds, keeps a slow statement from holding a shared connection.
	statementTimeout = "15000"
)

const schema = `
CREATE TABLE IF NOT EXISTS runtime_atespaces (
	namespace_uid TEXT PRIMARY KEY,
	namespace     TEXT NOT NULL,
	atespace      TEXT NOT NULL UNIQUE,
	created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS runtime_agents (
	uid             TEXT PRIMARY KEY,
	namespace       TEXT NOT NULL,
	name            TEXT NOT NULL,
	atespace        TEXT NOT NULL,
	component_uid   TEXT NOT NULL DEFAULT '',
	project_uid     TEXT NOT NULL DEFAULT '',
	environment_uid TEXT NOT NULL DEFAULT '',
	scope_namespace   TEXT NOT NULL DEFAULT '',
	scope_project     TEXT NOT NULL DEFAULT '',
	scope_component   TEXT NOT NULL DEFAULT '',
	scope_environment TEXT NOT NULL DEFAULT '',
	hosts           TEXT[] NOT NULL DEFAULT '{}',
	ready_revision  TEXT NOT NULL DEFAULT '',
	deleting        BOOLEAN NOT NULL DEFAULT false,
	updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS runtime_agents_hosts ON runtime_agents USING GIN (hosts);
CREATE INDEX IF NOT EXISTS runtime_agents_namespace ON runtime_agents (namespace);
CREATE INDEX IF NOT EXISTS runtime_agents_scope ON runtime_agents (scope_namespace, scope_project, scope_component, scope_environment);

CREATE TABLE IF NOT EXISTS runtime_revisions (
	agent_uid          TEXT NOT NULL REFERENCES runtime_agents (uid) ON DELETE CASCADE,
	revision           TEXT NOT NULL,
	actor_template     TEXT NOT NULL,
	actor_template_uid TEXT NOT NULL DEFAULT '',
	spec               JSONB NOT NULL,
	sleep_trigger      TEXT NOT NULL,
	idle_seconds       INTEGER NOT NULL,
	state              TEXT NOT NULL,
	message            TEXT NOT NULL DEFAULT '',
	attempts           INTEGER NOT NULL DEFAULT 0,
	deleting           BOOLEAN NOT NULL DEFAULT false,
	created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (agent_uid, revision)
);

CREATE TABLE IF NOT EXISTS runtime_sessions (
	id            UUID PRIMARY KEY,
	agent_uid     TEXT NOT NULL,
	revision      TEXT NOT NULL,
	namespace     TEXT NOT NULL,
	atespace      TEXT NOT NULL,
	actor_uid     TEXT NOT NULL DEFAULT '',
	creator       TEXT NOT NULL,
	request_id    TEXT NOT NULL,
	state         TEXT NOT NULL,
	awake         BOOLEAN NOT NULL DEFAULT false,
	message       TEXT NOT NULL DEFAULT '',
	claim_owner   TEXT NOT NULL DEFAULT '',
	claim_expires TIMESTAMPTZ,
	last_activity TIMESTAMPTZ NOT NULL DEFAULT now(),
	busy_since    TIMESTAMPTZ,
	created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
	deleted_at    TIMESTAMPTZ
);
CREATE UNIQUE INDEX IF NOT EXISTS runtime_sessions_live_request ON runtime_sessions (agent_uid, creator, request_id)
	WHERE ` + liveSession + `;
CREATE INDEX IF NOT EXISTS runtime_sessions_awake ON runtime_sessions (last_activity) WHERE awake AND state = 'Ready';
CREATE INDEX IF NOT EXISTS runtime_sessions_listing ON runtime_sessions (agent_uid, created_at DESC, id DESC)
	WHERE state <> 'Deleted';
`

type Store struct {
	pool *pgxpool.Pool
}

// Open connects to Postgres and creates the tables if they are missing.
func Open(ctx context.Context, dsn string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		// The error text would repeat the connection string, password included.
		return nil, errors.New("the Postgres connection string is not valid")
	}
	if !strings.Contains(dsn, "pool_max_conns") {
		cfg.MaxConns = defaultMaxConns
	}
	if _, set := cfg.ConnConfig.RuntimeParams["statement_timeout"]; !set {
		cfg.ConnConfig.RuntimeParams["statement_timeout"] = statementTimeout
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect to postgres: %w", err)
	}
	s := &Store{pool: pool}
	if err := s.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) migrate(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", schemaLockKey); err != nil {
			return fmt.Errorf("lock schema: %w", err)
		}
		if _, err := tx.Exec(ctx, schema); err != nil {
			return fmt.Errorf("create tables: %w", err)
		}
		return nil
	})
}

func (s *Store) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

func (s *Store) Close() {
	s.pool.Close()
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}
