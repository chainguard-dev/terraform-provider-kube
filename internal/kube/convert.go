/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
)

// errUnknown reports a manifest value that is only known after apply.
var errUnknown = errors.New("manifest contains a value that is not known yet")

// toObject converts a manifest value to the map an unstructured object wraps.
// Null attributes are dropped, so an optional module input left null never
// reaches the API server.
func toObject(v attr.Value) (map[string]any, error) {
	got, keep, err := toAny(v)
	if err != nil {
		return nil, err
	}
	obj, ok := got.(map[string]any)
	if !keep || !ok {
		return nil, errors.New("manifest must be an object")
	}
	return obj, nil
}

// toAny converts v to plain Go values. keep is false for null values, which
// callers leave out of their parent.
func toAny(v attr.Value) (out any, keep bool, err error) {
	if v == nil || v.IsNull() {
		return nil, false, nil
	}
	if v.IsUnknown() {
		return nil, false, errUnknown
	}

	switch v := v.(type) {
	case basetypes.DynamicValue:
		return toAny(v.UnderlyingValue())
	case basetypes.ObjectValue:
		return mapToAny(v.Attributes())
	case basetypes.MapValue:
		return mapToAny(v.Elements())
	case basetypes.TupleValue:
		return listToAny(v.Elements())
	case basetypes.ListValue:
		return listToAny(v.Elements())
	case basetypes.SetValue:
		return listToAny(v.Elements())
	case basetypes.StringValue:
		return v.ValueString(), true, nil
	case basetypes.BoolValue:
		return v.ValueBool(), true, nil
	case basetypes.NumberValue:
		return numberToAny(v.ValueBigFloat()), true, nil
	case basetypes.Int64Value:
		return v.ValueInt64(), true, nil
	case basetypes.Float64Value:
		return v.ValueFloat64(), true, nil
	default:
		return nil, false, fmt.Errorf("unsupported manifest value of type %T", v)
	}
}

func mapToAny(attrs map[string]attr.Value) (any, bool, error) {
	out := make(map[string]any, len(attrs))
	for k, child := range attrs {
		got, keep, err := toAny(child)
		if err != nil {
			return nil, false, fmt.Errorf("%s: %w", k, err)
		}
		if keep {
			out[k] = got
		}
	}
	return out, true, nil
}

func listToAny(elems []attr.Value) (any, bool, error) {
	out := make([]any, 0, len(elems))
	for i, child := range elems {
		got, keep, err := toAny(child)
		if err != nil {
			return nil, false, fmt.Errorf("[%d]: %w", i, err)
		}
		if keep {
			out = append(out, got)
		}
	}
	return out, true, nil
}

func numberToAny(f *big.Float) any {
	if f.IsInt() {
		if i, acc := f.Int64(); acc == big.Exact {
			return i
		}
	}
	got, _ := f.Float64()
	return got
}

// project returns the live object's values in the shape of desired: every
// field desired sets, read from live, and nothing else. Equal values keep
// desired's exact form, so an object nobody changed projects to desired itself
// and plans no diff.
//
// applied, when not nil, is the object as applying desired would leave it,
// from a server-side dry run. Where live already equals it, applying changes
// nothing, so the field keeps desired's form even when the server spells it
// differently, such as "1Gi" for "1024Mi".
func project(ctx context.Context, desired attr.Value, live any, applied *any) (attr.Value, error) {
	if desired == nil || desired.IsNull() || desired.IsUnknown() {
		return desired, nil
	}
	if applied != nil && reflect.DeepEqual(live, *applied) {
		return desired, nil
	}

	switch d := desired.(type) {
	case basetypes.DynamicValue:
		got, err := project(ctx, d.UnderlyingValue(), live, applied)
		if err != nil {
			return nil, err
		}
		return types.DynamicValue(got), nil
	case basetypes.ObjectValue:
		lm, ok := live.(map[string]any)
		if !ok {
			return fromAny(live)
		}
		return projectFields(ctx, d.Attributes(), lm, applied)
	case basetypes.MapValue:
		lm, ok := live.(map[string]any)
		if !ok {
			return fromAny(live)
		}
		got, err := projectFields(ctx, d.Elements(), lm, applied)
		if err != nil {
			return nil, err
		}
		// Keep the map type when every element kept its type, so an unchanged
		// map does not plan a map-to-object type change.
		obj, ok := got.(basetypes.ObjectValue)
		if !ok {
			return nil, fmt.Errorf("projected map is a %T, want an object", got)
		}
		if m, diags := types.MapValue(d.ElementType(ctx), obj.Attributes()); !diags.HasError() {
			return m, nil
		}
		return obj, nil
	case basetypes.TupleValue:
		return projectList(ctx, d.Elements(), live, applied)
	case basetypes.ListValue:
		got, err := projectList(ctx, d.Elements(), live, applied)
		if err != nil {
			return nil, err
		}
		// Keep the list type when every element kept its type, as for maps.
		if tup, ok := got.(basetypes.TupleValue); ok {
			if l, diags := types.ListValue(d.ElementType(ctx), tup.Elements()); !diags.HasError() {
				return l, nil
			}
		}
		return got, nil
	case basetypes.SetValue:
		return projectSet(ctx, d, live)
	case basetypes.StringValue:
		if s, ok := live.(string); ok && s == d.ValueString() {
			return d, nil
		}
		return fromAny(live)
	case basetypes.BoolValue:
		if b, ok := live.(bool); ok && b == d.ValueBool() {
			return d, nil
		}
		return fromAny(live)
	case basetypes.NumberValue:
		if f, ok := liveNumber(live); ok && f.Cmp(d.ValueBigFloat()) == 0 {
			return d, nil
		}
		return fromAny(live)
	default:
		return fromAny(live)
	}
}

