// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"reflect"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// GrantConfig names the ConfigMap that holds the policy of Substrate's credential provider.
type GrantConfig struct {
	Namespace string
	Name      string
	Key       string
}

// ensureGrant lets an atespace read the Secrets in namespace that carry labels.
func (r *Reconciler) ensureGrant(ctx context.Context, atespace, namespace string, labels map[string]string) error {
	want := map[string]any{
		"atespace":          atespace,
		"allowedNamespaces": []any{namespace},
		"secretSelector":    map[string]any{"matchLabels": toAnyMap(labels)},
	}
	// The provider admits a Secret if any entry for the atespace does, so only this one is left.
	return r.editGrants(ctx, func(policies []any) ([]any, bool) {
		kept := make([]any, 0, len(policies)+1)
		found, changed := false, false
		for _, p := range policies {
			switch {
			case grantAtespace(p) != atespace:
				kept = append(kept, p)
			case !found && reflect.DeepEqual(p, want):
				kept, found = append(kept, p), true
			default:
				changed = true
			}
		}
		if !found {
			kept, changed = append(kept, want), true
		}
		return kept, changed
	})
}

func (r *Reconciler) removeGrant(ctx context.Context, atespace string) error {
	return r.editGrants(ctx, func(policies []any) ([]any, bool) {
		kept := make([]any, 0, len(policies))
		for _, p := range policies {
			if grantAtespace(p) != atespace {
				kept = append(kept, p)
			}
		}
		return kept, len(kept) != len(policies)
	})
}

func grantAtespace(policy any) string {
	m, _ := policy.(map[string]any)
	name, _ := m["atespace"].(string)
	return name
}

func toAnyMap(in map[string]string) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// editGrants keeps every entry and field it does not own.
func (r *Reconciler) editGrants(ctx context.Context, edit func([]any) ([]any, bool)) error {
	key := types.NamespacedName{Namespace: r.Grants.Namespace, Name: r.Grants.Name}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cm corev1.ConfigMap
		if err := r.APIReader.Get(ctx, key, &cm); err != nil {
			return fmt.Errorf("read credential grants: %w", err)
		}
		file := map[string]any{}
		if err := yaml.Unmarshal([]byte(cm.Data[r.Grants.Key]), &file); err != nil {
			return fmt.Errorf("parse credential grants: %w", err)
		}
		policies, _ := file["policies"].([]any)
		policies, changed := edit(policies)
		if !changed {
			return nil
		}
		file["policies"] = policies
		out, err := yaml.Marshal(file)
		if err != nil {
			return err
		}
		if cm.Data == nil {
			cm.Data = map[string]string{}
		}
		cm.Data[r.Grants.Key] = string(out)
		return r.Update(ctx, &cm, client.FieldOwner(fieldOwner))
	})
}
