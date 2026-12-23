// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/runtime"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/setup"
)

type options struct {
	setup.Options
	users       string
	openritiAPI string
	actions     runtime.UserActions
}

func main() {
	var o options
	o.Bind(flag.CommandLine)
	flag.StringVar(&o.users, "user-address", ":8082", "Address OpenRiti users are served on.")
	flag.StringVar(&o.openritiAPI, "openriti-api", "",
		"URL of the OpenRiti API, which decides what a user may do. Users are not served when empty.")
	flag.StringVar(&o.actions.View, "view-action", "substrate.session:view", "Action a user needs to see sessions.")
	flag.StringVar(&o.actions.Update, "update-action", "substrate.session:update",
		"Action a user needs to suspend or wake a session.")
	flag.StringVar(&o.actions.Delete, "delete-action", "substrate.session:delete", "Action a user needs to delete a session.")
	flag.StringVar(&o.Substrate.Endpoint, "substrate-api", "api.ate-system.svc:443", "Address of Agent Substrate's API.")
	flag.StringVar(&o.Config.SessionAudience, "session-audience", "openriti-substrate-runtime/session",
		"Audience of the token on an agent's call about its own session.")
	flag.StringVar(&o.Config.SelfHost, "self-host", "", "runtime-api's own Service name, as agents reach it.")
	flag.StringVar(&o.Config.CredentialProvider, "credential-provider", "k8s.io/default",
		"Host and class of the credential provider that serves Kubernetes Secrets.")
	flag.DurationVar(&o.Config.ClaimTTL, "claim-ttl", 3*time.Minute, "How long one operation may hold a session.")
	flag.DurationVar(&o.Config.CreateTimeout, "create-timeout", time.Minute, "How long creating or deleting a session may take.")
	flag.DurationVar(&o.Config.SuspendTimeout, "suspend-timeout", 2*time.Minute, "How long a suspend or a wake may take.")
	flag.DurationVar(&o.Config.SleepInterval, "sleep-interval", 10*time.Second, "How often idle sessions are looked for.")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(o, logger); err != nil {
		logger.Error("runtime-api stopped", "error", err)
		os.Exit(1)
	}
}

func run(o options, logger *slog.Logger) error {
	host := o.Config.SelfHost
	if host != strings.ToLower(host) || len(validation.IsDNS1123Subdomain(host)) != 0 {
		return fmt.Errorf("--self-host %q must be a lowercase DNS name with no port", host)
	}
	if o.Config.ClaimTTL <= o.Config.SuspendTimeout || o.Config.ClaimTTL <= o.Config.CreateTimeout {
		return errors.New("--claim-ttl must be longer than --suspend-timeout and --create-timeout")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	p, err := setup.Start(ctx, o.Options, true, logger)
	if err != nil {
		return err
	}
	defer p.Close()
	go p.Runtime.RunAPI(ctx)

	servers := []*http.Server{
		setup.CallerServer(o.Listen, p.Runtime.APIHandler()),
		setup.HealthServer(o.Health, p.Runtime),
	}
	if o.openritiAPI != "" {
		api, err := url.Parse(o.openritiAPI)
		if err != nil || (api.Scheme != "http" && api.Scheme != "https") || api.Host == "" {
			return fmt.Errorf("--openriti-api %q must be an http or https URL", o.openritiAPI)
		}
		authz := runtime.NewOpenRitiAuthz(strings.TrimSuffix(o.openritiAPI, "/"), &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		})
		servers = append(servers, &http.Server{
			Addr:              o.users,
			Handler:           p.Runtime.UserHandler(authz, o.actions),
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			IdleTimeout:       2 * time.Minute,
			MaxHeaderBytes:    64 << 10,
		})
	}

	logger.Info("Starting runtime-api", "listen", o.Listen, "replica", o.Config.ReplicaID)
	return setup.Serve(ctx, servers...)
}
