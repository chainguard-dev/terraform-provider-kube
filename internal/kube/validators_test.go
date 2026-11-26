/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func TestDurationValidator(t *testing.T) {
	tests := []struct {
		name    string
		value   types.String
		wantErr bool
	}{
		{name: "minutes", value: types.StringValue("10m")},
		{name: "compound", value: types.StringValue("1h30m")},
		{name: "unknown", value: types.StringUnknown()},
		{name: "null", value: types.StringNull()},
		{name: "space", value: types.StringValue("5 m"), wantErr: true},
		{name: "no unit", value: types.StringValue("10"), wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var resp validator.StringResponse
			durationValidator{}.ValidateString(t.Context(), validator.StringRequest{Path: path.Root("timeout"), ConfigValue: tc.value}, &resp)
			if got := resp.Diagnostics.HasError(); got != tc.wantErr {
				t.Errorf("error: got = %t, want = %t (%v)", got, tc.wantErr, resp.Diagnostics)
			}
		})
	}
}
