/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

func TestClusterSpecFor(t *testing.T) {
	tests := []struct {
		name    string
		cluster clusterModel
		want    clusterSpec
		wantErr string
	}{{
		name:    "gke",
		cluster: clusterModel{Type: types.StringValue("gke"), Project: types.StringValue("p"), Location: types.StringValue("us-central1"), Name: types.StringValue("c")},
		want:    clusterSpec{typ: "gke", project: "p", location: "us-central1", name: "c"},
	}, {
		name:    "gke without project",
		cluster: clusterModel{Type: types.StringValue("gke"), Project: types.StringNull(), Location: types.StringValue("us-central1"), Name: types.StringValue("c")},
		wantErr: `type "gke" needs a project`,
	}, {
		name:    "gke through its dns endpoint",
		cluster: clusterModel{Type: types.StringValue("gke"), Project: types.StringValue("p"), Location: types.StringValue("us-central1"), Name: types.StringValue("c"), DNSEndpoint: types.BoolValue(true)},
		want:    clusterSpec{typ: "gke", project: "p", location: "us-central1", name: "c", dnsEndpoint: true},
	}, {
		name:    "gke as a service account",
		cluster: clusterModel{Type: types.StringValue("gke"), Project: types.StringValue("p"), Location: types.StringValue("us-central1"), Name: types.StringValue("c"), Impersonate: types.StringValue("plan@p.iam.gserviceaccount.com")},
		want:    clusterSpec{typ: "gke", project: "p", location: "us-central1", name: "c", impersonate: "plan@p.iam.gserviceaccount.com"},
	}, {
		name:    "gke with an empty service account",
		cluster: clusterModel{Type: types.StringValue("gke"), Project: types.StringValue("p"), Location: types.StringValue("us-central1"), Name: types.StringValue("c"), Impersonate: types.StringValue("")},
		wantErr: "impersonate_service_account is empty",
	}, {
		name:    "eks",
		cluster: clusterModel{Type: types.StringValue("eks"), Project: types.StringNull(), Location: types.StringValue("us-west-2"), Name: types.StringValue("c")},
		want:    clusterSpec{typ: "eks", location: "us-west-2", name: "c"},
	}, {
		name:    "eks with project",
		cluster: clusterModel{Type: types.StringValue("eks"), Project: types.StringValue("p"), Location: types.StringValue("us-west-2"), Name: types.StringValue("c")},
		wantErr: `type "eks" takes no project`,
	}, {
		name:    "eks with dns_endpoint",
		cluster: clusterModel{Type: types.StringValue("eks"), Project: types.StringNull(), Location: types.StringValue("us-west-2"), Name: types.StringValue("c"), DNSEndpoint: types.BoolValue(false)},
		wantErr: `type "eks" takes no dns_endpoint`,
	}, {
		name:    "eks with impersonate_service_account",
		cluster: clusterModel{Type: types.StringValue("eks"), Project: types.StringNull(), Location: types.StringValue("us-west-2"), Name: types.StringValue("c"), Impersonate: types.StringValue("plan@p.iam.gserviceaccount.com")},
		wantErr: `type "eks" takes no impersonate_service_account`,
	}, {
		name:    "unknown type",
		cluster: clusterModel{Type: types.StringValue("aks"), Project: types.StringNull(), Location: types.StringValue("l"), Name: types.StringValue("c")},
		wantErr: `unsupported type "aks"`,
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := clusterSpecFor(tc.cluster)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error: got = %v, want = %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("clusterSpecFor: %v", err)
			}
			if diff := cmp.Diff(tc.want, got, cmp.AllowUnexported(clusterSpec{})); diff != "" {
				t.Errorf("clusterSpecFor (-want, +got):\n%s", diff)
			}
		})
	}
}

// A configuration without a provider block plans while it creates no
// kube_manifest, as one carrying a module with count = 0 does, and a resource
// that names a cluster then fails at plan instead of the provider failing to
// configure. Nothing reaches a cluster, so this runs without TF_ACC.
func TestProviderWithoutClusters(t *testing.T) {
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			Config: `
resource "kube_manifest" "unused" {
  count   = 0
  cluster = "test"
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = "unused", namespace = "default" }
  }
}
`,
			PlanOnly: true,
		}, {
			Config: `
resource "kube_manifest" "test" {
  cluster = "test"
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = "test", namespace = "default" }
  }
}
`,
			PlanOnly:    true,
			ExpectError: literal("not in the provider's clusters map"),
		}},
	})
}
