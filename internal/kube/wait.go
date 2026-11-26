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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/cli-utils/pkg/kstatus/status"
)

const pollInterval = 2 * time.Second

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
