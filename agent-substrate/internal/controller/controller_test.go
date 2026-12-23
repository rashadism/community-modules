// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	atev1alpha1 "github.com/openriti-platform/ecosystem-modules/agent-substrate/api/v1alpha1"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/labels"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/store"
)

func sampleTemplate() *atev1alpha1.AteTemplate {
	return &atev1alpha1.AteTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "notes", Namespace: "dp-acme-shop-dev-1234"},
		Spec: atev1alpha1.AteTemplateSpec{
			Image:      "registry.example.com/notes@sha256:" + strings.Repeat("a", 64),
			Env:        []atev1alpha1.EnvVar{{Name: "GREETING", Value: "hi"}},
			ReadyProbe: &atev1alpha1.HTTPProbe{Path: "/readyz"},
			Resources:  atev1alpha1.Resources{CPU: "250m", Memory: "256Mi"},
			State:      atev1alpha1.State{Level: atev1alpha1.StateLevelFiles, Path: "/workspace"},
			Sleep:      atev1alpha1.Sleep{Trigger: atev1alpha1.SleepTriggerIdle, IdleAfter: "10m", MaxBusy: "1h"},
		},
	}
}

func TestBuildActorTemplate(t *testing.T) {
	obj := sampleTemplate()
	tpl, err := buildActorTemplate(obj, "atespace-1")
	require.NoError(t, err)

	assert.Equal(t, "atespace-1", tpl.GetMetadata().GetAtespace())
	assert.Equal(t, map[string]string{PoolLabel: obj.Namespace}, tpl.GetWorkerSelector().GetMatchLabels(),
		"sessions run only on the project environment's own pool")
	assert.Equal(t, int64(250), tpl.GetResources().GetLimits().GetCpuMillicores())
	assert.Equal(t, int64(256<<20), tpl.GetResources().GetLimits().GetMemoryBytes())
	assert.Equal(t, ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES, tpl.GetSnapshotConfig().GetPreferredFidelity())
	assert.Equal(t, ateapi.GoldenSnapshotMode_GOLDEN_SNAPSHOT_MODE_ENABLED,
		tpl.GetSnapshotConfig().GetGoldenSnapshotConfig().GetMode())

	c := tpl.GetContainers()[0]
	assert.Equal(t, "/readyz", c.GetWakeupProbe().GetHttpGet().GetPath())
	assert.Equal(t, int32(80), c.GetWakeupProbe().GetHttpGet().GetPort())
	assert.Equal(t, "/workspace", c.GetVolumeMounts()[0].GetMountPath())
	env := map[string]string{}
	for _, e := range c.GetEnv() {
		env[e.GetName()] = e.GetValue()
	}
	assert.Equal(t, "hi", env["GREETING"])
	assert.Equal(t, trustMount+"/"+trustFile, env["SSL_CERT_FILE"])
	assert.LessOrEqual(t, len(c.GetEnv()), 32)
}

func TestStateLevelSetsWhatASnapshotKeeps(t *testing.T) {
	for level, want := range map[atev1alpha1.StateLevel]ateapi.SnapshotFidelity{
		"":                           ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES,
		atev1alpha1.StateLevelFiles:  ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES,
		atev1alpha1.StateLevelRootFS: ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_ROOTFS,
		atev1alpha1.StateLevelMemory: ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY,
	} {
		t.Run(string(level), func(t *testing.T) {
			obj := sampleTemplate()
			obj.Spec.State.Level = level
			tpl, err := buildActorTemplate(obj, "atespace-1")
			require.NoError(t, err)

			assert.Equal(t, want, tpl.GetSnapshotConfig().GetPreferredFidelity())
			assert.Equal(t, ateapi.GoldenSnapshotMode_GOLDEN_SNAPSHOT_MODE_ENABLED,
				tpl.GetSnapshotConfig().GetGoldenSnapshotConfig().GetMode())
			assert.Equal(t, "/workspace", tpl.GetContainers()[0].GetVolumeMounts()[0].GetMountPath(),
				"a memory restore can fall back to a new process, which has only its files")
		})
	}
}

func TestBuildActorTemplateRejectsPlatformEnv(t *testing.T) {
	obj := sampleTemplate()
	obj.Spec.Env = append(obj.Spec.Env, atev1alpha1.EnvVar{Name: "SSL_CERT_FILE", Value: "/tmp/mine.pem"})
	_, err := buildActorTemplate(obj, "atespace-1")
	assert.ErrorContains(t, err, "SSL_CERT_FILE")
}

