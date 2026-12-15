/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

// deadlineClient serves a Deployment whose new revision has no available pod
// and no ReplicaSets. Its second Get is held until the wait's deadline and then
// refused, as client-go's rate limiter refuses a request it can't start in
// time, with an error that isn't the context's.
type deadlineClient struct {
	dynamic.ResourceInterface
	gets int
}

func (c *deadlineClient) Get(ctx context.Context, name string, _ metav1.GetOptions, _ ...string) (*unstructured.Unstructured, error) {
	c.gets++
	if c.gets > 1 {
		<-ctx.Done()
		return nil, errors.New("client rate limiter Wait returned an error: rate: Wait(n=1) would exceed context deadline")
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata":   map[string]any{"name": name, "generation": int64(2)},
		"spec": map[string]any{
			"replicas": int64(1),
			"selector": map[string]any{"matchLabels": map[string]any{"app": name}},
		},
		"status": map[string]any{"observedGeneration": int64(2), "replicas": int64(1), "updatedReplicas": int64(1)},
	}}, nil
}

func (c *deadlineClient) List(context.Context, metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	return &unstructured.UnstructuredList{}, nil
}

func TestWaitAvailableReportsProgressWhenARequestFailsAtTheDeadline(t *testing.T) {
	client := &deadlineClient{}
	start := time.Now()
	err := waitAvailable(t.Context(), client, client, "web", 1, true, 3*time.Second)
	if err == nil {
		t.Fatal("waitAvailable: got nil, want a timeout")
	}
	if want := regexp.MustCompile(`^context deadline exceeded \(0 of 1 pods of the new revision available\)$`); !want.MatchString(err.Error()) {
		t.Errorf("waitAvailable error = %q, want it to match %q", err, want)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("waitAvailable took %v, want it to end at its 3s timeout", elapsed)
	}
}
