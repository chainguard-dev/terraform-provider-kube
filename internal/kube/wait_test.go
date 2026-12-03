/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"strconv"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

func TestNewRevisionProgress(t *testing.T) {
	// deployment is mid-rollout: the controller has observed generation 2 and
	// counts updated pods of the new revision.
	deployment := func(replicas, updated int32, observed int64) *appsv1.Deployment {
		return &appsv1.Deployment{
			Name: "web", UID: k8stypes.UID("deploy-uid"), Generation: 2,
			Spec:   appsv1.DeploymentSpec{Replicas: &replicas},
			Status: appsv1.DeploymentStatus{ObservedGeneration: observed, UpdatedReplicas: updated},
		}
	}
	owner := deployment(3, 0, 2)
	replicaSet := func(revision int, owned bool, available int32) appsv1.ReplicaSet {
		rs := appsv1.ReplicaSet{
			Annotations: map[string]string{revisionAnnotation: strconv.Itoa(revision)},
			Status:      appsv1.ReplicaSetStatus{AvailableReplicas: available},
		}
		if owned {
			rs.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(owner, appsv1.SchemeGroupVersion.WithKind("Deployment"))}
		}
		return rs
	}

	for _, tc := range []struct {
		name         string
		deployment   *appsv1.Deployment
		replicaSets  []appsv1.ReplicaSet
		n            int64
		wantDone     bool
		wantProgress string
	}{{
		name:         "enough pods of the highest revision",
		deployment:   deployment(3, 1, 2),
		replicaSets:  []appsv1.ReplicaSet{replicaSet(1, true, 3), replicaSet(2, true, 1)},
		n:            1,
		wantDone:     true,
		wantProgress: "1 of 1 pods of the new revision available",
	}, {
		name:         "too few pods of the highest revision",
		deployment:   deployment(3, 1, 2),
		replicaSets:  []appsv1.ReplicaSet{replicaSet(1, true, 3), replicaSet(2, true, 1)},
		n:            2,
		wantProgress: "1 of 2 pods of the new revision available",
	}, {
		// A revert renumbers the earlier template's ReplicaSet above the
		// outgoing one and scales it back up. Its pods count as updated before
		// any is available, and the outgoing ReplicaSet's must not count.
		name:         "reverted template's renumbered ReplicaSet",
		deployment:   deployment(3, 3, 2),
		replicaSets:  []appsv1.ReplicaSet{replicaSet(2, true, 3), replicaSet(3, true, 0)},
		n:            1,
		wantProgress: "0 of 1 pods of the new revision available",
	}, {
		// A Recreate rollout scaling the old ReplicaSet down, or a paused
		// Deployment, has no new ReplicaSet: the highest revision is the
		// outgoing one, and the controller counts no updated pods.
		name:         "no new ReplicaSet yet",
		deployment:   deployment(3, 0, 2),
		replicaSets:  []appsv1.ReplicaSet{replicaSet(1, true, 3)},
		n:            1,
		wantProgress: "0 of 1 pods of the new revision available",
	}, {
		name:         "another owner's higher revision",
		deployment:   deployment(3, 3, 2),
		replicaSets:  []appsv1.ReplicaSet{replicaSet(5, false, 3), replicaSet(2, true, 0)},
		n:            1,
		wantProgress: "0 of 1 pods of the new revision available",
	}, {
		name:         "capped at the Deployment's replicas",
		deployment:   deployment(2, 2, 2),
		replicaSets:  []appsv1.ReplicaSet{replicaSet(1, true, 2)},
		n:            5,
		wantDone:     true,
		wantProgress: "2 of 2 pods of the new revision available",
	}, {
		name:         "controller behind",
		deployment:   deployment(3, 3, 1),
		replicaSets:  []appsv1.ReplicaSet{replicaSet(1, true, 3)},
		n:            1,
		wantProgress: "the controller hasn't observed the change yet",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			done, progress := newRevisionProgress(tc.deployment, tc.replicaSets, tc.n)
			if done != tc.wantDone || progress != tc.wantProgress {
				t.Errorf("newRevisionProgress: got = (%t, %q), want = (%t, %q)", done, progress, tc.wantDone, tc.wantProgress)
			}
		})
	}
}

func TestStaleDeadline(t *testing.T) {
	object := func(apiVersion, kind string, status map[string]any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind}}
		if status != nil {
			u.Object["status"] = status
		}
		return u
	}
	for _, tc := range []struct {
		name   string
		object *unstructured.Unstructured
		want   bool
	}{
		{"Deployment without pods of the new revision", object("apps/v1", "Deployment", map[string]any{"updatedReplicas": int64(0)}), true},
		{"Deployment without an updated count", object("apps/v1", "Deployment", map[string]any{}), true},
		{"Deployment with pods of the new revision", object("apps/v1", "Deployment", map[string]any{"updatedReplicas": int64(2)}), false},
		{"another kind", object("batch/v1", "Job", nil), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := staleDeadline(tc.object); got != tc.want {
				t.Errorf("staleDeadline: got = %t, want = %t", got, tc.want)
			}
		})
	}
}
