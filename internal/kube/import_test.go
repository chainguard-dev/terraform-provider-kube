/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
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
				if d.Summary() == secretRefusedSummary {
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

// TestOperationsRefuseSecrets runs each operation with no cluster configured,
// so a Secret refused here is refused before any request. Read and Delete get
// only Secrets: with no cluster, anything else fails on the connection.
func TestOperationsRefuseSecrets(t *testing.T) {
	r := &manifestResource{}
	var schema resource.SchemaResponse
	r.Schema(t.Context(), resource.SchemaRequest{}, &schema)
	value := func(t *testing.T, apiVersion, kind string) tftypes.Value {
		t.Helper()
		manifest, err := fromAny(map[string]any{
			"apiVersion": apiVersion,
			"kind":       kind,
			"metadata":   map[string]any{"name": "x", "namespace": "ns"},
			"data":       map[string]any{"token": ""},
		})
		if err != nil {
			t.Fatalf("fromAny: %v", err)
		}
		state := tfsdk.State{Schema: schema.Schema, Raw: tftypes.NewValue(schema.Schema.Type().TerraformType(t.Context()), nil)}
		if d := state.Set(t.Context(), &manifestModel{
			ID:               types.StringUnknown(),
			Cluster:          types.StringValue("c"),
			Manifest:         types.DynamicValue(manifest),
			Wait:             types.ObjectNull(waitAttrTypes),
			ForceConflicts:   types.BoolValue(true),
			Timeout:          types.StringValue(defaultTimeout),
			DefaultNamespace: types.StringNull(),
		}); d.HasError() {
			t.Fatalf("state.Set: %v", d)
		}
		return state.Raw
	}
	refused := func(d diag.Diagnostics) bool {
		for _, e := range d.Errors() {
			if e.Summary() == secretRefusedSummary {
				return true
			}
		}
		return false
	}
	tests := []struct {
		apiVersion, kind string
		secret           bool
	}{
		{"v1", "Secret", true},
		{"v1", "secret", true},
		{"example.com/v1", "Secret", true},
		{"v1", "ConfigMap", false},
		{"external-secrets.io/v1", "SecretStore", false},
	}
	for _, tc := range tests {
		t.Run(tc.apiVersion+"/"+tc.kind, func(t *testing.T) {
			raw := value(t, tc.apiVersion, tc.kind)

			var validate resource.ValidateConfigResponse
			r.ValidateConfig(t.Context(), resource.ValidateConfigRequest{Config: tfsdk.Config{Schema: schema.Schema, Raw: raw}}, &validate)
			if got := refused(validate.Diagnostics); got != tc.secret {
				t.Errorf("ValidateConfig refused: got = %v, want = %v (%v)", got, tc.secret, validate.Diagnostics)
			}

			plan := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Schema: schema.Schema, Raw: raw}}
			r.ModifyPlan(t.Context(), resource.ModifyPlanRequest{
				Plan:  tfsdk.Plan{Schema: schema.Schema, Raw: raw},
				State: tfsdk.State{Schema: schema.Schema, Raw: tftypes.NewValue(schema.Schema.Type().TerraformType(t.Context()), nil)},
			}, &plan)
			if got := refused(plan.Diagnostics); got != tc.secret {
				t.Errorf("ModifyPlan refused: got = %v, want = %v (%v)", got, tc.secret, plan.Diagnostics)
			}
			if !tc.secret {
				return
			}

			read := resource.ReadResponse{State: tfsdk.State{Schema: schema.Schema, Raw: raw}}
			r.Read(t.Context(), resource.ReadRequest{State: tfsdk.State{Schema: schema.Schema, Raw: raw}}, &read)
			if !refused(read.Diagnostics) {
				t.Errorf("Read did not refuse: %v", read.Diagnostics)
			}

			var del resource.DeleteResponse
			r.Delete(t.Context(), resource.DeleteRequest{State: tfsdk.State{Schema: schema.Schema, Raw: raw}}, &del)
			if !refused(del.Diagnostics) {
				t.Errorf("Delete did not refuse: %v", del.Diagnostics)
			}

			create := resource.CreateResponse{State: tfsdk.State{Schema: schema.Schema, Raw: raw}}
			r.Create(t.Context(), resource.CreateRequest{Plan: tfsdk.Plan{Schema: schema.Schema, Raw: raw}}, &create)
			if !refused(create.Diagnostics) {
				t.Errorf("Create did not refuse: %v", create.Diagnostics)
			}

			update := resource.UpdateResponse{State: tfsdk.State{Schema: schema.Schema, Raw: raw}}
			r.Update(t.Context(), resource.UpdateRequest{
				Plan:  tfsdk.Plan{Schema: schema.Schema, Raw: raw},
				State: tfsdk.State{Schema: schema.Schema, Raw: raw},
			}, &update)
			if !refused(update.Diagnostics) {
				t.Errorf("Update did not refuse: %v", update.Diagnostics)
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
