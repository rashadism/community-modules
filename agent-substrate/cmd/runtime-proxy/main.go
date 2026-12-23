// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"syscall"

	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/setup"
)

func main() {
	var o setup.Options
	var api string
	o.Bind(flag.CommandLine)
	flag.StringVar(&api, "runtime-api", "", "URL of runtime-api, which answers the session API.")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(o, api, logger); err != nil {
		logger.Error("runtime-proxy stopped", "error", err)
		os.Exit(1)
	}
}

func run(o setup.Options, api string, logger *slog.Logger) error {
	target, err := url.Parse(api)
	if err != nil || target.Scheme != "http" || target.Host == "" {
		return fmt.Errorf("--runtime-api %q must be an http URL", api)
	}
	o.Config.API = target

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	p, err := setup.Start(ctx, o, false, logger)
	if err != nil {
		return err
	}
	defer p.Close()
	go p.Runtime.RunProxy(ctx)

	logger.Info("Starting runtime-proxy", "listen", o.Listen, "replica", o.Config.ReplicaID)
	return setup.Serve(ctx,
		setup.CallerServer(o.Listen, p.Runtime.ProxyHandler()),
		setup.HealthServer(o.Health, p.Runtime))
}
