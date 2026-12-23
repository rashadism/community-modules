// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AteTemplateSpec describes one stateful workload in one environment.
type AteTemplateSpec struct {
	// Image is the container image, pinned by digest.
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^[^@\s]+@sha256:[a-f0-9]{64}$`
	Image string `json:"image"`

	// +optional
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=4096
	Command []string `json:"command,omitempty"`

	// +optional
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=4096
	Args []string `json:"args,omitempty"`

	// Env holds literal environment variables. Secret values are injected on egress, never set here.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=24
	Env []EnvVar `json:"env,omitempty"`

	// ReadyProbe is a path that answers 200 once the workload can take requests.
	// +optional
	ReadyProbe *HTTPProbe `json:"readyProbe,omitempty"`

	// Resources are the limits of each session.
	Resources Resources `json:"resources"`

	// +optional
	// +kubebuilder:default={}
	State State `json:"state,omitempty"`

	// Egress lists the outside hosts a session may reach over HTTPS.
	// +optional
	// +listType=map
	// +listMapKey=host
	// +kubebuilder:validation:MaxItems=250
	Egress []EgressRule `json:"egress,omitempty"`

	// +optional
	// +kubebuilder:default={}
	Sleep Sleep `json:"sleep,omitempty"`
}

type EnvVar struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	Name string `json:"name"`

	// +optional
	// +kubebuilder:validation:MaxLength=32768
	Value string `json:"value,omitempty"`
}

type HTTPProbe struct {
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^/[A-Za-z0-9/._~-]*$`
	Path string `json:"path"`
}

// Resources are written as Kubernetes quantities, such as 500m and 512Mi.
// +kubebuilder:validation:XValidation:rule="isQuantity(self.cpu) && quantity(self.cpu).isGreaterThan(quantity('0')) && !quantity(self.cpu).isGreaterThan(quantity('64'))",message="cpu must be a quantity above 0 and at most 64"
// +kubebuilder:validation:XValidation:rule="isQuantity(self.memory) && quantity(self.memory).isGreaterThan(quantity('0')) && !quantity(self.memory).isGreaterThan(quantity('256Gi'))",message="memory must be a quantity above 0 and at most 256Gi"
type Resources struct {
	// +kubebuilder:validation:MaxLength=32
	CPU string `json:"cpu"`
	// +kubebuilder:validation:MaxLength=32
	Memory string `json:"memory"`
}

// StateLevel is what a snapshot keeps.
// +kubebuilder:validation:Enum=files;rootfs;memory
type StateLevel string

const (
	StateLevelFiles  StateLevel = "files"
	StateLevelRootFS StateLevel = "rootfs"
	StateLevelMemory StateLevel = "memory"
)

type State struct {
	// +optional
	// +kubebuilder:default=files
	Level StateLevel `json:"level,omitempty"`

	// Path is the directory whose contents survive a sleep.
	// +optional
	// +kubebuilder:default="/workspace"
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^/[^\s]+$`
	Path string `json:"path,omitempty"`
}

type EgressRule struct {
	// Host is a DNS name. A leading "*." matches any one prefix of the name.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^(\*\.)?([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.)+[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`
	Host string `json:"host"`

	// Credential replaces the placeholder the workload sends on calls to the host.
	// +optional
	Credential *EgressCredential `json:"credential,omitempty"`
}

type EgressCredential struct {
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9!#$%&'*+.^_|~-]+$`
	Header string `json:"header"`

	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[\x20-\x7E]*$`
	Prefix string `json:"prefix,omitempty"`

	// SecretKeyRef names a Secret in the resource's own namespace.
	SecretKeyRef SecretKeyRef `json:"secretKeyRef"`
}

type SecretKeyRef struct {
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	Name string `json:"name"`

	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[-._a-zA-Z0-9]+$`
	Key string `json:"key"`
}

// SleepTrigger decides when a session is suspended.
// +kubebuilder:validation:Enum=Idle;Never
type SleepTrigger string

const (
	SleepTriggerIdle  SleepTrigger = "Idle"
	SleepTriggerNever SleepTrigger = "Never"
)

// Durations are written as in Go, such as 90s, 10m and 1h30m.
// +kubebuilder:validation:XValidation:rule="!has(self.idleAfter) || (duration(self.idleAfter) >= duration('30s') && duration(self.idleAfter) <= duration('168h'))",message="idleAfter must be between 30s and 168h"
// +kubebuilder:validation:XValidation:rule="!has(self.maxBusy) || (duration(self.maxBusy) >= duration('0s') && duration(self.maxBusy) <= duration('168h'))",message="maxBusy must be between 0s and 168h"
type Sleep struct {
	// +optional
	// +kubebuilder:default=Idle
	Trigger SleepTrigger `json:"trigger,omitempty"`

	// IdleAfter is how long a session stays awake with no request in flight.
	// +optional
	// +kubebuilder:default="10m"
	// +kubebuilder:validation:MaxLength=32
	IdleAfter Duration `json:"idleAfter,omitempty"`

	// BusyProbe is a path that answers 200 while the workload is working, which keeps the session awake.
	// +optional
	BusyProbe *HTTPProbe `json:"busyProbe,omitempty"`

	// MaxBusy caps how long the busy probe can keep a session awake.
	// +optional
	// +kubebuilder:default="1h"
	// +kubebuilder:validation:MaxLength=32
	MaxBusy Duration `json:"maxBusy,omitempty"`
}

// Duration is kept as written and parsed where used, so a bad value cannot stop the resource from being read.
// +kubebuilder:validation:Pattern=`^([0-9]+(\.[0-9]+)?(ms|s|m|h))+$`
type Duration string

func (d Duration) Value() (time.Duration, error) {
	return time.ParseDuration(string(d))
}

type AteTemplateStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// DesiredRevision is the revision of the current spec.
	// +optional
	DesiredRevision string `json:"desiredRevision,omitempty"`

	// LatestSuccessfulRevision is the revision new sessions start on.
	// +optional
	LatestSuccessfulRevision string `json:"latestSuccessfulRevision,omitempty"`

	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

const (
	// ConditionReady is true once the desired revision can start sessions.
	ConditionReady = "Ready"

	ReasonReady       = "Ready"
	ReasonProgressing = "Progressing"
	ReasonInvalidSpec = "InvalidSpec"
	ReasonBuildFailed = "BuildFailed"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=atet
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Revision",type=string,JSONPath=`.status.latestSuccessfulRevision`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 63",message="metadata.name must be at most 63 characters"

// AteTemplate is the Schema for the atetemplates API.
type AteTemplate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   AteTemplateSpec   `json:"spec,omitempty"`
	Status AteTemplateStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// AteTemplateList contains a list of AteTemplate.
type AteTemplateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AteTemplate `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AteTemplate{}, &AteTemplateList{})
}