func TestRevisionChangesWithTheSpec(t *testing.T) {
	revisionFor := func(uid types.UID, mutate func(*atev1alpha1.AteTemplate)) string {
		obj := sampleTemplate()
		if mutate != nil {
			mutate(obj)
		}
		tpl, err := buildActorTemplate(obj, "atespace-1")
		require.NoError(t, err)
		spec, err := revisionSpec(&obj.Spec, nil)
		require.NoError(t, err)
		rev, err := revisionOf(uid, "comp-owner-1", tpl, spec)
		require.NoError(t, err)
		return rev
	}
	revision := func(mutate func(*atev1alpha1.AteTemplate)) string { return revisionFor("uid-1", mutate) }
	base := revision(nil)
	assert.Equal(t, base, revision(nil), "the same spec gives the same revision")
	assert.Regexp(t, `^r-[0-9a-f]{16}$`, base)
	assert.NotEqual(t, base, revisionFor("uid-2", nil), "two AteTemplates never share a revision")

	changes := map[string]func(*atev1alpha1.AteTemplate){
		"image": func(o *atev1alpha1.AteTemplate) {
			o.Spec.Image = "registry.example.com/notes@sha256:" + strings.Repeat("b", 64)
		},
		"env":     func(o *atev1alpha1.AteTemplate) { o.Spec.Env[0].Value = "bye" },
		"egress":  func(o *atev1alpha1.AteTemplate) { o.Spec.Egress = []atev1alpha1.EgressRule{{Host: "api.example.com"}} },
		"sleep":   func(o *atev1alpha1.AteTemplate) { o.Spec.Sleep.IdleAfter = "1m" },
		"memory":  func(o *atev1alpha1.AteTemplate) { o.Spec.Resources.Memory = "512Mi" },
		"state":   func(o *atev1alpha1.AteTemplate) { o.Spec.State.Path = "/data" },
		"rootfs":  func(o *atev1alpha1.AteTemplate) { o.Spec.State.Level = atev1alpha1.StateLevelRootFS },
		"level":   func(o *atev1alpha1.AteTemplate) { o.Spec.State.Level = atev1alpha1.StateLevelMemory },
		"command": func(o *atev1alpha1.AteTemplate) { o.Spec.Command = []string{"/bin/agent"} },
	}
	seen := map[string]string{base: "base"}
	for name, mutate := range changes {
		rev := revision(mutate)
		assert.NotContains(t, seen, rev, "%s must make a new revision", name)
		seen[rev] = name
	}
}

func TestNames(t *testing.T) {
	uid := types.UID("9054dd92-fa11-4c2e-8f5d-0123456789ab")
	short := atespaceName("dp-default-shop-dev-aa8290b6", uid)
	assert.Equal(t, "dp-default-shop-dev-aa8290b6-9054dd92fa", short)

	long := atespaceName(strings.Repeat("n", 63), uid)
	assert.Len(t, long, maxNameLength)
	assert.True(t, strings.HasSuffix(long, "-9054dd92fa"))

	assert.NotEqual(t, atespaceName("ns", uid), atespaceName("ns", "1111dd92-fa11-4c2e-8f5d-0123456789ab"),
		"a namespace made again gets a new atespace")

	name := actorTemplateName("longest", "ba6b5f1e-872f-45c2-8bda-b3a486a97e54", "r-61d9737f9a0e39be")
	assert.Equal(t, "longest-ba6b5f1e-872f-45c2-8bda-b3a486a97e54-r-61d9737f9a0e39be", name)
	assert.Len(t, name, maxNameLength, "the longest prefix allowed still fits")
}

