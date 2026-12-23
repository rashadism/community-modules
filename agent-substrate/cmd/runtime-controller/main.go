// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"flag"
	"os"
	"strings"

	corev1 "k8s.io/api/core/v1"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	atev1alpha1 "github.com/openriti-platform/ecosystem-modules/agent-substrate/api/v1alpha1"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/controller"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/labels"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/store"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/substrate"
)

// postgresDSNEnv holds the connection string, kept off the command line.
const postgresDSNEnv = "RUNTIME_POSTGRES_DSN"

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(atev1alpha1.AddToScheme(scheme))
}

func main() {
	var (
		metricsAddr, probeAddr string
		leaderElect            bool
		api                    substrate.Config
		grants                 controller.GrantConfig
		apiPrincipal           string
		ownersFile             string
		clusterDomain          string
		collectorHosts         string
	)
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "Address the metrics endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "Address the health probes bind to.")
	flag.BoolVar(&leaderElect, "leader-elect", false, "Run one active replica at a time.")
	flag.StringVar(&ownersFile, "owners-file", "",
		"File that lists what an AteTemplate can belong to, in place of the list built in.")
	flag.StringVar(&api.Endpoint, "substrate-api", "api.ate-system.svc:443", "Address of Agent Substrate's API.")
	flag.StringVar(&api.CAFile, "substrate-ca-file", "", "CA bundle Agent Substrate's API certificate is checked against.")
	flag.StringVar(&api.ClientCertFile, "substrate-client-cert-file", "",
		"Pod certificate bundle to sign in to Agent Substrate with.")
	flag.StringVar(&api.TokenFile, "substrate-token-file", "",
		"ServiceAccount token to sign in to Agent Substrate with, in place of a certificate.")
	flag.StringVar(&apiPrincipal, "runtime-api-principal", "",
		"Identity runtime-api signs in to Agent Substrate with. It is made editor of each atespace.")
	flag.StringVar(&clusterDomain, "cluster-domain", "cluster.local", "The cluster's DNS domain.")
	flag.StringVar(&collectorHosts, "trace-collectors", "",
		"Comma-separated hosts a session may send telemetry to when its OTEL_EXPORTER_OTLP_*ENDPOINT names one.")
	flag.StringVar(&grants.Namespace, "grants-configmap-namespace", "ate-system",
		"Namespace of the credential provider's policy ConfigMap.")
	flag.StringVar(&grants.Name, "grants-configmap-name", "k8s-credential-provider-namespace-policy",
		"Name of the credential provider's policy ConfigMap.")
	flag.StringVar(&grants.Key, "grants-configmap-key", "namespace-policy.yaml",
		"Key of the policy file in the ConfigMap.")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	if err := run(metricsAddr, probeAddr, leaderElect, api, grants, apiPrincipal, clusterDomain, ownersFile, collectorHosts); err != nil {
		setupLog.Error(err, "runtime-controller stopped")
		os.Exit(1)
	}
}

func run(metricsAddr, probeAddr string, leaderElect bool, api substrate.Config, grants controller.GrantConfig,
	apiPrincipal, clusterDomain, ownersFile, collectorHosts string) error {
	dsn := os.Getenv(postgresDSNEnv)
	if dsn == "" {
		return errors.New(postgresDSNEnv + " is not set")
	}
	if apiPrincipal == "" {
		return errors.New("--runtime-api-principal is required")
	}
	ctx := ctrl.SetupSignalHandler()

	db, err := store.Open(ctx, dsn)
	if err != nil {
		return err
	}
	defer db.Close()

	ate, err := substrate.Dial(api)
	if err != nil {
		return err
	}
	defer ate.Close()

	// Only Services a component rendered can be an agent's alias.
	rendered, err := k8slabels.NewRequirement(labels.LabelKeyComponentUID, selection.Exists, nil)
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         leaderElect,
		LeaderElectionID:       "runtime-controller.ate.openriti.dev",
		Cache: cache.Options{ByObject: map[client.Object]cache.ByObject{
			&corev1.Service{}: {Label: k8slabels.NewSelector().Add(*rendered)},
		}},
	})
	if err != nil {
		return err
	}
	owners, err := controller.LoadOwners(ownersFile)
	if err != nil {
		return err
	}
	reconciler := &controller.Reconciler{
		Client:        mgr.GetClient(),
		APIReader:     mgr.GetAPIReader(),
		Store:         db,
		Substrate:     ate,
		Grants:        grants,
		APIPrincipal:  apiPrincipal,
		ClusterDomain: clusterDomain,
		Owners:        owners,
		Collectors:    strings.FieldsFunc(strings.ToLower(collectorHosts), func(r rune) bool { return r == ',' }),
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		return err
	}
	if err := (&controller.NamespaceReconciler{Reconciler: reconciler}).SetupWithManager(mgr); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}
	setupLog.Info("Starting runtime-controller")
	return mgr.Start(ctx)
}
