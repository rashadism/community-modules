// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

// Package controller reconciles AteTemplates into Agent Substrate atespaces and actor templates.
package controller

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	atev1alpha1 "github.com/openriti-platform/ecosystem-modules/agent-substrate/api/v1alpha1"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/labels"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/store"
	"github.com/openriti-platform/ecosystem-modules/agent-substrate/internal/substrate"
)

const (
	finalizer  = "ate.openriti.dev/cleanup"
	fieldOwner = "runtime-controller"

	// apiRole lets runtime-api manage actors and their egress policies.
	apiRole = "editor"

	pollInterval     = 3 * time.Second
	maxBuildAttempts = 3
	// buildDeadline is how long a revision's first start may take.
	buildDeadline = 15 * time.Minute
	// resyncInterval is how often a ready agent is checked for a grant or template that was removed.
	resyncInterval = 5 * time.Minute

	maxConcurrentReconciles = 4
)

type Substrate interface {
	EnsureAtespace(ctx context.Context, name string) error
	DeleteAtespace(ctx context.Context, name string) error
	EnsureAtespaceRole(ctx context.Context, atespace, role string, members []string) error
	GetActorTemplate(ctx context.Context, atespace, name string) (*ateapi.ActorTemplate, error)
	CreateActorTemplate(ctx context.Context, template *ateapi.ActorTemplate) (*ateapi.ActorTemplate, error)
	DeleteActorTemplate(ctx context.Context, atespace, name string) error
	DeleteActor(ctx context.Context, atespace, name string) error
}

type Store interface {
	AtespaceFor(ctx context.Context, namespaceUID string) (string, error)
	RecordAtespace(ctx context.Context, namespaceUID, namespace, atespace string) (string, error)
	DeleteAtespace(ctx context.Context, namespaceUID string) error
	AtespacesOf(ctx context.Context, namespace string) ([]store.Atespace, error)
	UpsertAgent(ctx context.Context, a store.Agent) error
	CountAgentsIn(ctx context.Context, atespace string) (int, error)
	MarkAgentDeleting(ctx context.Context, uid string) error
	DeleteAgent(ctx context.Context, uid string) error
	SetReadyRevision(ctx context.Context, agentUID, revision string) error
	Revisions(ctx context.Context, agentUID string) ([]*store.Revision, error)
	EnsureRevision(ctx context.Context, r store.Revision) (*store.Revision, error)
	UpdateRevision(ctx context.Context, agentUID, revision string, state store.RevisionState,
		actorTemplateUID, message string, attempts int) error
	MarkRevisionsDeleting(ctx context.Context, agentUID string) error
	Sessions(ctx context.Context, agentUID string) ([]*store.Session, error)
	SetState(ctx context.Context, id string, state store.SessionState, message string) error
}

