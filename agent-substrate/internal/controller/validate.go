// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"fmt"
	"strings"

	atev1alpha1 "github.com/openriti-platform/ecosystem-modules/agent-substrate/api/v1alpha1"
)

// internalSuffixes only resolve inside a cluster or private network. The egress list is for outside hosts.
var internalSuffixes = []string{"svc", "local", "localhost", "internal", "localdomain", "lan", "home.arpa", "arpa"}

// reservedHeaders frame or route the request, or the platform sets them itself.
var reservedHeaders = map[string]struct{}{
	"host": {}, "content-length": {}, "transfer-encoding": {}, "connection": {}, "upgrade": {}, "te": {},
	"trailer": {}, "keep-alive": {}, "proxy-connection": {}, "expect": {},
	"x-actor-token": {}, "ate-target-actor": {}, "x-session-id": {},
}

// validateEgress refuses hosts that would let an agent reach into the cluster.
func validateEgress(spec *atev1alpha1.AteTemplateSpec, clusterDomain string) error {
	for _, rule := range spec.Egress {
		if c := rule.Credential; c != nil {
			if _, reserved := reservedHeaders[strings.ToLower(c.Header)]; reserved || strings.HasPrefix(c.Header, ":") {
				return fmt.Errorf("egress host %q: header %q cannot carry a credential", rule.Host, c.Header)
			}
		}
		host := strings.TrimPrefix(rule.Host, "*.")
		if strings.HasPrefix(rule.Host, "*.") && strings.Count(host, ".") < 1 {
			return fmt.Errorf("egress host %q: a wildcard must leave at least two labels", rule.Host)
		}
		for _, suffix := range append([]string{clusterDomain}, internalSuffixes...) {
			if host == suffix || strings.HasSuffix(host, "."+suffix) {
				return fmt.Errorf("egress host %q is a cluster-internal name; only outside hosts can be declared", rule.Host)
			}
		}
	}
	return nil
}
