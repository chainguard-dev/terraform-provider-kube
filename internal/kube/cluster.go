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
	"slices"
	"sync"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	container "google.golang.org/api/container/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/impersonate"
	"google.golang.org/api/option"
	htransport "google.golang.org/api/transport/http"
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
	// dnsEndpoint connects a gke cluster through its DNS endpoint rather than
	// its IP endpoint.
	dnsEndpoint bool
	// impersonate is the service account a gke cluster is reached as, through
	// the ambient credentials, or empty to use those credentials directly.
	impersonate string
}

// String names the cluster the way its cloud does, and the account a gke
// cluster is reached as when that isn't the ambient one.
func (s clusterSpec) String() string {
	if s.typ == "gke" {
		name := fmt.Sprintf("gke cluster projects/%s/locations/%s/clusters/%s", s.project, s.location, s.name)
		if s.impersonate != "" {
			name += " as " + s.impersonate
		}
		return name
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
		return connectGKE(ctx, spec, gkeClientOptions{})
	case "eks":
		return connectEKS(ctx, spec)
	default:
		return nil, fmt.Errorf("unsupported cluster type %q", spec.typ)
	}
}

// gkeClientOptions reach the Google API clients connectGKE builds, so tests
// can point them at a fake.
type gkeClientOptions struct {
	container []option.ClientOption
	// transport configures the connection the impersonated GKE API client
	// makes, such as the client certificate it presents.
	transport      []option.ClientOption
	iamCredentials []option.ClientOption
}

// connectGKE looks up the cluster's endpoint and CA and authenticates with
// Google credentials, which GKE accepts as bearer tokens on its IP and DNS
// endpoints alike.
func connectGKE(ctx context.Context, spec clusterSpec, o gkeClientOptions) (*rest.Config, error) {
	ts, err := gkeTokenSource(ctx, spec, o.iamCredentials)
	if err != nil {
		return nil, err
	}

	// Without impersonation the GKE API client finds the ambient credentials
	// itself, so it keeps what they carry besides a token, such as an ADC
	// file's quota_project_id or GOOGLE_CLOUD_QUOTA_PROJECT. With
	// impersonation the impersonated account both describes and calls the
	// cluster, and no quota project is sent, since that account may not be
	// allowed to bill the ambient one's. The client gets an HTTP client of
	// its own for that: given only a token source, the SDK still adds the
	// environment's quota project, and an empty WithQuotaProject falls back
	// to it too, but it sends a supplied client's requests as they are. That
	// client's connection comes from the SDK, unauthenticated, so it still
	// presents the client certificate GOOGLE_API_USE_CLIENT_CERTIFICATE
	// enables, which the GKE API's mTLS endpoint requires; the SDK refuses a
	// certificate source alongside a supplied client.
	containerOpts := o.container
	if spec.impersonate != "" {
		base, _, err := htransport.NewClient(ctx, append(slices.Clone(o.transport), option.WithoutAuthentication())...)
		if err != nil {
			return nil, fmt.Errorf("building the GKE API transport: %w", err)
		}
		containerOpts = append(slices.Clone(containerOpts), option.WithHTTPClient(&http.Client{
			Transport: &oauth2.Transport{Source: ts, Base: base.Transport},
		}))
	}
	svc, err := container.NewService(ctx, containerOpts...)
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
	host, ca, err := gkeEndpoint(cluster, spec.dnsEndpoint)
	if err != nil {
		return nil, err
	}

	return &rest.Config{
		Host:   "https://" + host,
		CAData: ca,
		WrapTransport: func(rt http.RoundTripper) http.RoundTripper {
			return &oauth2.Transport{Source: ts, Base: rt}
		},
		QPS:   50,
		Burst: 100,
	}, nil
}

// gkeTokenSource returns the ambient Google credentials, or, when the spec
// names a service account, that account's tokens, which the ambient
// credentials mint through the IAM Credentials API and so need
// roles/iam.serviceAccountTokenCreator on it.
func gkeTokenSource(ctx context.Context, spec clusterSpec, iamOpts []option.ClientOption) (oauth2.TokenSource, error) {
	// The token source outlives this call: rest clients use it for every
	// request, long after the provider's configure context is gone.
	ctx = context.WithoutCancel(ctx)
	if spec.impersonate == "" {
		ts, err := google.DefaultTokenSource(ctx, cloudPlatformScope)
		if err != nil {
			return nil, fmt.Errorf("finding Google credentials: %w", err)
		}
		return ts, nil
	}
	ts, err := impersonate.CredentialsTokenSource(ctx, impersonate.CredentialsConfig{
		TargetPrincipal: spec.impersonate,
		Scopes:          []string{cloudPlatformScope},
	}, iamOpts...)
	if err != nil {
		return nil, fmt.Errorf("impersonating %s: %w", spec.impersonate, err)
	}
	return ts, nil
}

// gkeEndpoint returns the cluster's endpoint to connect to and the CA to
// verify it with, nil for the system roots.
func gkeEndpoint(cluster *container.Cluster, dnsEndpoint bool) (string, []byte, error) {
	if dnsEndpoint {
		var dns *container.DNSEndpointConfig
		if cluster.ControlPlaneEndpointsConfig != nil {
			dns = cluster.ControlPlaneEndpointsConfig.DnsEndpointConfig
		}
		// Every cluster has a DNS endpoint once it's created, so one without
		// is still being created.
		if dns == nil || dns.Endpoint == "" {
			return "", nil, fmt.Errorf("%w: cluster has no DNS endpoint yet", errClusterNotReady)
		}
		if !dns.AllowExternalTraffic {
			return "", nil, fmt.Errorf("cluster's DNS endpoint %s doesn't allow external traffic, "+
				"set control_plane_endpoints_config.dns_endpoint_config.allow_external_traffic on the cluster", dns.Endpoint)
		}
		// The DNS endpoint serves a publicly trusted Google certificate rather
		// than one the cluster CA signed, so it's verified with the system roots.
		return dns.Endpoint, nil, nil
	}

	if cluster.Endpoint == "" || cluster.MasterAuth == nil {
		return "", nil, fmt.Errorf("%w: cluster has no endpoint yet", errClusterNotReady)
	}
	ca, err := base64.StdEncoding.DecodeString(cluster.MasterAuth.ClusterCaCertificate)
	if err != nil {
		return "", nil, fmt.Errorf("decoding cluster CA: %w", err)
	}
	return cluster.Endpoint, ca, nil
}