type Reconciler struct {
	client.Client
	APIReader client.Reader
	Store     Store
	Substrate Substrate
	Grants    GrantConfig
	// APIPrincipal is the identity runtime-api signs in to Substrate with.
	APIPrincipal  string
	ClusterDomain string
	// Owners are the kinds of thing an AteTemplate can belong to.
	Owners []Owner
	// Collectors are the telemetry hosts a session may be let out to.
	Collectors []string
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var obj atev1alpha1.AteTemplate
	if err := r.Get(ctx, req.NamespacedName, &obj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !obj.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &obj)
	}
	if controllerutil.AddFinalizer(&obj, finalizer) {
		return ctrl.Result{}, r.Update(ctx, &obj)
	}

	var ns corev1.Namespace
	if err := r.Get(ctx, types.NamespacedName{Name: obj.Namespace}, &ns); err != nil {
		return ctrl.Result{}, err
	}
	atespace, err := r.ensureAtespace(ctx, &ns)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("ensure atespace: %w", err)
	}
	if selector := grantSelector(&ns); selector != nil {
		if err := r.ensureGrant(ctx, atespace, obj.Namespace, selector); err != nil {
			return ctrl.Result{}, err
		}
	}

	template, err := buildActorTemplate(&obj, atespace)
	if err == nil {
		err = validateEgress(&obj.Spec, r.ClusterDomain)
	}
	var spec store.RevisionSpec
	if err == nil {
		spec, err = revisionSpec(&obj.Spec, r.Collectors)
	}
	if err != nil {
		return ctrl.Result{RequeueAfter: resyncInterval},
			r.setStatus(ctx, &obj, "", metav1.ConditionFalse, atev1alpha1.ReasonInvalidSpec, err.Error())
	}
	prefix, owner := ownerOf(r.Owners, &obj)
	revision, err := revisionOf(obj.UID, prefix+"-"+owner, template, spec)
	if err != nil {
		return ctrl.Result{}, err
	}
	template.Metadata.Name = actorTemplateName(prefix, owner, revision)

	hosts, err := r.hosts(ctx, &obj)
	if err != nil {
		return ctrl.Result{}, err
	}
	agent := store.Agent{
		UID:            string(obj.UID),
		Namespace:      obj.Namespace,
		Name:           obj.Name,
		Atespace:       atespace,
		ComponentUID:   obj.Labels[labels.LabelKeyComponentUID],
		ProjectUID:     obj.Labels[labels.LabelKeyProjectUID],
		EnvironmentUID: obj.Labels[labels.LabelKeyEnvironmentUID],
		Scope: store.Scope{
			Namespace:   obj.Labels[labels.LabelKeyNamespaceName],
			Project:     obj.Labels[labels.LabelKeyProjectName],
			Component:   obj.Labels[labels.LabelKeyComponentName],
			Environment: obj.Labels[labels.LabelKeyEnvironmentName],
		},
		Hosts: hosts,
	}
	if err := r.Store.UpsertAgent(ctx, agent); err != nil {
		return ctrl.Result{}, err
	}
	row, err := r.Store.EnsureRevision(ctx, store.Revision{
		AgentUID: agent.UID, Revision: revision, ActorTemplate: template.Metadata.Name, Spec: spec,
	})
	if err != nil {
		return ctrl.Result{}, err
	}

	switch row.State {
	case store.RevisionReady:
		// Without its template no session of the revision can start, whatever the row says.
		if _, err := r.Substrate.GetActorTemplate(ctx, atespace, template.Metadata.Name); substrate.IsNotFound(err) {
			if err := r.Store.UpdateRevision(ctx, agent.UID, revision, store.RevisionBuilding, "",
				"The actor template was removed", 0); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{Requeue: true}, nil
		} else if err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Store.SetReadyRevision(ctx, agent.UID, revision); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: resyncInterval}, r.setStatus(ctx, &obj, revision, metav1.ConditionTrue,
			atev1alpha1.ReasonReady, "Sessions start on revision "+revision)
	case store.RevisionFailed:
		return ctrl.Result{RequeueAfter: resyncInterval},
			r.setStatus(ctx, &obj, revision, metav1.ConditionFalse, atev1alpha1.ReasonBuildFailed, row.Message)
	}
	return r.build(ctx, &obj, template, row)
}

