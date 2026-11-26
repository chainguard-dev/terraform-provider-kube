/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package kube implements a Terraform provider that applies Kubernetes
// manifests to several clusters from one provider configuration.
//
// The provider block names every cluster once. Each kube_manifest resource
// names its cluster and carries its object as an HCL value, not a JSON
// string, so plans diff field by field. Objects are written with server-side
// apply under one field manager: fields dropped from a manifest are pruned by
// the API server, and fields another manager owns (an autoscaler's replicas,
// for example) are left alone as long as the manifest does not set them.
//
// Drift is detected only on the fields a manifest sets: Read projects the live
// object onto the shape of the stored manifest. Clients are created lazily, on
// a resource's first use of its cluster, so a configuration whose resources
// touch one cluster never contacts the others.
package kube
