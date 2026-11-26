/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"context"
	"errors"
	"strings"
	"testing"

	"k8s.io/client-go/rest"
)

func TestClusterSetRemembersConnectionFailures(t *testing.T) {
	var calls int
	set := newClusterSet(map[string]clusterSpec{
		"us-central1": {typ: "gke", project: "p", location: "us-central1", name: "c"},
	}, func(context.Context, clusterSpec) (*rest.Config, error) {
		calls++
		return nil, errors.New("cluster not found")
	})

	for range 3 {
		_, err := set.client(t.Context(), "us-central1")
		if want := `connecting to cluster "us-central1" (gke cluster projects/p/locations/us-central1/clusters/c): cluster not found`; err == nil || err.Error() != want {
			t.Fatalf("error: got = %v, want = %q", err, want)
		}
	}
	if got, want := calls, 1; got != want {
		t.Errorf("connect calls: got = %d, want = %d", got, want)
	}
}

func TestClusterSetUnconfiguredKey(t *testing.T) {
	set := newClusterSet(nil, func(context.Context, clusterSpec) (*rest.Config, error) {
		t.Fatal("connect called for an unconfigured cluster")
		return nil, nil
	})
	_, err := set.client(t.Context(), "gone")
	if !errors.Is(err, errNotConfigured) {
		t.Fatalf("error: got = %v, want errNotConfigured", err)
	}
	if !strings.Contains(err.Error(), "terraform state rm") {
		t.Errorf("error: got = %q, want it to name terraform state rm", err)
	}
}

func TestClusterSpecString(t *testing.T) {
	tests := []struct {
		name string
		spec clusterSpec
		want string
	}{{
		name: "gke",
		spec: clusterSpec{typ: "gke", project: "p", location: "us-east4", name: "c"},
		want: "gke cluster projects/p/locations/us-east4/clusters/c",
	}, {
		name: "eks",
		spec: clusterSpec{typ: "eks", location: "us-west-2", name: "c"},
		want: "eks cluster c in us-west-2",
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.spec.String(); got != tc.want {
				t.Errorf("String: got = %q, want = %q", got, tc.want)
			}
		})
	}
}
