/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8sschema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/cli-utils/pkg/kstatus/status"
)

const (
	pollInterval = 2 * time.Second
	// revisionAnnotation is the revision the Deployment controller numbers each
	// of a Deployment's ReplicaSets with.
	revisionAnnotation = "deployment.kubernetes.io/revision"
)

var replicaSetsResource = k8sschema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}

// waitReady polls the object until kstatus computes it Current, and fails
// early when kstatus computes it Failed, unless the failure is a stale
// progress deadline.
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
		switch {
		case res.Status == status.CurrentStatus:
			return true, nil
		case res.Status == status.FailedStatus && !staleDeadline(u):
			return false, fmt.Errorf("object failed: %s", res.Message)
		default:
			return false, nil
		}
	})
	if wait.Interrupted(err) && last != nil {
		return fmt.Errorf("%w (last status %s: %s)", err, last.Status, last.Message)
	}
	return err
}

// waitAvailable polls a Deployment until n pods of its new revision are
// available, or as many as it has replicas when that is fewer. A full rollout
// counts as done, and a rollout kstatus computes Failed, such as one past its
// progress deadline, fails early unless the deadline is stale.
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
		switch {
		case res.Status == status.CurrentStatus:
			return true, nil
		case res.Status == status.FailedStatus && !staleDeadline(u):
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
		listed := make([]appsv1.ReplicaSet, len(list.Items))
		for i, item := range list.Items {
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(item.Object, &listed[i]); err != nil {
				return false, fmt.Errorf("decoding ReplicaSet: %w", err)
			}
		}
		var done bool
		done, progress = newRevisionProgress(&d, listed, n)
		return done, nil
	})
	if wait.Interrupted(err) && progress != "" {
		return fmt.Errorf("%w (%s)", err, progress)
	}
	return err
}

// newRevisionProgress reports whether n pods of d's new revision are
// available, capped at d's replicas, with a description of the progress.
//
// It relies on two things the Deployment controller maintains rather than
// working out the new ReplicaSet itself. The controller numbers the new
// revision's ReplicaSet above all others before it reports the change
// observed, renumbering a reused one when a rollout returns to an earlier
// template, so the ReplicaSet d controls with the highest revision is the new
// one. And status.updatedReplicas, which the controller writes together with
// observedGeneration, counts the new ReplicaSet's pods: it is 0 while no new
// ReplicaSet exists yet, such as during a Recreate rollout's scale-down or
// while d is paused, when the highest revision is still the outgoing one.
// Counting no more than updatedReplicas keeps those pods from counting as new.
func newRevisionProgress(d *appsv1.Deployment, replicaSets []appsv1.ReplicaSet, n int64) (bool, string) {
	if d.Status.ObservedGeneration < d.Generation {
		return false, "the controller hasn't observed the change yet"
	}
	want := n
	if d.Spec.Replicas != nil {
		want = min(n, int64(*d.Spec.Replicas))
	}
	var newRS *appsv1.ReplicaSet
	newest := int64(-1)
	for i := range replicaSets {
		rs := &replicaSets[i]
		if !metav1.IsControlledBy(rs, d) {
			continue
		}
		if revision, err := strconv.ParseInt(rs.Annotations[revisionAnnotation], 10, 64); err == nil && revision > newest {
			newRS, newest = rs, revision
		}
	}
	var available int64
	if newRS != nil {
		available = min(int64(newRS.Status.AvailableReplicas), int64(d.Status.UpdatedReplicas))
	}
	return available >= want, fmt.Sprintf("%d of %d pods of the new revision available", available, want)
}

// staleDeadline reports whether a Failed status may describe the rollout
// before this one: a Deployment with no pods of the new revision yet. A
// Recreate rollout first scales the old ReplicaSet down and reports the
// change observed before it creates the new one, and until then it keeps the
// Progressing condition the previous rollout left, which may be past its
// deadline. The controller replaces that condition when it creates the new
// ReplicaSet, before the ReplicaSet has pods, so once updatedReplicas is above
// 0 a deadline failure is the current rollout's. A rollout that never gets a
// pod of its new revision therefore runs until the timeout.
func staleDeadline(u *unstructured.Unstructured) bool {
	if u.GroupVersionKind().GroupKind() != (k8sschema.GroupKind{Group: "apps", Kind: "Deployment"}) {
		return false
	}
	updated, _, _ := unstructured.NestedInt64(u.Object, "status", "updatedReplicas")
	return updated == 0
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