func TestOwners(t *testing.T) {
	owners, err := LoadOwners("")
	require.NoError(t, err)
	require.Equal(t, []Owner{
		{Prefix: "comp", Label: "openriti.dev/component-uid"},
		{Prefix: "res", Label: "openriti.dev/resource-uid"},
	}, owners)

	const component, resource = "ba6b5f1e-872f-45c2-8bda-b3a486a97e54", "0c0ffee0-872f-45c2-8bda-b3a486a97e54"
	of := func(labels map[string]string) string {
		obj := &atev1alpha1.AteTemplate{ObjectMeta: metav1.ObjectMeta{UID: "own-uid", Labels: labels}}
		prefix, uid := ownerOf(owners, obj)
		return prefix + "-" + uid
	}
	assert.Equal(t, "comp-"+component, of(map[string]string{"openriti.dev/component-uid": component}))
	assert.Equal(t, "res-"+resource, of(map[string]string{"openriti.dev/resource-uid": resource}))
	assert.Equal(t, "comp-"+component, of(map[string]string{
		"openriti.dev/resource-uid": resource, "openriti.dev/component-uid": component}), "the first entry wins")
	assert.Equal(t, "ate-own-uid", of(nil), "an AteTemplate that belongs to nothing is named after itself")
	assert.Equal(t, "ate-own-uid", of(map[string]string{"openriti.dev/component-uid": "not-a-uid"}))

	write := func(body string) string {
		path := filepath.Join(t.TempDir(), "owners.yaml")
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		return path
	}
	owners, err = LoadOwners(write("owners:\n- {prefix: agent, label: openriti.dev/agent-uid}\n"))
	require.NoError(t, err)
	assert.Equal(t, []Owner{{Prefix: "agent", Label: "openriti.dev/agent-uid"}}, owners)
	for name, body := range map[string]string{
		"a prefix too long for the name": "owners:\n- {prefix: component, label: a/b}\n",
		"the prefix kept for no owner":   "owners:\n- {prefix: ate, label: a/b}\n",
		"a prefix used twice":            "owners:\n- {prefix: x, label: a/b}\n- {prefix: x, label: a/c}\n",
		"a label used twice":             "owners:\n- {prefix: x, label: a/b}\n- {prefix: y, label: a/b}\n",
		"not a label key":                "owners:\n- {prefix: x, label: \"a b\"}\n",
		"an unknown field":               "owners:\n- {prefix: x, label: a/b, kind: z}\n",
	} {
		_, err := LoadOwners(write(body))
		assert.Error(t, err, name)
	}
	_, err = LoadOwners(filepath.Join(t.TempDir(), "missing.yaml"))
	assert.Error(t, err)
}

