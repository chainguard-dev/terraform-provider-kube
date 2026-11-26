/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestIdentityOf(t *testing.T) {
	manifest := func(name, namespace attr.Value, data attr.Value) attr.Value {
		meta := types.ObjectValueMust(
			map[string]attr.Type{"name": types.StringType, "namespace": types.StringType},
			map[string]attr.Value{"name": name, "namespace": namespace},
		)
		return types.DynamicValue(types.ObjectValueMust(
			map[string]attr.Type{"apiVersion": types.StringType, "kind": types.StringType, "metadata": meta.Type(t.Context()), "data": types.StringType},
			map[string]attr.Value{"apiVersion": types.StringValue("v1"), "kind": types.StringValue("ConfigMap"), "metadata": meta, "data": data},
		))
	}

	tests := []struct {
		name             string
		manifest         attr.Value
		defaultNamespace types.String
		want             objectIdentity
		wantKnown        bool
	}{{
		name:      "unknown data leaves the identity known",
		manifest:  manifest(types.StringValue("a"), types.StringValue("apps"), types.StringUnknown()),
		want:      objectIdentity{apiVersion: "v1", kind: "ConfigMap", namespace: "apps", name: "a"},
		wantKnown: true,
	}, {
		name:      "missing namespace reads as default",
		manifest:  manifest(types.StringValue("a"), types.StringNull(), types.StringValue("x")),
		want:      objectIdentity{apiVersion: "v1", kind: "ConfigMap", namespace: "default", name: "a"},
		wantKnown: true,
	}, {
		name:             "missing namespace reads as the default namespace",
		manifest:         manifest(types.StringValue("a"), types.StringNull(), types.StringValue("x")),
		defaultNamespace: types.StringValue("release"),
		want:             objectIdentity{apiVersion: "v1", kind: "ConfigMap", namespace: "release", name: "a"},
		wantKnown:        true,
	}, {
		name:             "explicit namespace wins over the default namespace",
		manifest:         manifest(types.StringValue("a"), types.StringValue("apps"), types.StringValue("x")),
		defaultNamespace: types.StringValue("release"),
		want:             objectIdentity{apiVersion: "v1", kind: "ConfigMap", namespace: "apps", name: "a"},
		wantKnown:        true,
	}, {
		name:             "unknown default namespace for a manifest without one",
		manifest:         manifest(types.StringValue("a"), types.StringNull(), types.StringValue("x")),
		defaultNamespace: types.StringUnknown(),
		want:             objectIdentity{apiVersion: "v1", kind: "ConfigMap", name: "a", namespaceUnknown: true},
		wantKnown:        true,
	}, {
		name:      "unknown namespace",
		manifest:  manifest(types.StringValue("a"), types.StringUnknown(), types.StringValue("x")),
		want:      objectIdentity{apiVersion: "v1", kind: "ConfigMap", name: "a", namespaceUnknown: true},
		wantKnown: true,
	}, {
		name:             "unknown default namespace is irrelevant beside an explicit namespace",
		manifest:         manifest(types.StringValue("a"), types.StringValue("apps"), types.StringValue("x")),
		defaultNamespace: types.StringUnknown(),
		want:             objectIdentity{apiVersion: "v1", kind: "ConfigMap", namespace: "apps", name: "a"},
		wantKnown:        true,
	}, {
		name:     "unknown name",
		manifest: manifest(types.StringUnknown(), types.StringValue("apps"), types.StringValue("x")),
	}, {
		name:     "unknown manifest",
		manifest: types.DynamicUnknown(),
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, known := identityOf(&manifestModel{Manifest: types.DynamicValue(tc.manifest), DefaultNamespace: tc.defaultNamespace})
			if known != tc.wantKnown || got != tc.want {
				t.Errorf("identityOf: got = (%v, %t), want = (%v, %t)", got, known, tc.want, tc.wantKnown)
			}
		})
	}
}
