/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// TestImportStateRefusesSecrets calls ImportState as Terraform does, with no
// cluster configured: a refusal here happens before Read, the first call that
// reaches the API server.
func TestImportStateRefusesSecrets(t *testing.T) {
	r := &manifestResource{}
	var schema resource.SchemaResponse
	r.Schema(t.Context(), resource.SchemaRequest{}, &schema)
	tests := []struct {
		id      string
		refused bool
	}{
		{id: "c/v1/Secret/ns/creds", refused: true},
		{id: "c/v1/secret/ns/creds", refused: true},
		{id: "c/v1/SECRET/ns/creds", refused: true},
		// Another group's Secret kind is refused too: the kind alone decides.
		{id: "c/example.com/v1/Secret/ns/creds", refused: true},
		{id: "c/v1/ConfigMap/ns/settings"},
		{id: "c/apiextensions.k8s.io/v1/CustomResourceDefinition//secretstores.external-secrets.io"},
		{id: "c/external-secrets.io/v1/SecretStore/ns/store"},
	}
	for _, tc := range tests {
		t.Run(tc.id, func(t *testing.T) {
			resp := &resource.ImportStateResponse{State: tfsdk.State{
				Schema: schema.Schema,
				Raw:    tftypes.NewValue(schema.Schema.Type().TerraformType(t.Context()), nil),
			}}
			r.ImportState(t.Context(), resource.ImportStateRequest{ID: tc.id}, resp)
			refused := false
			for _, d := range resp.Diagnostics.Errors() {
				if d.Summary() == "Import of a Secret refused" {
					refused = true
				}
			}
			if refused != tc.refused {
				t.Fatalf("refused: got = %v, want = %v (diagnostics: %v)", refused, tc.refused, resp.Diagnostics)
			}
			if !tc.refused && resp.Diagnostics.HasError() {
				t.Fatalf("unexpected errors: %v", resp.Diagnostics)
			}
		})
	}
}

func TestParseID(t *testing.T) {
	tests := []struct {
		name        string
		id          string
		wantCluster string
		want        map[string]any
		wantErr     string
	}{{
		name:        "core namespaced",
		id:          "us-central1/v1/ConfigMap/apps/settings",
		wantCluster: "us-central1",
		want: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata":   map[string]any{"name": "settings", "namespace": "apps"},
		},
	}, {
		name:        "grouped namespaced",
		id:          "c/apps/v1/Deployment/apps/web",
		wantCluster: "c",
		want: map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata":   map[string]any{"name": "web", "namespace": "apps"},
		},
	}, {
		name:        "cluster-scoped",
		id:          "c/rbac.authorization.k8s.io/v1/ClusterRole//reader",
		wantCluster: "c",
		want: map[string]any{
			"apiVersion": "rbac.authorization.k8s.io/v1",
			"kind":       "ClusterRole",
			"metadata":   map[string]any{"name": "reader"},
		},
	}, {
		name:    "too few parts",
		id:      "c/v1/ConfigMap/settings",
		wantErr: "want cluster/apiVersion/kind/namespace/name",
	}, {
		name:    "too many parts",
		id:      "c/a/b/v1/ConfigMap/ns/settings",
		wantErr: "want cluster/apiVersion/kind/namespace/name",
	}, {
		name:    "empty name",
		id:      "c/v1/ConfigMap/ns/",
		wantErr: "only the namespace empty",
	}, {
		name:    "empty group",
		id:      "c//v1/ConfigMap/ns/settings",
		wantErr: "only the namespace empty",
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cluster, got, err := parseID(tc.id)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error: got = %v, want = %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseID: %v", err)
			}
			if cluster != tc.wantCluster {
				t.Errorf("cluster: got = %q, want = %q", cluster, tc.wantCluster)
			}
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("object (-want, +got):\n%s", diff)
			}
		})
	}
}
