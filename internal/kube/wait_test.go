/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

func TestAvailableOfRevision(t *testing.T) {
	d := &appsv1.Deployment{
		Name:        "web",
		UID:         k8stypes.UID("deploy-uid"),
		Annotations: map[string]string{revisionAnnotation: "2"}}
	owned := []metav1.OwnerReference{*metav1.NewControllerRef(d, appsv1.SchemeGroupVersion.WithKind("Deployment"))}
	replicaSet := func(revision string, owners []metav1.OwnerReference, available int32) unstructured.Unstructured {
		t.Helper()
		obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&appsv1.ReplicaSet{
			Annotations: map[string]string{revisionAnnotation: revision}, OwnerReferences: owners,
			Status: appsv1.ReplicaSetStatus{AvailableReplicas: available},
		})
		if err != nil {
			t.Fatal(err)
		}
		return unstructured.Unstructured{Object: obj}
	}

	for _, tc := range []struct {
		name        string
		deployment  *appsv1.Deployment
		replicaSets []unstructured.Unstructured
		want        int64
	}{{
		name:        "current revision counts",
		deployment:  d,
		replicaSets: []unstructured.Unstructured{replicaSet("1", owned, 5), replicaSet("2", owned, 3)},
		want:        3,
	}, {
		name:        "only an older revision",
		deployment:  d,
		replicaSets: []unstructured.Unstructured{replicaSet("1", owned, 5)},
	}, {
		name:        "another owner's ReplicaSet",
		deployment:  d,
		replicaSets: []unstructured.Unstructured{replicaSet("2", nil, 3)},
	}, {
		name:        "no revision yet",
		deployment:  &appsv1.Deployment{UID: d.UID},
		replicaSets: []unstructured.Unstructured{replicaSet("2", owned, 3)},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := availableOfRevision(tc.deployment, tc.replicaSets)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("availableOfRevision: got = %d, want = %d", got, tc.want)
			}
		})
	}
}
