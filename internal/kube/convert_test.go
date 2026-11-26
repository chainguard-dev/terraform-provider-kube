/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"math/big"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func mustObject(t *testing.T, attrs map[string]attr.Value) types.Object {
	t.Helper()
	typs := make(map[string]attr.Type, len(attrs))
	for k, v := range attrs {
		typs[k] = v.Type(t.Context())
	}
	obj, diags := types.ObjectValue(typs, attrs)
	if diags.HasError() {
		t.Fatalf("building object: %v", diags)
	}
	return obj
}

func mustTuple(t *testing.T, elems ...attr.Value) types.Tuple {
	t.Helper()
	typs := make([]attr.Type, len(elems))
	for i, v := range elems {
		typs[i] = v.Type(t.Context())
	}
	tup, diags := types.TupleValue(typs, elems)
	if diags.HasError() {
		t.Fatalf("building tuple: %v", diags)
	}
	return tup
}

func deployment(t *testing.T, memory string, args ...attr.Value) types.Dynamic {
	t.Helper()
	return types.DynamicValue(mustObject(t, map[string]attr.Value{
		"apiVersion": types.StringValue("apps/v1"),
		"kind":       types.StringValue("Deployment"),
		"metadata": mustObject(t, map[string]attr.Value{
			"name":   types.StringValue("echo"),
			"labels": types.StringNull(),
		}),
		"spec": mustObject(t, map[string]attr.Value{
			"replicas": types.NumberValue(new(big.Float).SetInt64(2)),
			"args":     mustTuple(t, args...),
			"memory":   types.StringValue(memory),
		}),
	}))
}

func TestToObjectDropsNulls(t *testing.T) {
	got, err := toObject(deployment(t, "1Gi", types.StringValue("a")))
	if err != nil {
		t.Fatalf("toObject: %v", err)
	}
	want := map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": "echo"},
		"spec": map[string]any{
			"replicas": int64(2),
			"args":     []any{"a"},
			"memory":   "1Gi",
		},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("toObject (-want, +got):\n%s", diff)
	}
}

func TestToObjectRejectsUnknown(t *testing.T) {
	if _, err := toObject(types.DynamicValue(mustObject(t, map[string]attr.Value{
		"name": types.StringUnknown(),
	}))); err == nil {
		t.Error("toObject: got nil error for an unknown value")
	}
}

func TestProject(t *testing.T) {
	live := func(replicas int64, memory string, args ...any) map[string]any {
		return map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata": map[string]any{
				"name":              "echo",
				"uid":               "set-by-server",
				"creationTimestamp": "2026-11-03T00:00:00Z",
			},
			"spec": map[string]any{
				"replicas":             replicas,
				"args":                 args,
				"memory":               memory,
				"revisionHistoryLimit": int64(10),
			},
			"status": map[string]any{"replicas": replicas},
		}
	}

	tests := []struct {
		name      string
		desired   types.Dynamic
		live      map[string]any
		applied   *any
		wantEqual bool
	}{{
		name:      "unchanged object ignores server-set fields",
		desired:   deployment(t, "1Gi", types.StringValue("a")),
		live:      live(2, "1Gi", "a"),
		wantEqual: true,
	}, {
		name:      "server's spelling of the manifest is unchanged",
		desired:   deployment(t, "1024Mi", types.StringValue("a")),
		live:      live(2, "1Gi", "a"),
		applied:   new(any(live(2, "1Gi", "a"))),
		wantEqual: true,
	}, {
		name:    "another spelling is drift without a dry run",
		desired: deployment(t, "1024Mi", types.StringValue("a")),
		live:    live(2, "1Gi", "a"),
	}, {
		name:    "drift from what applying produces is drift",
		desired: deployment(t, "1024Mi", types.StringValue("a")),
		live:    live(2, "2Gi", "a"),
		applied: new(any(live(2, "1Gi", "a"))),
	}, {
		name:    "changed scalar is drift",
		desired: deployment(t, "1Gi", types.StringValue("a")),
		live:    live(3, "1Gi", "a"),
	}, {
		name:    "changed list element is drift",
		desired: deployment(t, "1Gi", types.StringValue("a")),
		live:    live(2, "1Gi", "b"),
	}, {
		name:    "longer list is drift",
		desired: deployment(t, "1Gi", types.StringValue("a")),
		live:    live(2, "1Gi", "a", "b"),
	}, {
		name:    "missing field is drift",
		desired: deployment(t, "1Gi", types.StringValue("a")),
		live: func() map[string]any {
			l := live(2, "1Gi", "a")
			spec, ok := l["spec"].(map[string]any)
			if !ok {
				t.Fatalf("live spec is a %T, want a map", l["spec"])
			}
			delete(spec, "memory")
			return l
		}(),
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := project(t.Context(), tc.desired, tc.live, tc.applied)
			if err != nil {
				t.Fatalf("project: %v", err)
			}
			if equal := got.Equal(tc.desired); equal != tc.wantEqual {
				t.Errorf("projection equals desired: got = %t, want = %t\nprojection: %s", equal, tc.wantEqual, got)
			}
		})
	}
}

