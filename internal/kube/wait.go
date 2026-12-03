/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"context"
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8sschema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/cli-utils/pkg/kstatus/status"
)

const pollInterval = 2 * time.Second

var replicaSetsResource = k8sschema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}

// waitReady polls the object until kstatus computes it Current, and fails
// early when kstatus computes it Failed.
func waitReady(ctx context.Context, ri dynamic.ResourceInterface, name string, timeout time.Duration) error {
	var last *status.Result
	err := wait.PollUntilContextTimeout(ctx, pollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		u, err := ri.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		res, err := status.Compute(u)
		if err != nil {
			return false, err
		}
		last = res
		switch res.Status {
		case status.CurrentStatus:
			return true, nil
		case status.FailedStatus:
			return false, fmt.Errorf("object failed: %s", res.Message)
		default:
			return false, nil
		}
	})
	if err != nil && last != nil {
		return fmt.Errorf("%w (last status %s: %s)", err, last.Status, last.Message)
	}
	return err
}

// waitAvailable polls a Deployment until n pods of its new revision are
// available, or as many as it has replicas when that is fewer. A full rollout
// counts as done, and a rollout kstatus computes Failed, such as one past its
// progress deadline, fails early.
func waitAvailable(ctx context.Context, deployments, replicaSets dynamic.ResourceInterface, name string, n int64, timeout time.Duration) error {
	var progress string
	err := wait.PollUntilContextTimeout(ctx, pollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		u, err := deployments.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		res, err := status.Compute(u)
		if err != nil {
			return false, err
		}
		switch res.Status {
		case status.CurrentStatus:
			return true, nil
		case status.FailedStatus:
			return false, fmt.Errorf("object failed: %s", res.Message)
		}
		var d appsv1.Deployment
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &d); err != nil {
			return false, fmt.Errorf("decoding Deployment: %w", err)
		}
		selector, err := metav1.LabelSelectorAsSelector(d.Spec.Selector)
		if err != nil {
			return false, fmt.Errorf("parsing selector: %w", err)
		}
		list, err := replicaSets.List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
		if err != nil {
			return false, fmt.Errorf("listing ReplicaSets: %w", err)
		}
		listed := make([]listedReplicaSet, len(list.Items))
		for i, item := range list.Items {
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(item.Object, &listed[i].ReplicaSet); err != nil {
				return false, fmt.Errorf("decoding ReplicaSet: %w", err)
			}
			listed[i].template, _, _ = unstructured.NestedMap(item.Object, "spec", "template")
		}
		template, _, _ := unstructured.NestedMap(u.Object, "spec", "template")
		var done bool
		done, progress = newRevisionProgress(&d, template, listed, n)
		return done, nil
	})
	if wait.Interrupted(err) && progress != "" {
		return fmt.Errorf("%w (%s)", err, progress)
	}
	return err
}

// listedReplicaSet is a ReplicaSet with its pod template as the API server
// returned it.
type listedReplicaSet struct {
	appsv1.ReplicaSet
	template map[string]any
}

// newRevisionProgress reports whether n pods of d's new revision are
// available, capped at d's replicas, with a description of the progress.
// template is d's pod template as the API server returned it.
//
// It finds the new revision's ReplicaSet the way the Deployment controller does
// (FindNewReplicaSet in k8s.io/kubernetes/pkg/controller/deployment/util): the
// oldest ReplicaSet d controls whose pod template equals d's, ignoring the
// pod-template-hash label, with ties broken by name. That package isn't meant
// to be imported, so this copies the rule. The revision annotation can't stand
// in for it: when a rollout returns to an earlier template, the controller
// reuses that template's ReplicaSet and renumbers it, but sets d's annotation
// only on a later sync, and a paused Deployment keeps the old ReplicaSet's
// revision. In both cases the annotation names the outgoing ReplicaSet, whose
// pods would count as new.
//
// The templates are compared as the API server returned them rather than as
// decoded structs: decoding drops fields this client's types don't know, and
// an apply that changes only such a field would otherwise match the outgoing
// ReplicaSet too.
func newRevisionProgress(d *appsv1.Deployment, template map[string]any, replicaSets []listedReplicaSet, n int64) (bool, string) {
	if d.Status.ObservedGeneration < d.Generation {
		return false, "the controller hasn't observed the change yet"
	}
	want := n
	if d.Spec.Replicas != nil {
		want = min(n, int64(*d.Spec.Replicas))
	}
	var newRS *appsv1.ReplicaSet
	for i := range replicaSets {
		rs := &replicaSets[i].ReplicaSet
		if !metav1.IsControlledBy(rs, d) || !sameTemplate(replicaSets[i].template, template) {
			continue
		}
		if newRS == nil || olderReplicaSet(rs, newRS) {
			newRS = rs
		}
	}
	var available int64
	if newRS != nil {
		available = int64(newRS.Status.AvailableReplicas)
	}
	return available >= want, fmt.Sprintf("%d of %d pods of the new revision available", available, want)
}

// olderReplicaSet reports whether a sorts before b in the controller's
// ReplicaSetsByCreationTimestamp order: by creation time, then by name.
func olderReplicaSet(a, b *appsv1.ReplicaSet) bool {
	if a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.Name < b.Name
	}
	return a.CreationTimestamp.Before(&b.CreationTimestamp)
}

// sameTemplate reports whether two pod templates are the same apart from the
// pod-template-hash label the Deployment controller adds to its ReplicaSets,
// as the controller's EqualIgnoreHash compares them.
func sameTemplate(a, b map[string]any) bool {
	a, b = runtime.DeepCopyJSON(a), runtime.DeepCopyJSON(b)
	unstructured.RemoveNestedField(a, "metadata", "labels", appsv1.DefaultDeploymentUniqueLabelKey)
	unstructured.RemoveNestedField(b, "metadata", "labels", appsv1.DefaultDeploymentUniqueLabelKey)
	return equality.Semantic.DeepEqual(a, b)
}

// waitGone polls until the object no longer exists, and names the finalizers
// still holding it when it times out.
func waitGone(ctx context.Context, ri dynamic.ResourceInterface, name string, timeout time.Duration) error {
	var finalizers []string
	err := wait.PollUntilContextTimeout(ctx, pollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		u, err := ri.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		finalizers = u.GetFinalizers()
		return false, nil
	})
	if err != nil && len(finalizers) > 0 {
		return fmt.Errorf("%w (finalizers still set: %s)", err, strings.Join(finalizers, ", "))
	}
	return err
}
