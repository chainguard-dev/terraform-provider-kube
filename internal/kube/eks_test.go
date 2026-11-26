/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
)

// TestConnectEKS drives the AWS SDK against a fake EKS endpoint and checks
// the token it sends: STS itself can't be reached from a unit test.
func TestConnectEKS(t *testing.T) {
	cluster := acctest.RandomWithPrefix("eks")
	endpoint := "https://" + acctest.RandomWithPrefix("api") + ".eks.amazonaws.com"
	ca := []byte(acctest.RandomWithPrefix("ca"))
	accessKey := "AKIA" + strings.ToUpper(acctest.RandString(16))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.URL.Path, "/clusters/"+cluster; got != want {
			http.Error(w, "unexpected path "+got, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"cluster": map[string]any{
			"name":                 cluster,
			"endpoint":             endpoint,
			"certificateAuthority": map[string]any{"data": base64.StdEncoding.EncodeToString(ca)},
		}})
	}))
	t.Cleanup(srv.Close)

	useFakeEKS(t, srv.URL, accessKey)

	cfg, err := connectEKS(t.Context(), clusterSpec{typ: "eks", location: "us-west-2", name: cluster})
	if err != nil {
		t.Fatalf("connectEKS: %v", err)
	}
	if got, want := cfg.Host, endpoint; got != want {
		t.Errorf("host: got = %q, want = %q", got, want)
	}
	if got, want := string(cfg.CAData), string(ca); got != want {
		t.Errorf("CA: got = %q, want = %q", got, want)
	}

	var auth string
	rt := cfg.WrapTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		auth = r.Header.Get("Authorization")
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
	}))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint+"/version", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatalf("round trip: %v", err)
	}
	_ = resp.Body.Close()

	encoded, ok := strings.CutPrefix(auth, "Bearer "+eksTokenPrefix)
	if !ok {
		t.Fatalf("Authorization: got = %q, want a %q bearer token", auth, eksTokenPrefix)
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decoding token: %v", err)
	}
	presigned, err := url.Parse(string(raw))
	if err != nil {
		t.Fatalf("parsing presigned URL: %v", err)
	}
	// What follows is what EKS's authenticator (aws-iam-authenticator's
	// token verifier) checks, since no test reaches a real cluster: it
	// replays the URL with only x-k8s-aws-id set, so nothing else may be
	// signed, and it refuses any query parameter outside its allowlist.
	if got, want := presigned.Scheme+"://"+presigned.Host+presigned.Path, "https://sts.us-west-2.amazonaws.com/"; got != want {
		t.Errorf("STS URL: got = %q, want = %q", got, want)
	}
	q := presigned.Query()
	for param, want := range map[string]string{
		"Action":              "GetCallerIdentity",
		"X-Amz-Expires":       "60",
		"X-Amz-SignedHeaders": "host;x-k8s-aws-id",
	} {
		if got := q.Get(param); got != want {
			t.Errorf("%s: got = %q, want = %q", param, got, want)
		}
	}
	allowed := []string{
		"action", "version", "x-amz-algorithm", "x-amz-credential", "x-amz-date",
		"x-amz-expires", "x-amz-security-token", "x-amz-signature", "x-amz-signedheaders",
	}
	for param := range q {
		if !slices.Contains(allowed, strings.ToLower(param)) {
			t.Errorf("query parameter %q: the authenticator only allows %v", param, allowed)
		}
	}
	if got, want := q.Get("X-Amz-Credential"), accessKey+"/"; !strings.HasPrefix(got, want) || !strings.Contains(got, "/us-west-2/sts/") {
		t.Errorf("X-Amz-Credential: got = %q, want %s.../us-west-2/sts/...", got, want)
	}
}

// TestConnectEKSNotReady checks the clusters the plan-time dry run may skip:
// one that doesn't exist, and one still being created, which EKS returns
// without an endpoint and with an empty certificateAuthority.
func TestConnectEKSNotReady(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		errType string
		body    map[string]any
	}{{
		name:    "cluster does not exist",
		status:  http.StatusNotFound,
		errType: "ResourceNotFoundException",
		body:    map[string]any{"message": "No cluster found"},
	}, {
		name:   "cluster being created",
		status: http.StatusOK,
		body: map[string]any{"cluster": map[string]any{
			"name":                 "c",
			"status":               "CREATING",
			"certificateAuthority": map[string]any{},
		}},
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tc.errType != "" {
					w.Header().Set("X-Amzn-Errortype", tc.errType)
				}
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(tc.body)
			}))
			t.Cleanup(srv.Close)
			useFakeEKS(t, srv.URL, "AKIA"+strings.ToUpper(acctest.RandString(16)))

			_, err := connectEKS(t.Context(), clusterSpec{typ: "eks", location: "us-west-2", name: "c"})
			if !errors.Is(err, errClusterNotReady) {
				t.Fatalf("error: got = %v, want errClusterNotReady", err)
			}
		})
	}
}

// TestEKSTokenExpiry pins the renewal: a token without an expiry is reused
// forever, and EKS refuses a token whose signing is 15 minutes old.
func TestEKSTokenExpiry(t *testing.T) {
	useFakeEKS(t, "http://127.0.0.1:0", "AKIA"+strings.ToUpper(acctest.RandString(16)))
	cfg, err := awsconfig.LoadDefaultConfig(t.Context(), awsconfig.WithRegion("us-west-2"))
	if err != nil {
		t.Fatalf("loading AWS configuration: %v", err)
	}
	ts := &eksTokenSource{ctx: t.Context(), presigner: sts.NewPresignClient(sts.NewFromConfig(cfg)), cluster: "c"}

	tok, err := ts.Token()
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	now := time.Now()
	if !tok.Expiry.After(now) {
		t.Errorf("Expiry: got = %v, want after now (%v), or the token is never renewed", tok.Expiry, now)
	}
	if latest := now.Add(14 * time.Minute); tok.Expiry.After(latest) {
		t.Errorf("Expiry: got = %v, want no later than %v, before EKS refuses it at 15 minutes", tok.Expiry, latest)
	}
}

// useFakeEKS points the AWS SDK's EKS client at endpoint with static
// credentials, and keeps it away from any shared config or instance metadata.
func useFakeEKS(t *testing.T, endpoint, accessKey string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("AWS_ENDPOINT_URL_EKS", endpoint)
	t.Setenv("AWS_ACCESS_KEY_ID", accessKey)
	t.Setenv("AWS_SECRET_ACCESS_KEY", acctest.RandString(40))
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "credentials"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
