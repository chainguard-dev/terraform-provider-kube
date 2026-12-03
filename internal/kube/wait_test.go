/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

func TestNewRevisionProgress(t *testing.T) {
	template := func(image string) corev1.PodTemplateSpec {
		return corev1.PodTemplateSpec{
			Labels: map[string]string{"app": "web"},
			Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: image}}},
		}
	}
	deployment := func(image string, replicas int32, observed int64) *appsv1.Deployment {
		return &appsv1.Deployment{
			Name: "web", UID: k8stypes.UID("deploy-uid"), Generation: 2,
			Spec:   appsv1.DeploymentSpec{Replicas: &replicas, Template: template(image)},
			Status: appsv1.DeploymentStatus{ObservedGeneration: observed},
		}
	}
	// toMap is a template as the API server returns it.
	toMap := func(tpl corev1.PodTemplateSpec) map[string]any {
		t.Helper()
		m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&tpl)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	owner := deployment("a", 3, 2)
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	replicaSet := func(image string, owned bool, age time.Duration, available int32) listedReplicaSet {
		rs := appsv1.ReplicaSet{
			CreationTimestamp: metav1.NewTime(created.Add(-age)),
			Spec:              appsv1.ReplicaSetSpec{Template: template(image)},
			Status:            appsv1.ReplicaSetStatus{AvailableReplicas: available},
		}
		// The controller labels each ReplicaSet's pods with its template hash.
		rs.Spec.Template.Labels[appsv1.DefaultDeploymentUniqueLabelKey] = "hash-" + image
		if owned {
			rs.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(owner, appsv1.SchemeGroupVersion.WithKind("Deployment"))}
		}
		return listedReplicaSet{ReplicaSet: rs, template: toMap(rs.Spec.Template)}
	}

	for _, tc := range []struct {
		name         string
		deployment   *appsv1.Deployment
		template     map[string]any // the Deployment's template when not nil
		replicaSets  []listedReplicaSet
		n            int64
		wantDone     bool
		wantProgress string
	}{{
		name:         "enough pods of the new template",
		deployment:   deployment("a", 3, 2),
		replicaSets:  []listedReplicaSet{replicaSet("b", true, time.Hour, 3), replicaSet("a", true, 0, 1)},
		n:            1,
		wantDone:     true,
		wantProgress: "1 of 1 pods of the new revision available",
	}, {
		name:         "too few pods of the new template",
		deployment:   deployment("a", 3, 2),
		replicaSets:  []listedReplicaSet{replicaSet("b", true, time.Hour, 3), replicaSet("a", true, 0, 1)},
		n:            2,
		wantProgress: "1 of 2 pods of the new revision available",
	}, {
		// A revert reuses the earlier template's ReplicaSet; the outgoing one
		// is fully available and must not count.
		name:         "reverted template counts only its own ReplicaSet",
		deployment:   deployment("a", 3, 2),
		replicaSets:  []listedReplicaSet{replicaSet("a", true, time.Hour, 0), replicaSet("b", true, 0, 3)},
		n:            1,
		wantProgress: "0 of 1 pods of the new revision available",
	}, {
		// A paused Deployment gets no ReplicaSet for its new template.
		name:         "no ReplicaSet for the new template yet",
		deployment:   deployment("a", 3, 2),
		replicaSets:  []listedReplicaSet{replicaSet("b", true, time.Hour, 3)},
		n:            1,
		wantProgress: "0 of 1 pods of the new revision available",
	}, {
		name:         "another owner's ReplicaSet",
		deployment:   deployment("a", 3, 2),
		replicaSets:  []listedReplicaSet{replicaSet("a", false, 0, 3)},
		n:            1,
		wantProgress: "0 of 1 pods of the new revision available",
	}, {
		name:         "the oldest matching ReplicaSet counts",
		deployment:   deployment("a", 3, 2),
		replicaSets:  []listedReplicaSet{replicaSet("a", true, 0, 3), replicaSet("a", true, time.Hour, 1)},
		n:            2,
		wantProgress: "1 of 2 pods of the new revision available",
	}, {
		name:       "a tie on creation time goes to the first name",
		deployment: deployment("a", 3, 2),
		replicaSets: func() []listedReplicaSet {
			later, earlier := replicaSet("a", true, 0, 1), replicaSet("a", true, 0, 3)
			later.Name, earlier.Name = "web-b", "web-a"
			return []listedReplicaSet{later, earlier}
		}(),
		n:            3,
		wantDone:     true,
		wantProgress: "3 of 3 pods of the new revision available",
	}, {
		// A field this client's types don't know survives in the raw template,
		// so the outgoing ReplicaSet without it doesn't match.
		name:       "a field the client doesn't know",
		deployment: deployment("a", 3, 2),
		template: func() map[string]any {
			m := toMap(template("a"))
			if err := unstructured.SetNestedField(m, "x", "spec", "futureField"); err != nil {
				t.Fatal(err)
			}
			return m
		}(),
		replicaSets:  []listedReplicaSet{replicaSet("a", true, time.Hour, 3)},
		n:            1,
		wantProgress: "0 of 1 pods of the new revision available",
	}, {
		name:         "capped at the Deployment's replicas",
		deployment:   deployment("a", 2, 2),
		replicaSets:  []listedReplicaSet{replicaSet("a", true, 0, 2)},
		n:            5,
		wantDone:     true,
		wantProgress: "2 of 2 pods of the new revision available",
	}, {
		name:         "controller behind",
		deployment:   deployment("a", 3, 1),
		replicaSets:  []listedReplicaSet{replicaSet("a", true, 0, 3)},
		n:            1,
		wantProgress: "the controller hasn't observed the change yet",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			tpl := tc.template
			if tpl == nil {
				tpl = toMap(tc.deployment.Spec.Template)
			}
			done, progress := newRevisionProgress(tc.deployment, tpl, tc.replicaSets, tc.n)
			if done != tc.wantDone || progress != tc.wantProgress {
				t.Errorf("newRevisionProgress: got = (%t, %q), want = (%t, %q)", done, progress, tc.wantDone, tc.wantProgress)
			}
		})
	}
}