// projectFields projects each desired field. A field the live object lacks
// projects to null, which Terraform shows as a diff against the manifest.
func projectFields(ctx context.Context, desired map[string]attr.Value, live map[string]any, applied *any) (attr.Value, error) {
	vals := make(map[string]attr.Value, len(desired))
	typs := make(map[string]attr.Type, len(desired))
	for k, child := range desired {
		lv, present := live[k]
		var got attr.Value
		switch {
		case child.IsNull():
			got = child
		case !present:
			got = nullOf(ctx, child)
		default:
			var err error
			if got, err = project(ctx, child, lv, childOf(applied, k)); err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
		}
		vals[k] = got
		typs[k] = got.Type(ctx)
	}
	obj, diags := types.ObjectValue(typs, vals)
	if diags.HasError() {
		return nil, fmt.Errorf("building object: %v", diags)
	}
	return obj, nil
}

// projectList projects element by element when the lengths match. A list
// that grew or shrank is drift as a whole, so it becomes the live list.
func projectList(ctx context.Context, desired []attr.Value, live any, applied *any) (attr.Value, error) {
	ll, ok := live.([]any)
	if !ok || len(ll) != len(desired) {
		return fromAny(live)
	}
	var al []any
	if applied != nil {
		al, _ = (*applied).([]any)
	}
	vals := make([]attr.Value, len(desired))
	typs := make([]attr.Type, len(desired))
	for i, child := range desired {
		var ai *any
		if i < len(al) {
			ai = &al[i]
		}
		got, err := project(ctx, child, ll[i], ai)
		if err != nil {
			return nil, fmt.Errorf("[%d]: %w", i, err)
		}
		vals[i] = got
		typs[i] = got.Type(ctx)
	}
	tup, diags := types.TupleValue(typs, vals)
	if diags.HasError() {
		return nil, fmt.Errorf("building tuple: %v", diags)
	}
	return tup, nil
}

// projectSet keeps desired when every element matches some live element in
// any order, since a set has no order to compare. Anything else is drift and
// becomes the live list.
func projectSet(ctx context.Context, desired basetypes.SetValue, live any) (attr.Value, error) {
	ll, ok := live.([]any)
	if !ok || len(ll) != len(desired.Elements()) {
		return fromAny(live)
	}
	for _, want := range desired.Elements() {
		if !slices.ContainsFunc(ll, func(lv any) bool {
			got, err := project(ctx, want, lv, nil)
			return err == nil && got.Equal(want)
		}) {
			return fromAny(live)
		}
	}
	return desired, nil
}

// childOf returns the value under key in applied, or nil when there is none
// to compare with.
func childOf(applied *any, key string) *any {
	if applied == nil {
		return nil
	}
	m, ok := (*applied).(map[string]any)
	if !ok {
		return nil
	}
	v, ok := m[key]
	if !ok {
		return nil
	}
	return &v
}

// fromAny converts a live value to a Terraform value, inferring its type.
func fromAny(v any) (attr.Value, error) {
	switch v := v.(type) {
	case nil:
		return types.StringNull(), nil
	case string:
		return types.StringValue(v), nil
	case bool:
		return types.BoolValue(v), nil
	case map[string]any:
		vals := make(map[string]attr.Value, len(v))
		typs := make(map[string]attr.Type, len(v))
		for k, child := range v {
			got, err := fromAny(child)
			if err != nil {
				return nil, err
			}
			vals[k] = got
			typs[k] = got.Type(context.Background())
		}
		obj, diags := types.ObjectValue(typs, vals)
		if diags.HasError() {
			return nil, fmt.Errorf("building object: %v", diags)
		}
		return obj, nil
	case []any:
		vals := make([]attr.Value, len(v))
		typs := make([]attr.Type, len(v))
		for i, child := range v {
			got, err := fromAny(child)
			if err != nil {
				return nil, err
			}
			vals[i] = got
			typs[i] = got.Type(context.Background())
		}
		tup, diags := types.TupleValue(typs, vals)
		if diags.HasError() {
			return nil, fmt.Errorf("building tuple: %v", diags)
		}
		return tup, nil
	default:
		if f, ok := liveNumber(v); ok {
			return types.NumberValue(f), nil
		}
		return nil, fmt.Errorf("unsupported live value of type %T", v)
	}
}

func liveNumber(v any) (*big.Float, bool) {
	switch v := v.(type) {
	case int64:
		return new(big.Float).SetInt64(v), true
	case int:
		return new(big.Float).SetInt64(int64(v)), true
	case float64:
		return big.NewFloat(v), true
	default:
		return nil, false
	}
}

func nullOf(ctx context.Context, v attr.Value) attr.Value {
	switch t := v.Type(ctx).(type) {
	case basetypes.ObjectType:
		return types.ObjectNull(t.AttrTypes)
	case basetypes.TupleType:
		return types.TupleNull(slices.Clone(t.ElemTypes))
	case basetypes.ListType:
		return types.ListNull(t.ElemType)
	case basetypes.SetType:
		return types.SetNull(t.ElemType)
	case basetypes.MapType:
		return types.MapNull(t.ElemType)
	case basetypes.NumberType:
		return types.NumberNull()
	case basetypes.BoolType:
		return types.BoolNull()
	default:
		return types.StringNull()
	}
}
