// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

// Package labels holds the OpenRiti label keys the runtime reads.
package labels

const (
	LabelKeyNamespaceName   = "openriti.dev/namespace"
	LabelKeyProjectName     = "openriti.dev/project"
	LabelKeyComponentName   = "openriti.dev/component"
	LabelKeyEnvironmentName = "openriti.dev/environment"

	LabelKeyProjectUID     = "openriti.dev/project-uid"
	LabelKeyComponentUID   = "openriti.dev/component-uid"
	LabelKeyEnvironmentUID = "openriti.dev/environment-uid"

	LabelKeyReleaseLineUID          = "openriti.dev/release-line-uid"
	LabelKeyReleaseLineComponentUID = "openriti.dev/release-line-component-uid"

	LabelKeyRenderedReleaseUID = "openriti.dev/rendered-release-uid"
)
