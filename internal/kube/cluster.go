/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	container "google.golang.org/api/container/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
)

const cloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"

type clusterSpec struct {
	typ      string
	project  string
	location string
	name     string
}

// String names the cluster the way its cloud does.
func (s clusterSpec) String() string {
	if s.typ == "gke" {
		return fmt.Sprintf("gke cluster projects/%s/locations/%s/clusters/%s", s.project, s.location, s.name)
	}
	return fmt.Sprintf("%s cluster %s in %s", s.typ, s.name, s.location)
}

// clusterClient is what resources use to talk to one cluster.
type clusterClient struct {
	dynamic dynamic.Interface
	mapper  *restmapper.DeferredDiscoveryRESTMapper
}

// connectFunc returns the client configuration for one cluster.
type connectFunc func(context.Context, clusterSpec) (*rest.Config, error)

// clusterSet holds the configured clusters and connects to each on first use.
// It is safe for concurrent use.
type clusterSet struct {
	specs   map[string]clusterSpec
	connect connectFunc

	mu      sync.Mutex
	clients map[string]*clusterClient
	// failed holds connection errors, so a run against a cluster that isn't
	// there yet looks it up once rather than once per resource.
	failed map[string]error
}

func newClusterSet(specs map[string]clusterSpec, connect connectFunc) *clusterSet {
	return &clusterSet{
		specs:   specs,
		connect: connect,
		clients: make(map[string]*clusterClient, len(specs)),
		failed:  make(map[string]error),
	}
}

// errNotConfigured reports a cluster key missing from the provider's map.
var errNotConfigured = errors.New("not in the provider's clusters map")

// errClusterNotReady reports a cluster that doesn't exist yet or has no
// endpoint yet, such as one a configuration that isn't applied yet creates.
var errClusterNotReady = errors.New("cluster doesn't exist yet")

func (s *clusterSet) client(ctx context.Context, key string) (*clusterClient, error) {
	spec, ok := s.specs[key]
	if !ok {
		return nil, fmt.Errorf("cluster %q is %w. Keep it there until its kube_manifest resources are destroyed, "+
			"or, if the cluster no longer exists, remove them from state with terraform state rm", key, errNotConfigured)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.clients[key]; ok {
		return c, nil
	}
	if err, ok := s.failed[key]; ok {
		return nil, err
	}
	c, err := s.connectClient(ctx, spec)
	if err != nil {
		err = fmt.Errorf("connecting to cluster %q (%s): %w", key, spec, err)
		s.failed[key] = err
		return nil, err
	}
	s.clients[key] = c
	return c, nil
}

func (s *clusterSet) connectClient(ctx context.Context, spec clusterSpec) (*clusterClient, error) {
	cfg, err := s.connect(ctx, spec)
	if err != nil {
		return nil, err
	}
	return newClusterClient(cfg)
}

func newClusterClient(cfg *rest.Config) (*clusterClient, error) {
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	disc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return &clusterClient{
		dynamic: dyn,
		mapper:  restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(disc)),
	}, nil
}

// connectCluster returns the client configuration for a cluster of any
// supported type.
func connectCluster(ctx context.Context, spec clusterSpec) (*rest.Config, error) {
	switch spec.typ {
	case "gke":
		return connectGKE(ctx, spec)
	case "eks":
		return connectEKS(ctx, spec)
	default:
		return nil, fmt.Errorf("unsupported cluster type %q", spec.typ)
	}
}

// connectGKE looks up the cluster's endpoint and CA and authenticates with the
// ambient Google credentials, which GKE accepts as bearer tokens. opts reach
// only the GKE API client, so tests can point it at a fake.
func connectGKE(ctx context.Context, spec clusterSpec, opts ...option.ClientOption) (*rest.Config, error) {
	// The token source outlives this call: rest clients use it for every
	// request, long after the provider's configure context is gone.
	ts, err := google.DefaultTokenSource(context.WithoutCancel(ctx), cloudPlatformScope)
	if err != nil {
		return nil, fmt.Errorf("finding Google credentials: %w", err)
	}

	svc, err := container.NewService(ctx, opts...)
	if err != nil {
		return nil, err
	}
	cluster, err := svc.Projects.Locations.Clusters.Get(
		fmt.Sprintf("projects/%s/locations/%s/clusters/%s", spec.project, spec.location, spec.name),
	).Context(ctx).Do()
	if apiErr, ok := errors.AsType[*googleapi.Error](err); ok && apiErr.Code == http.StatusNotFound {
		return nil, fmt.Errorf("describing cluster: %w: %w", errClusterNotReady, err)
	}
	if err != nil {
		return nil, fmt.Errorf("describing cluster: %w", err)
	}
	if cluster.Endpoint == "" || cluster.MasterAuth == nil {
		return nil, fmt.Errorf("%w: cluster has no endpoint yet", errClusterNotReady)
	}
	ca, err := base64.StdEncoding.DecodeString(cluster.MasterAuth.ClusterCaCertificate)
	if err != nil {
		return nil, fmt.Errorf("decoding cluster CA: %w", err)
	}

	return &rest.Config{
		Host:   "https://" + cluster.Endpoint,
		CAData: ca,
		WrapTransport: func(rt http.RoundTripper) http.RoundTripper {
			return &oauth2.Transport{Source: ts, Base: rt}
		},
		QPS:   50,
		Burst: 100,
	}, nil
}
