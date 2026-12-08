/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"google.golang.org/api/option"
)

// TestConnectGKE drives the real Google credential and GKE API clients
// against a fake: a service account key whose token_uri points at it, and
// the GKE API endpoint.
func TestConnectGKE(t *testing.T) {
	ca := []byte(acctest.RandomWithPrefix("ca"))
	accessToken := acctest.RandomWithPrefix("token")
	spec := clusterSpec{typ: "gke", project: "p", location: "us-central1", name: acctest.RandomWithPrefix("c")}

	masterAuth := map[string]any{"clusterCaCertificate": base64.StdEncoding.EncodeToString(ca)}
	dnsEndpoint := func(allowExternalTraffic bool) map[string]any {
		return map[string]any{"dnsEndpointConfig": map[string]any{
			"endpoint":             "gke-0123-456.us-central1.gke.goog",
			"allowExternalTraffic": allowExternalTraffic,
		}}
	}

	tests := []struct {
		name        string
		dnsEndpoint bool
		status      int
		cluster     map[string]any
		wantHost    string
		// wantCA is the CA the client trusts, nil for the system roots.
		wantCA  []byte
		wantErr string
		// wantNotReady marks a cluster the plan-time dry run may skip.
		wantNotReady bool
	}{{
		name:   "running cluster",
		status: http.StatusOK,
		cluster: map[string]any{
			"endpoint":                    "203.0.113.10",
			"masterAuth":                  masterAuth,
			"controlPlaneEndpointsConfig": dnsEndpoint(true),
		},
		wantHost: "https://203.0.113.10",
		wantCA:   ca,
	}, {
		name:        "dns endpoint",
		dnsEndpoint: true,
		status:      http.StatusOK,
		cluster: map[string]any{
			"endpoint":                    "203.0.113.10",
			"masterAuth":                  masterAuth,
			"controlPlaneEndpointsConfig": dnsEndpoint(true),
		},
		wantHost: "https://gke-0123-456.us-central1.gke.goog",
	}, {
		name:        "dns endpoint closed to external traffic",
		dnsEndpoint: true,
		status:      http.StatusOK,
		cluster: map[string]any{
			"endpoint":                    "203.0.113.10",
			"masterAuth":                  masterAuth,
			"controlPlaneEndpointsConfig": dnsEndpoint(false),
		},
		wantErr: "DNS endpoint gke-0123-456.us-central1.gke.goog doesn't allow external traffic",
	}, {
		name:        "dns endpoint without an ip endpoint",
		dnsEndpoint: true,
		status:      http.StatusOK,
		cluster: map[string]any{
			"controlPlaneEndpointsConfig": dnsEndpoint(true),
		},
		wantHost: "https://gke-0123-456.us-central1.gke.goog",
	}, {
		name:         "dns endpoint of a cluster still being created",
		dnsEndpoint:  true,
		status:       http.StatusOK,
		cluster:      map[string]any{"status": "PROVISIONING"},
		wantErr:      "cluster has no DNS endpoint yet",
		wantNotReady: true,
	}, {
		name:         "cluster still being created",
		status:       http.StatusOK,
		cluster:      map[string]any{"status": "PROVISIONING"},
		wantErr:      "cluster has no endpoint yet",
		wantNotReady: true,
	}, {
		name:         "cluster does not exist",
		status:       http.StatusNotFound,
		cluster:      map[string]any{"error": map[string]any{"code": http.StatusNotFound, "message": "not found"}},
		wantErr:      "describing cluster",
		wantNotReady: true,
	}, {
		name:    "no permission to describe",
		status:  http.StatusForbidden,
		cluster: map[string]any{"error": map[string]any{"code": http.StatusForbidden, "message": "denied"}},
		wantErr: "describing cluster",
	}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/token":
					_ = json.NewEncoder(w).Encode(map[string]any{"access_token": accessToken, "token_type": "Bearer", "expires_in": 3600})
				case "/v1/projects/p/locations/us-central1/clusters/" + spec.name:
					w.WriteHeader(tc.status)
					_ = json.NewEncoder(w).Encode(tc.cluster)
				default:
					http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", writeServiceAccountKey(t, srv.URL+"/token"))

			spec := spec
			spec.dnsEndpoint = tc.dnsEndpoint
			cfg, err := connectGKE(t.Context(), spec, option.WithEndpoint(srv.URL+"/"))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error: got = %v, want = %q", err, tc.wantErr)
				}
				if got := errors.Is(err, errClusterNotReady); got != tc.wantNotReady {
					t.Errorf("errors.Is(err, errClusterNotReady): got = %t, want = %t", got, tc.wantNotReady)
				}
				return
			}
			if err != nil {
				t.Fatalf("connectGKE: %v", err)
			}
			if got := cfg.Host; got != tc.wantHost {
				t.Errorf("host: got = %q, want = %q", got, tc.wantHost)
			}
			if got, want := string(cfg.CAData), string(tc.wantCA); got != want {
				t.Errorf("CA: got = %q, want = %q", got, want)
			}

			var auth string
			rt := cfg.WrapTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
				auth = r.Header.Get("Authorization")
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
			}))
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, cfg.Host+"/version", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := rt.RoundTrip(req)
			if err != nil {
				t.Fatalf("round trip: %v", err)
			}
			_ = resp.Body.Close()
			if got, want := auth, "Bearer "+accessToken; got != want {
				t.Errorf("Authorization: got = %q, want = %q", got, want)
			}
		})
	}
}

// writeServiceAccountKey writes a service account key that exchanges its
// signed assertion at tokenURI, and returns its path.
func writeServiceAccountKey(t *testing.T, tokenURI string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generating key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("encoding key: %v", err)
	}
	body, err := json.Marshal(map[string]string{
		"type":           "service_account",
		"project_id":     "p",
		"private_key_id": acctest.RandString(8),
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"client_email":   "test@p.iam.gserviceaccount.com",
		"client_id":      "1",
		"token_uri":      tokenURI,
	})
	if err != nil {
		t.Fatalf("encoding service account key: %v", err)
	}
	path := filepath.Join(t.TempDir(), "key.json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("writing service account key: %v", err)
	}
	return path
}
