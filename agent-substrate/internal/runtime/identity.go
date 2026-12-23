// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package runtime

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"

	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/labels"
)

const (
	// Live lookups go to the API server, so all callers share a budget.
	liveLookupsPerSecond = 5
	liveLookupBurst      = 10
	liveLookupTimeout    = 5 * time.Second
)

var (
	// errNotSynced is returned until the pod cache has its first full list.
	errNotSynced     = errors.New("pod cache has not synced")
	errUnknownCaller = errors.New("the token's pod does not exist")
)

// Pod is what the runtime knows about a caller's pod.
type Pod struct {
	Namespace      string
	Name           string
	UID            string
	ServiceAccount string
	Labels         map[string]string
}

// component reads either label, since a release line's pods carry their own.
func (p *Pod) component() string {
	if uid := p.Labels[labels.LabelKeyComponentUID]; uid != "" {
		return uid
	}
	return p.Labels[labels.LabelKeyReleaseLineComponentUID]
}

// Pods finds the pod a ServiceAccount token is bound to.
type Pods struct {
	client   kubernetes.Interface
	informer cache.SharedIndexInformer
	limiter  *rate.Limiter
}

func NewPods(client kubernetes.Interface) (*Pods, error) {
	factory := informers.NewSharedInformerFactory(client, 0)
	informer := factory.Core().V1().Pods().Informer()
	if err := informer.SetTransform(stripPod); err != nil {
		return nil, err
	}
	return &Pods{
		client:   client,
		informer: informer,
		limiter:  rate.NewLimiter(liveLookupsPerSecond, liveLookupBurst),
	}, nil
}

func (p *Pods) Run(ctx context.Context) {
	p.informer.RunWithContext(ctx)
}

func (p *Pods) Synced() bool {
	return p.informer.HasSynced()
}

// stripPod keeps only what identity needs, since the cache holds every pod.
func stripPod(obj any) (any, error) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return obj, nil
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       pod.Namespace,
			Name:            pod.Name,
			UID:             pod.UID,
			Labels:          pod.Labels,
			ResourceVersion: pod.ResourceVersion,
		},
		Spec: corev1.PodSpec{ServiceAccountName: pod.Spec.ServiceAccountName},
	}, nil
}

func (p *Pods) ByName(ctx context.Context, namespace, name, uid string) (*Pod, error) {
	if obj, ok, err := p.informer.GetIndexer().GetByKey(namespace + "/" + name); err == nil && ok {
		if pod := obj.(*corev1.Pod); string(pod.UID) == uid {
			return podOf(pod), nil
		}
	}
	if !p.limiter.Allow() {
		return nil, errors.New("too many pod lookups are in progress")
	}
	ctx, cancel := context.WithTimeout(ctx, liveLookupTimeout)
	defer cancel()
	pod, err := p.client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || (err == nil && string(pod.UID) != uid) {
		return nil, errUnknownCaller
	}
	if err != nil {
		return nil, fmt.Errorf("look up caller pod: %w", err)
	}
	return podOf(pod), nil
}

func podOf(pod *corev1.Pod) *Pod {
	return &Pod{Namespace: pod.Namespace, Name: pod.Name, UID: string(pod.UID),
		ServiceAccount: pod.Spec.ServiceAccountName, Labels: pod.Labels}
}