func TestGrants(t *testing.T) {
	scheme := clientgoscheme.Scheme
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ate-system", Name: "policy"},
		Data: map[string]string{"namespace-policy.yaml": `policies:
- atespace: someone-elses
  allowedNamespaces: [their-secrets]
`},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cm).Build()
	r := &Reconciler{Client: c, APIReader: c, Grants: GrantConfig{Namespace: "ate-system", Name: "policy", Key: "namespace-policy.yaml"}}
	ctx := context.Background()
	read := func() []map[string]any {
		var got corev1.ConfigMap
		require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cm), &got))
		var file struct {
			Policies []map[string]any `json:"policies"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(got.Data["namespace-policy.yaml"]), &file))
		return file.Policies
	}

	labels := map[string]string{"openriti.dev/project-uid": "p1", "openriti.dev/environment-uid": "e1"}
	require.NoError(t, r.ensureGrant(ctx, "shop-dev-aaaa", "shop-dev", labels))
	require.NoError(t, r.ensureGrant(ctx, "shop-dev-aaaa", "shop-dev", labels))
	policies := read()
	require.Len(t, policies, 2)
	assert.Equal(t, "someone-elses", policies[0]["atespace"], "entries the controller does not own are kept")
	assert.Equal(t, "shop-dev-aaaa", policies[1]["atespace"])
	assert.Equal(t, []any{"shop-dev"}, policies[1]["allowedNamespaces"])
	assert.Equal(t, map[string]any{"matchLabels": map[string]any{
		"openriti.dev/project-uid": "p1", "openriti.dev/environment-uid": "e1"}}, policies[1]["secretSelector"])

	// A second, wider entry for the same atespace does not survive.
	var widened corev1.ConfigMap
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(cm), &widened))
	widened.Data["namespace-policy.yaml"] += "- atespace: shop-dev-aaaa\n  allowedNamespaces: [kube-system]\n"
	require.NoError(t, c.Update(ctx, &widened))
	require.NoError(t, r.ensureGrant(ctx, "shop-dev-aaaa", "shop-dev", labels))
	policies = read()
	require.Len(t, policies, 2)
	assert.Equal(t, []any{"shop-dev"}, policies[1]["allowedNamespaces"])

	require.NoError(t, r.removeGrant(ctx, "shop-dev-aaaa"))
	policies = read()
	require.Len(t, policies, 1)
	assert.Equal(t, "someone-elses", policies[0]["atespace"])
}

func TestGrantSelectorNeedsBothLabels(t *testing.T) {
	ns := &corev1.Namespace{}
	assert.Nil(t, grantSelector(ns), "no labels, no grant")
	ns.Labels = map[string]string{"openriti.dev/project-uid": "p1"}
	assert.Nil(t, grantSelector(ns))
	ns.Labels["openriti.dev/environment-uid"] = "e1"
	assert.Len(t, grantSelector(ns), 2)
}

func TestRevisionSpecBounds(t *testing.T) {
	for _, bad := range []atev1alpha1.Sleep{
		{IdleAfter: "banana", MaxBusy: "1h"},
		{IdleAfter: "1s", MaxBusy: "1h"},
		{IdleAfter: "2562047h", MaxBusy: "1h"},
		{IdleAfter: "10m", MaxBusy: "-1h"},
		{IdleAfter: "10m", MaxBusy: "2000000h"},
	} {
		obj := sampleTemplate()
		obj.Spec.Sleep = bad
		_, err := revisionSpec(&obj.Spec, nil)
		assert.Error(t, err, "%+v", bad)
	}
	obj := sampleTemplate()
	obj.Spec.Resources.CPU = "1e1.5"
	_, err := buildActorTemplate(obj, "atespace-1")
	assert.Error(t, err)
}

func TestValidateEgress(t *testing.T) {
	allowed := []string{"api.github.com", "*.example.com", "telemetry.example.co.uk"}
	withHeader := func(header string) *atev1alpha1.AteTemplateSpec {
		return &atev1alpha1.AteTemplateSpec{Egress: []atev1alpha1.EgressRule{{Host: "api.github.com",
			Credential: &atev1alpha1.EgressCredential{Header: header}}}}
	}
	assert.NoError(t, validateEgress(withHeader("Authorization"), "cluster.local"))
	for _, header := range []string{"Host", "X-Actor-Token", "ate-target-actor", "Transfer-Encoding"} {
		assert.Error(t, validateEgress(withHeader(header), "cluster.local"), header)
	}
	refused := []string{
		"payments.bank.svc.cluster.local", "*.bank.svc.cluster.local", "kubernetes.default.svc", "db.internal",
		"printer.local", "cluster.local", "*.com", "metadata.google.internal", "x.cluster.local",
	}
	for _, host := range allowed {
		spec := &atev1alpha1.AteTemplateSpec{Egress: []atev1alpha1.EgressRule{{Host: host}}}
		assert.NoError(t, validateEgress(spec, "cluster.local"), host)
	}
	for _, host := range refused {
		spec := &atev1alpha1.AteTemplateSpec{Egress: []atev1alpha1.EgressRule{{Host: host}}}
		assert.Error(t, validateEgress(spec, "cluster.local"), host)
	}
}

func TestCollectorsAreOnlyTheHostsThePlatformLists(t *testing.T) {
	allowed := []string{"collector.observability.svc.cluster.local"}
	env := []atev1alpha1.EnvVar{
		{Name: "OTEL_EXPORTER_OTLP_ENDPOINT", Value: "http://Collector.observability.svc.cluster.local:4318"},
		{Name: "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", Value: "https://kubernetes.default.svc"},
		{Name: "OTHER_URL", Value: "http://collector.observability.svc.cluster.local:9999"},
	}
	got, err := collectors(env, allowed)
	require.NoError(t, err)
	assert.Equal(t, []store.Collector{{Host: "collector.observability.svc.cluster.local", Port: 4318}}, got)

	got, err = collectors(env, nil)
	require.NoError(t, err)
	assert.Empty(t, got)

	_, err = collectors([]atev1alpha1.EnvVar{{Name: "OTEL_EXPORTER_OTLP_ENDPOINT", Value: "collector:4317"}}, allowed)
	assert.Error(t, err)
}

func TestResourceAttributesPutThePlatformsLast(t *testing.T) {
	got := resourceAttributes("service.name=mine,"+labels.LabelKeyComponentUID+"=forged",
		map[string]string{labels.LabelKeyComponentUID: "comp-1"})
	assert.Equal(t, "service.name=mine,"+labels.LabelKeyComponentUID+"=forged,"+labels.LabelKeyComponentUID+"=comp-1", got)
}
