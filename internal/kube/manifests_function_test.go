/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestDecodeManifests(t *testing.T) {
	tests := []struct {
		name    string
		stream  string
		want    map[string]any
		wantErr string
	}{{
		name: "helm template output",
		stream: `---
# Source: chart/templates/sa.yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: app
  namespace: apps
---
# Source: chart/templates/role.yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: app
rules: []
`,
		want: map[string]any{
			"ServiceAccount/apps/app": map[string]any{
				"apiVersion": "v1",
				"kind":       "ServiceAccount",
				"metadata":   map[string]any{"name": "app", "namespace": "apps"},
			},
			"ClusterRole//app": map[string]any{
				"apiVersion": "rbac.authorization.k8s.io/v1",
				"kind":       "ClusterRole",
				"metadata":   map[string]any{"name": "app"},
				"rules":      []any{},
			},
		},
	}, {
		name:   "integers stay integers",
		stream: "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: d}\nspec: {replicas: 3, ratio: 0.5}\n",
		want: map[string]any{
			"Deployment//d": map[string]any{
				"apiVersion": "apps/v1",
				"kind":       "Deployment",
				"metadata":   map[string]any{"name": "d"},
				"spec":       map[string]any{"replicas": int64(3), "ratio": 0.5},
			},
		},
	}, {
		name:   "empty and comment-only documents are skipped",
		stream: "---\n---\n# only a comment\n---\n",
		want:   map[string]any{},
	}, {
		name:    "missing name",
		stream:  "apiVersion: v1\nkind: ConfigMap\nmetadata: {}\n",
		wantErr: "document 0 has no kind or metadata.name",
	}, {
		name:    "not an object",
		stream:  "- a\n- b\n",
		wantErr: "document 0 is not an object",
	}, {
		name:    "duplicate key",
		stream:  "kind: ConfigMap\nmetadata: {name: a}\n---\nkind: ConfigMap\nmetadata: {name: a}\n",
		wantErr: "document 1: ConfigMap//a appears more than once",
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeManifests(tc.stream)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error: got = %v, want = %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("decodeManifests: %v", err)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("decodeManifests (-want, +got):\n%s", diff)
			}
		})
	}
}
