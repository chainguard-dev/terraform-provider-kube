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

// untilDeadline makes a poll that fails once the wait's deadline has passed
// unfinished instead, so the wait ends as a timeout and its error says what it
// was waiting for. A request can fail past the deadline before the context
// reports done: client-go's rate limiter refuses one it can't start in time.
func untilDeadline(condition wait.ConditionWithContextFunc) wait.ConditionWithContextFunc {
	return func(ctx context.Context) (bool, error) {
		done, err := condition(ctx)
		if err != nil && pastDeadline(ctx) {
			return false, nil
		}
		return done, err
	}
}

func pastDeadline(ctx context.Context) bool {
	if ctx.Err() != nil {
		return true
	}
	deadline, ok := ctx.Deadline()
	return ok && !time.Now().Before(deadline)
}

// waitReady polls the object until kstatus computes it Current, and fails
// early when kstatus computes it Failed and that is final.
func waitReady(ctx context.Context, ri dynamic.ResourceInterface, name string, timeout time.Duration) error {
	var last *status.Result
	err := wait.PollUntilContextTimeout(ctx, pollInterval, timeout, true, untilDeadline(func(ctx context.Context) (bool, error) {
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
		case res.Status == status.FailedStatus && failedIsFinal(u):
			return false, fmt.Errorf("object failed: %s", res.Message)
		default:
			return false, nil
		}
	}))
	if wait.Interrupted(err) && last != nil {
		return fmt.Errorf("%w (last status %s: %s)", err, last.Status, last.Message)
	}
	return err
}

// waitAvailable polls a Deployment until n pods of its new revision are
// available, or as many as it has replicas when that is fewer. A full rollout
// counts as done. It only waits on Deployments, whose Failed never ends the
// wait (see failedIsFinal). With scaleFromZero, it sets the replicas to 1
// whenever they are 0, which would otherwise count as done at once.
func waitAvailable(ctx context.Context, deployments, replicaSets dynamic.ResourceInterface, name string, n int64, scaleFromZero bool, timeout time.Duration) error {
	var progress string
	err := wait.PollUntilContextTimeout(ctx, pollInterval, timeout, true, untilDeadline(func(ctx context.Context) (bool, error) {
		u, err := deployments.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		// Whatever scales the Deployment may take it back to 0 before a new
		// pod is available, so this checks on every poll, not only the first.
		if replicas, found, _ := unstructured.NestedInt64(u.Object, "spec", "replicas"); scaleFromZero && found && replicas == 0 {
			progress = "scaling from 0 to 1 replica"
			return false, scaleToOne(ctx, deployments, name)
		}
		res, err := status.Compute(u)
		if err != nil {
			return false, err
		}
		if res.Status == status.CurrentStatus {
			return true, nil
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
	}))
	if wait.Interrupted(err) && progress != "" {
		return fmt.Errorf("%w (%s)", err, progress)
	}
	return err
}

// scaleToOne sets the Deployment's replicas to 1 through its scale
// subresource, which leaves the field to whatever else owns it rather than to
// the manifest. A conflict with another writer, such as an autoscaler, is
// left to the next poll, which reads the replicas again.
//
// It fails rather than skip the scaling when it isn't allowed: a wait that
// passed at zero would pass a revision that never starts.
func scaleToOne(ctx context.Context, deployments dynamic.ResourceInterface, name string) error {
	scale, err := deployments.Get(ctx, name, metav1.GetOptions{}, "scale")
	if err != nil {
		return scaleError(err)
	}
	if err := unstructured.SetNestedField(scale.Object, int64(1), "spec", "replicas"); err != nil {
		return fmt.Errorf("setting replicas: %w", err)
	}
	if _, err := deployments.Update(ctx, scale, metav1.UpdateOptions{FieldManager: fieldManager}, "scale"); err != nil && !apierrors.IsConflict(err) {
		return scaleError(err)
	}
	return nil
}

// scaleError explains a failure to scale from zero, naming the permission
// it takes when that is what's missing.
func scaleError(err error) error {
	if apierrors.IsForbidden(err) {
		return fmt.Errorf("scaling from 0 to 1, as the manifest leaves spec.replicas out, needs get and update on deployments/scale: %w", err)
	}
	return fmt.Errorf("scaling from 0 to 1: %w", err)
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

// failedIsFinal reports whether kstatus computing u Failed ends the wait. For
// a Deployment it never does: kstatus computes a Deployment Failed from its
// Progressing condition, which says nothing about which rollout it describes.
// The controller leaves the previous rollout's condition in place until a
// later sync replaces it, and the change can be observed before then, such
// as during a Recreate rollout's scale-down or on a revert that reuses a
// ReplicaSet, so a past deadline may not be this rollout's. A Deployment's
// wait runs until it is done or times out instead, which with the defaults
// (a 600s progress deadline and a 10m timeout) is no later.
func failedIsFinal(u *unstructured.Unstructured) bool {
	return u.GroupVersionKind().GroupKind() != (k8sschema.GroupKind{Group: "apps", Kind: "Deployment"})
}

// waitGone polls until the object no longer exists, and names the finalizers
// still holding it when it times out.
func waitGone(ctx context.Context, ri dynamic.ResourceInterface, name string, timeout time.Duration) error {
	var finalizers []string
	err := wait.PollUntilContextTimeout(ctx, pollInterval, timeout, true, untilDeadline(func(ctx context.Context) (bool, error) {
		u, err := ri.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		finalizers = u.GetFinalizers()
		return false, nil
	}))
	if err != nil && len(finalizers) > 0 {
		return fmt.Errorf("%w (finalizers still set: %s)", err, strings.Join(finalizers, ", "))
	}
	return err
}
