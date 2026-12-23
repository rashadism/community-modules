// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

// Package setup is what runtime-api and runtime-proxy start the same way.
package setup

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/runtime"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/store"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/substrate"
)

// postgresDSNEnv holds the connection string, kept off the command line.
const postgresDSNEnv = "RUNTIME_POSTGRES_DSN"

type Options struct {
	Listen, Health    string
	ComponentAudience string
	Substrate         substrate.Config
	Router, Issuer    string
	Config            runtime.Config
}

func (o *Options) Bind(fs *flag.FlagSet) {
	fs.StringVar(&o.Listen, "listen-address", ":8080", "Address components and agents are served on.")
	fs.StringVar(&o.Health, "health-address", ":8081", "Address the health probes are served on.")
	fs.StringVar(&o.ComponentAudience, "component-audience", "openriti-substrate-runtime",
		"Audience a component's ServiceAccount token must be issued for.")
	fs.StringVar(&o.Substrate.CAFile, "substrate-ca-file", "", "CA bundle Agent Substrate's certificates are checked against.")
	fs.StringVar(&o.Substrate.ClientCertFile, "substrate-client-cert-file", "",
		"Pod certificate bundle to sign in to Agent Substrate with.")
	fs.StringVar(&o.Router, "substrate-router", "https://atenet-router.ate-system.svc:443", "URL of Agent Substrate's router.")
	fs.StringVar(&o.Issuer, "actor-token-issuer", "https://idp.ate-system.svc", "Issuer of actor tokens.")
	fs.StringVar(&o.Config.CallAudience, "call-audience", "openriti-substrate-runtime/call",
		"Audience of the token on an agent's call to another agent.")
	fs.StringVar(&o.Config.ClusterDomain, "cluster-domain", "cluster.local", "The cluster's DNS domain.")
	fs.StringVar(&o.Config.ReplicaID, "replica-id", os.Getenv("HOSTNAME"), "Name of this replica.")
}

type Process struct {
	Runtime *runtime.Runtime
	Kube    kubernetes.Interface
	close   []func()
}

func (p *Process) Close() {
	for i := len(p.close) - 1; i >= 0; i-- {
		p.close[i]()
	}
}

// Start connects to the store, to Kubernetes and, when withAPI is set, to Agent Substrate's API.
func Start(ctx context.Context, o Options, withAPI bool, logger *slog.Logger) (*Process, error) {
	dsn := os.Getenv(postgresDSNEnv)
	if dsn == "" {
		return nil, errors.New(postgresDSNEnv + " is not set")
	}
	if o.Config.ReplicaID == "" {
		return nil, errors.New("--replica-id is required")
	}
	router, err := url.Parse(o.Router)
	if err != nil || router.Scheme != "https" || router.Host == "" {
		return nil, fmt.Errorf("--substrate-router %q must be an https URL", o.Router)
	}
	o.Config.Router = router
	issuer, err := url.Parse(o.Issuer)
	if err != nil || issuer.Scheme != "https" || issuer.Host == "" {
		return nil, fmt.Errorf("--actor-token-issuer %q must be an https URL", o.Issuer)
	}

	p := &Process{}
	db, err := store.Open(ctx, dsn)
	if err != nil {
		return nil, err
	}
	p.close = append(p.close, db.Close)

	var ate runtime.Substrate
	if withAPI {
		client, err := substrate.Dial(o.Substrate)
		if err != nil {
			p.Close()
			return nil, err
		}
		p.close = append(p.close, func() { _ = client.Close() })
		ate = client
	}

	kubeConfig, err := rest.InClusterConfig()
	if err != nil {
		p.Close()
		return nil, err
	}
	// The client's default of 5 calls a second is too few when many components sign in after a restart.
	kubeConfig.QPS, kubeConfig.Burst = 50, 100
	kube, err := kubernetes.NewForConfig(kubeConfig)
	if err != nil {
		p.Close()
		return nil, err
	}
	p.Kube = kube
	pods, err := runtime.NewPods(kube)
	if err != nil {
		p.Close()
		return nil, err
	}
	callers, err := runtime.NewCallerTokens(kube.AuthenticationV1().TokenReviews(), pods, o.ComponentAudience, logger)
	if err != nil {
		p.Close()
		return nil, err
	}
	go pods.Run(ctx)

	routerTLS, err := substrate.TLSConfig(o.Substrate.CAFile, o.Substrate.ClientCertFile, router.Hostname())
	if err != nil {
		p.Close()
		return nil, err
	}
	issuerTLS, err := substrate.TLSConfig(o.Substrate.CAFile, "", issuer.Hostname())
	if err != nil {
		p.Close()
		return nil, err
	}
	tokens := runtime.NewTokenVerifier(o.Issuer, &http.Client{
		Timeout:   15 * time.Second,
		Transport: &http.Transport{TLSClientConfig: issuerTLS},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	})
	p.Runtime = runtime.New(o.Config, db, ate, pods, callers, tokens,
		routerTransport(routerTLS, true), routerTransport(routerTLS, false), logger)
	return p, nil
}

// Calls that switch protocols, such as WebSocket, need HTTP/1.1.
func routerTransport(base *tls.Config, http2 bool) *http.Transport {
	t := &http.Transport{
		// Without a dial timeout a router that is down holds every call until its caller gives up.
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:     base.Clone(),
		ForceAttemptHTTP2:   http2,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	if !http2 {
		t.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	}
	return t
}

// CallerServer serves components and agents, over HTTP/1.1 and cleartext HTTP/2.
func CallerServer(addr string, handler http.Handler) *http.Server {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		Protocols:         protocols,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
}

func HealthServer(addr string, rt *runtime.Runtime) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := rt.Ready(r.Context()); err != nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	return &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
}

// Serve runs the servers until one fails or ctx ends, then drains each by itself.
func Serve(ctx context.Context, servers ...*http.Server) error {
	errs := make(chan error, len(servers))
	for _, server := range servers {
		go func() {
			if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				errs <- err
			}
		}()
	}
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var draining sync.WaitGroup
	for _, server := range servers {
		draining.Add(1)
		go func() {
			defer draining.Done()
			_ = server.Shutdown(shutdown)
		}()
	}
	draining.Wait()
	return nil
}
