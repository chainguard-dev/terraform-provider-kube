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
	// revisionAnnotation is the revision the Deployment controller numbers a
	// Deployment and each of its ReplicaSets with.
	revisionAnnotation = "deployment.kubernetes.io/revision"
)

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

// waitAvailable polls a Deployment until n pods of its current revision are
// available, or as many as it has replicas when that is fewer. A full rollout
// counts as done, and a rollout kstatus computes Failed, such as one past its
// progress deadline, fails early.
func waitAvailable(ctx context.Context, deployments, replicaSets dynamic.ResourceInterface, name string, n int64, timeout time.Duration) error {
	last := "the controller hasn't observed the change yet"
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
		if d.Status.ObservedGeneration < d.Generation {
			return false, nil
		}
		selector, err := metav1.LabelSelectorAsSelector(d.Spec.Selector)
		if err != nil {
			return false, fmt.Errorf("parsing selector: %w", err)
		}
		list, err := replicaSets.List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
		if err != nil {
			return false, fmt.Errorf("listing ReplicaSets: %w", err)
		}
		available, err := availableOfRevision(&d, list.Items)
		if err != nil {
			return false, err
		}
		want := n
		if d.Spec.Replicas != nil {
			want = min(n, int64(*d.Spec.Replicas))
		}
		last = fmt.Sprintf("%d of %d pods of the new revision available", available, want)
		return available >= want, nil
	})
	if err != nil {
		return fmt.Errorf("%w (%s)", err, last)
	}
	return nil
}

// availableOfRevision returns the available pods of the ReplicaSet that d
// controls at d's current revision, or 0 before the controller creates it.
func availableOfRevision(d *appsv1.Deployment, replicaSets []unstructured.Unstructured) (int64, error) {
	revision := d.Annotations[revisionAnnotation]
	if revision == "" {
		return 0, nil
	}
	for _, item := range replicaSets {
		var rs appsv1.ReplicaSet
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(item.Object, &rs); err != nil {
			return 0, fmt.Errorf("decoding ReplicaSet: %w", err)
		}
		if metav1.IsControlledBy(&rs, d) && rs.Annotations[revisionAnnotation] == revision {
			return int64(rs.Status.AvailableReplicas), nil
		}
	}
	return 0, nil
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
