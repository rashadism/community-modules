// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"strings"

	"k8s.io/apimachinery/pkg/types"
)

const maxNameLength = 63

// Substrate never reuses an atespace name, so the name ends in part of the namespace UID.
func atespaceName(namespace string, uid types.UID) string {
	suffix := strings.ReplaceAll(string(uid), "-", "")
	if len(suffix) > 10 {
		suffix = suffix[:10]
	}
	return joinName(namespace, suffix)
}

// Agent Substrate writes the template name on every log line, which is how a line is traced to its owner.
func actorTemplateName(prefix, owner, revision string) string {
	return prefix + "-" + owner + "-" + revision
}

func joinName(prefix, suffix string) string {
	if limit := maxNameLength - len(suffix) - 1; len(prefix) > limit {
		prefix = strings.TrimRight(prefix[:limit], "-.")
	}
	return prefix + "-" + suffix
}
