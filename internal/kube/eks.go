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
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"golang.org/x/oauth2"
	"k8s.io/client-go/rest"
)

const (
	// #nosec G101 -- the EKS bearer token format's prefix, not a credential.
	eksTokenPrefix = "k8s-aws-v1."
	// EKS accepts a token for 15 minutes after it is signed. Renewing after 14,
	// as `aws eks get-token` callers do, keeps a request in flight inside that.
	eksTokenLifetime = 14 * time.Minute
)

// connectEKS looks up the cluster's endpoint and CA and authenticates with
// the ambient AWS credentials, through the IAM token `aws eks get-token`
// issues.
func connectEKS(ctx context.Context, spec clusterSpec) (*rest.Config, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(spec.location))
	if err != nil {
		return nil, fmt.Errorf("loading AWS configuration: %w", err)
	}
	out, err := eks.NewFromConfig(cfg).DescribeCluster(ctx, &eks.DescribeClusterInput{Name: aws.String(spec.name)})
	if _, ok := errors.AsType[*ekstypes.ResourceNotFoundException](err); ok {
		return nil, fmt.Errorf("describing cluster: %w: %w", errClusterNotReady, err)
	}
	if err != nil {
		return nil, fmt.Errorf("describing cluster: %w", err)
	}
	cluster := out.Cluster
	if cluster == nil || aws.ToString(cluster.Endpoint) == "" || cluster.CertificateAuthority == nil {
		return nil, fmt.Errorf("%w: cluster has no endpoint yet", errClusterNotReady)
	}
	ca, err := base64.StdEncoding.DecodeString(aws.ToString(cluster.CertificateAuthority.Data))
	if err != nil {
		return nil, fmt.Errorf("decoding cluster CA: %w", err)
	}

	ts := oauth2.ReuseTokenSource(nil, &eksTokenSource{
		// The token source outlives this call, like the GKE one.
		ctx:       context.WithoutCancel(ctx),
		presigner: sts.NewPresignClient(sts.NewFromConfig(cfg)),
		cluster:   spec.name,
	})
	return &rest.Config{
		Host:   aws.ToString(cluster.Endpoint),
		CAData: ca,
		WrapTransport: func(rt http.RoundTripper) http.RoundTripper {
			return &oauth2.Transport{Source: ts, Base: rt}
		},
		QPS:   50,
		Burst: 100,
	}, nil
}

// eksTokenSource issues EKS bearer tokens: a presigned STS GetCallerIdentity
// URL that also signs the cluster name, which EKS checks.
type eksTokenSource struct {
	ctx       context.Context
	presigner *sts.PresignClient
	cluster   string
}

func (s *eksTokenSource) Token() (*oauth2.Token, error) {
	expiry := time.Now().Add(eksTokenLifetime)
	req, err := s.presigner.PresignGetCallerIdentity(s.ctx, &sts.GetCallerIdentityInput{}, func(o *sts.PresignOptions) {
		o.ClientOptions = append(o.ClientOptions, func(o *sts.Options) {
			o.APIOptions = append(o.APIOptions,
				smithyhttp.AddHeaderValue("x-k8s-aws-id", s.cluster),
				smithyhttp.AddHeaderValue("X-Amz-Expires", "60"),
			)
		})
	})
	if err != nil {
		return nil, fmt.Errorf("presigning EKS token: %w", err)
	}
	return &oauth2.Token{
		AccessToken: eksTokenPrefix + base64.RawURLEncoding.EncodeToString([]byte(req.URL)),
		TokenType:   "Bearer",
		Expiry:      expiry,
	}, nil
}