func TestProjectCollectionsAndServerSpelling(t *testing.T) {
	strs := func(vs ...string) []attr.Value {
		out := make([]attr.Value, 0, len(vs))
		for _, v := range vs {
			out = append(out, types.StringValue(v))
		}
		return out
	}
	obj := func(attrs map[string]attr.Value) attr.Value {
		typs := make(map[string]attr.Type, len(attrs))
		for k, v := range attrs {
			typs[k] = v.Type(t.Context())
		}
		return types.ObjectValueMust(typs, attrs)
	}

	tests := []struct {
		name      string
		desired   attr.Value
		live      any
		applied   *any
		wantEqual bool
	}{{
		name:      "unchanged list keeps its type",
		desired:   types.ListValueMust(types.StringType, strs("a", "b")),
		live:      []any{"a", "b"},
		wantEqual: true,
	}, {
		name:    "changed list is drift",
		desired: types.ListValueMust(types.StringType, strs("a", "b")),
		live:    []any{"a", "c"},
	}, {
		name:      "unchanged set in another order keeps its type",
		desired:   types.SetValueMust(types.StringType, strs("a", "b")),
		live:      []any{"b", "a"},
		wantEqual: true,
	}, {
		name:    "changed set is drift",
		desired: types.SetValueMust(types.StringType, strs("a", "b")),
		live:    []any{"a", "c"},
	}, {
		name:      "quantity the server canonicalizes is unchanged",
		desired:   obj(map[string]attr.Value{"limits": obj(map[string]attr.Value{"cpu": types.StringValue("1000")})}),
		live:      map[string]any{"limits": map[string]any{"cpu": "1k"}},
		applied:   new(any(map[string]any{"limits": map[string]any{"cpu": "1k"}})),
		wantEqual: true,
	}, {
		name:    "opaque string another manager respelled is drift",
		desired: obj(map[string]attr.Value{"data": obj(map[string]attr.Value{"a": types.StringValue("1000")})}),
		live:    map[string]any{"data": map[string]any{"a": "1k"}},
		applied: new(any(map[string]any{"data": map[string]any{"a": "1000"}})),
	}, {
		name:    "container argument another manager respelled is drift",
		desired: obj(map[string]attr.Value{"args": types.ListValueMust(types.StringType, strs("1000"))}),
		live:    map[string]any{"args": []any{"1k"}},
		applied: new(any(map[string]any{"args": []any{"1000"}})),
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := project(t.Context(), tc.desired, tc.live, tc.applied)
			if err != nil {
				t.Fatalf("project: %v", err)
			}
			if equal := got.Equal(tc.desired); equal != tc.wantEqual {
				t.Errorf("projection equals desired: got = %t, want = %t\nprojection: %s", equal, tc.wantEqual, got)
			}
		})
	}
}