// build creates the revision's actor template and follows its golden snapshot.
func (r *Reconciler) build(ctx context.Context, obj *atev1alpha1.AteTemplate, template *ateapi.ActorTemplate,
	row *store.Revision) (ctrl.Result, error) {
	atespace, name := template.Metadata.Atespace, template.Metadata.Name
	current, err := r.Substrate.GetActorTemplate(ctx, atespace, name)
	if substrate.IsNotFound(err) {
		current, err = r.Substrate.CreateActorTemplate(ctx, template)
		if substrate.IsAlreadyExists(err) {
			current, err = r.Substrate.GetActorTemplate(ctx, atespace, name)
		}
		if substrate.IsInvalid(err) {
			if err := r.Store.UpdateRevision(ctx, row.AgentUID, row.Revision, store.RevisionFailed, "",
				err.Error(), row.Attempts); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: resyncInterval},
				r.setStatus(ctx, obj, row.Revision, metav1.ConditionFalse, atev1alpha1.ReasonBuildFailed, err.Error())
		}
	}
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("actor template %s/%s: %w", atespace, name, err)
	}

	golden := current.GetStatus().GetGoldenSnapshotStatus()
	uid := current.GetMetadata().GetUid()
	// A template made again after a failure or a removal gets the full time.
	started := row.CreatedAt
	if created := current.GetMetadata().GetCreateTime(); created.IsValid() {
		started = created.AsTime()
	}
	if golden.GetGoldenTag().GetName() == "" && golden.GetErrorMessage() == "" && time.Since(started) > buildDeadline {
		message := fmt.Sprintf("The first start did not finish within %s", buildDeadline)
		if err := r.Store.UpdateRevision(ctx, row.AgentUID, row.Revision, store.RevisionFailed, uid, message,
			row.Attempts); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: resyncInterval},
			r.setStatus(ctx, obj, row.Revision, metav1.ConditionFalse, atev1alpha1.ReasonBuildFailed, message)
	}
	switch {
	case golden.GetGoldenTag().GetName() != "":
		if err := r.Store.UpdateRevision(ctx, row.AgentUID, row.Revision, store.RevisionReady, uid, "",
			row.Attempts); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Store.SetReadyRevision(ctx, row.AgentUID, row.Revision); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: resyncInterval}, r.setStatus(ctx, obj, row.Revision, metav1.ConditionTrue,
			atev1alpha1.ReasonReady, "Sessions start on revision "+row.Revision)

	case golden.GetErrorMessage() != "":
		// A failed golden snapshot is final for its template, so a retry needs a new one.
		attempts := row.Attempts + 1
		message := "First start failed: " + golden.GetErrorMessage()
		if attempts >= maxBuildAttempts {
			if err := r.Store.UpdateRevision(ctx, row.AgentUID, row.Revision, store.RevisionFailed, uid,
				message, attempts); err != nil {
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: resyncInterval},
				r.setStatus(ctx, obj, row.Revision, metav1.ConditionFalse, atev1alpha1.ReasonBuildFailed, message)
		}
		if err := r.Substrate.DeleteActorTemplate(ctx, atespace, name); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Store.UpdateRevision(ctx, row.AgentUID, row.Revision, store.RevisionBuilding, "",
			message, attempts); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.setStatus(ctx, obj, row.Revision, metav1.ConditionFalse, atev1alpha1.ReasonProgressing,
		"Building revision "+row.Revision); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: pollInterval}, nil
}

func (r *Reconciler) ensureAtespace(ctx context.Context, ns *corev1.Namespace) (string, error) {
	atespace, err := r.Store.AtespaceFor(ctx, string(ns.UID))
	if errors.Is(err, store.ErrNotFound) {
		atespace, err = r.Store.RecordAtespace(ctx, string(ns.UID), ns.Name, atespaceName(ns.Name, ns.UID))
	}
	if err != nil {
		return "", err
	}
	if err := r.Substrate.EnsureAtespace(ctx, atespace); err != nil {
		return "", err
	}
	return atespace, r.Substrate.EnsureAtespaceRole(ctx, atespace, apiRole, []string{"user:" + r.APIPrincipal})
}

// grantSelector picks out the Secrets OpenRiti rendered for the project environment.
func grantSelector(ns *corev1.Namespace) map[string]string {
	project, environment := ns.Labels[labels.LabelKeyProjectUID], ns.Labels[labels.LabelKeyEnvironmentUID]
	if project == "" || environment == "" {
		return nil
	}
	return map[string]string{labels.LabelKeyProjectUID: project, labels.LabelKeyEnvironmentUID: environment}
}

