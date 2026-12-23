// Copyright 2026 The OpenRiti Authors
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	_ "embed"
	"fmt"
	"os"
	"regexp"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"

	atev1alpha1 "github.com/openriti-platform/ecosystem-modules/agent-substrate/api/v1alpha1"
)

//go:embed owners.yaml
var defaultOwners []byte

// unownedPrefix is for an AteTemplate that belongs to nothing an Owner describes.
const unownedPrefix = "ate"

// A name is at most 63 characters, and the UID and revision take 55 of them.
var ownerPrefixPattern = regexp.MustCompile(`^[a-z][a-z0-9]{0,6}$`)

// Owner is one kind of thing an AteTemplate can belong to.
type Owner struct {
	// Prefix starts the names of the owner's actor templates.
	Prefix string `json:"prefix"`
	// Label is the label on the AteTemplate that holds the owner's UID.
	Label string `json:"label"`
}

// LoadOwners reads the owners from a file, or the built-in ones when path is empty.
func LoadOwners(path string) ([]Owner, error) {
	data := defaultOwners
	if path != "" {
		var err error
		if data, err = os.ReadFile(path); err != nil {
			return nil, fmt.Errorf("read owners file: %w", err)
		}
	}
	var file struct {
		Owners []Owner `json:"owners"`
	}
	if err := yaml.UnmarshalStrict(data, &file); err != nil {
		return nil, fmt.Errorf("parse owners file: %w", err)
	}
	prefixes, labels := map[string]bool{unownedPrefix: true}, map[string]bool{}
	for _, o := range file.Owners {
		if !ownerPrefixPattern.MatchString(o.Prefix) {
			return nil, fmt.Errorf("owner prefix %q must be 1 to 7 lowercase letters or digits, starting with a letter", o.Prefix)
		}
		if errs := validation.IsQualifiedName(o.Label); len(errs) > 0 {
			return nil, fmt.Errorf("owner label %q is not a label key: %s", o.Label, errs[0])
		}
		if prefixes[o.Prefix] || labels[o.Label] {
			return nil, fmt.Errorf("owner %q with label %q repeats a prefix or a label", o.Prefix, o.Label)
		}
		prefixes[o.Prefix], labels[o.Label] = true, true
	}
	return file.Owners, nil
}

// ownerOf returns the first owner whose label the AteTemplate carries, or the AteTemplate itself.
func ownerOf(owners []Owner, obj *atev1alpha1.AteTemplate) (prefix, uid string) {
	for _, o := range owners {
		if id, err := uuid.Parse(obj.Labels[o.Label]); err == nil {
			return o.Prefix, id.String()
		}
	}
	return unownedPrefix, string(obj.UID)
}