// hosts returns the alias Services the component renders, as "<service>.<namespace>".
func (r *Reconciler) hosts(ctx context.Context, obj *atev1alpha1.AteTemplate) ([]string, error) {
	component := obj.Labels[labels.LabelKeyComponentUID]
	if component == "" {
		return nil, nil
	}
	var services corev1.ServiceList
	if err := r.List(ctx, &services, client.InNamespace(obj.Namespace),
		client.MatchingLabels{labels.LabelKeyComponentUID: component}); err != nil {
		return nil, err
	}
	var hosts []string
	for i := range services.Items {
		svc := &services.Items[i]
		if svc.Spec.Type == corev1.ServiceTypeExternalName && sameRelease(obj, svc) {
			hosts = append(hosts, svc.Name+"."+svc.Namespace)
		}
	}
	sort.Strings(hosts)
	return hosts, nil
}

// sameRelease keeps two release lines of a component from claiming each other's Service.
func sameRelease(obj *atev1alpha1.AteTemplate, svc *corev1.Service) bool {
	return obj.Labels[labels.LabelKeyRenderedReleaseUID] == svc.Labels[labels.LabelKeyRenderedReleaseUID]
}

func (r *Reconciler) setStatus(ctx context.Context, obj *atev1alpha1.AteTemplate, revision string,
	status metav1.ConditionStatus, reason, message string) error {
	before := obj.Status.DeepCopy()
	obj.Status.ObservedGeneration = obj.Generation
	obj.Status.DesiredRevision = revision
	if status == metav1.ConditionTrue {
		obj.Status.LatestSuccessfulRevision = revision
	}
	meta.SetStatusCondition(&obj.Status.Conditions, metav1.Condition{
		Type: atev1alpha1.ConditionReady, Status: status, Reason: reason, Message: message,
		ObservedGeneration: obj.Generation,
	})
	if equalStatus(before, &obj.Status) {
		return nil
	}
	return r.Status().Update(ctx, obj)
}

func equalStatus(a, b *atev1alpha1.AteTemplateStatus) bool {
	if a.ObservedGeneration != b.ObservedGeneration || a.DesiredRevision != b.DesiredRevision ||
		a.LatestSuccessfulRevision != b.LatestSuccessfulRevision || len(a.Conditions) != len(b.Conditions) {
		return false
	}
	for i := range a.Conditions {
		x, y := a.Conditions[i], b.Conditions[i]
		if x.Type != y.Type || x.Status != y.Status || x.Reason != y.Reason || x.Message != y.Message ||
			x.ObservedGeneration != y.ObservedGeneration {
			return false
		}
	}
	return true
}

// finalize deletes an agent's sessions, then its actor templates, then its rows.
func (r *Reconciler) finalize(ctx context.Context, obj *atev1alpha1.AteTemplate) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(obj, finalizer) {
		return ctrl.Result{}, nil
	}
	uid := string(obj.UID)

	if err := r.Store.MarkAgentDeleting(ctx, uid); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Store.MarkRevisionsDeleting(ctx, uid); err != nil {
		return ctrl.Result{}, err
	}
	sessions, err := r.Store.Sessions(ctx, uid)
	if err != nil {
		return ctrl.Result{}, err
	}
	for _, s := range sessions {
		// A session runtime-api is working on is left to it, or a create in progress would leave its actor behind.
		if s.Claimed {
			return ctrl.Result{RequeueAfter: pollInterval}, nil
		}
	}
	for _, s := range sessions {
		if err := r.Substrate.DeleteActor(ctx, s.Atespace, s.ID); err != nil {
			return ctrl.Result{}, fmt.Errorf("delete actor %s/%s: %w", s.Atespace, s.ID, err)
		}
		if err := r.Store.SetState(ctx, s.ID, store.SessionDeleted, "Agent deleted"); err != nil {
			return ctrl.Result{}, err
		}
	}

	var ns corev1.Namespace
	if err := r.Get(ctx, types.NamespacedName{Name: obj.Namespace}, &ns); err != nil {
		return ctrl.Result{}, err
	}
	atespace, err := r.Store.AtespaceFor(ctx, string(ns.UID))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return ctrl.Result{}, err
	}
	if atespace != "" {
		revisions, err := r.Store.Revisions(ctx, uid)
		if err != nil {
			return ctrl.Result{}, err
		}
		for _, rev := range revisions {
			if err := r.Substrate.DeleteActorTemplate(ctx, atespace, rev.ActorTemplate); err != nil {
				return ctrl.Result{}, fmt.Errorf("delete actor template %s/%s: %w", atespace, rev.ActorTemplate, err)
			}
		}
	}
	if err := r.Store.DeleteAgent(ctx, uid); err != nil {
		return ctrl.Result{}, err
	}

	if done, err := r.removeAtespaces(ctx, obj.Namespace); err != nil {
		return ctrl.Result{}, err
	} else if !done {
		return ctrl.Result{RequeueAfter: pollInterval}, nil
	}

	controllerutil.RemoveFinalizer(obj, finalizer)
	return ctrl.Result{}, client.IgnoreNotFound(r.Update(ctx, obj))
}

// removeAtespaces reports false while Substrate is still emptying an atespace.
func (r *Reconciler) removeAtespaces(ctx context.Context, namespace string) (bool, error) {
	recorded, err := r.Store.AtespacesOf(ctx, namespace)
	if err != nil || len(recorded) == 0 {
		return true, err
	}
	var ns corev1.Namespace
	err = r.Get(ctx, types.NamespacedName{Name: namespace}, &ns)
	if client.IgnoreNotFound(err) != nil {
		return false, err
	}
	live := err == nil && ns.DeletionTimestamp.IsZero()
	for _, a := range recorded {
		if live && a.NamespaceUID == string(ns.UID) {
			continue
		}
		agents, err := r.Store.CountAgentsIn(ctx, a.Atespace)
		if err != nil {
			return false, err
		}
		if agents > 0 {
			continue
		}
		if err := r.removeGrant(ctx, a.Atespace); err != nil {
			return false, err
		}
		if err := r.Substrate.DeleteAtespace(ctx, a.Atespace); err != nil {
			if substrate.IsRefused(err) {
				log.FromContext(ctx).Info("Atespace is still emptying", "atespace", a.Atespace)
				return false, nil
			}
			return false, fmt.Errorf("delete atespace %s: %w", a.Atespace, err)
		}
		if err := r.Store.DeleteAtespace(ctx, a.NamespaceUID); err != nil {
			return false, err
		}
	}
	return true, nil
}

// NamespaceReconciler removes a project environment's atespaces once its namespace is deleted.
type NamespaceReconciler struct {
	*Reconciler
}

func (r *NamespaceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	done, err := r.removeAtespaces(ctx, req.Name)
	if err != nil || done {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: pollInterval}, nil
}

func (r *NamespaceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	going := predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return !e.Object.GetDeletionTimestamp().IsZero() },
		UpdateFunc:  func(e event.UpdateEvent) bool { return !e.ObjectNew.GetDeletionTimestamp().IsZero() },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1.Namespace{}, builder.WithPredicates(going)).
		Named("atespace-cleanup").
		Complete(r)
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&atev1alpha1.AteTemplate{}).
		Watches(&corev1.Service{}, handler.EnqueueRequestsFromMapFunc(r.templatesForService)).
		WithOptions(controller.Options{MaxConcurrentReconciles: maxConcurrentReconciles}).
		Named("atetemplate").
		Complete(r)
}

// templatesForService finds the AteTemplates a Service may be an alias of.
func (r *Reconciler) templatesForService(ctx context.Context, obj client.Object) []reconcile.Request {
	component := obj.GetLabels()[labels.LabelKeyComponentUID]
	if component == "" {
		return nil
	}
	var templates atev1alpha1.AteTemplateList
	if err := r.List(ctx, &templates, client.InNamespace(obj.GetNamespace()),
		client.MatchingLabels{labels.LabelKeyComponentUID: component}); err != nil {
		log.FromContext(ctx).Error(err, "List AteTemplates for a Service", "service", client.ObjectKeyFromObject(obj))
		return nil
	}
	requests := make([]reconcile.Request, 0, len(templates.Items))
	for i := range templates.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&templates.Items[i])})
	}
	return requests
}
