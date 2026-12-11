/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"google.golang.org/api/option"
)

// TestConnectGKE drives the real Google credential, IAM Credentials and GKE
// API clients against a fake: a service account key whose token_uri points
// at it, the IAM Credentials API, and the GKE API endpoint.
func TestConnectGKE(t *testing.T) {
	ca := []byte(acctest.RandomWithPrefix("ca"))
	accessToken := acctest.RandomWithPrefix("token")
	impersonatedToken := acctest.RandomWithPrefix("impersonated")
	const planAccount = "plan@p.iam.gserviceaccount.com"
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
		impersonate string
		// quotaProject is the ADC file's quota_project_id, empty for none.
		quotaProject string
		// envQuotaProject is GOOGLE_CLOUD_QUOTA_PROJECT, empty for unset.
		envQuotaProject string
		// wantQuotaProject is the X-Goog-User-Project the GKE API must get.
		wantQuotaProject string
		// iamStatus is the IAM Credentials API's answer, 0 for 200.
		iamStatus int
		status    int
		cluster   map[string]any
		wantHost  string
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
		name:             "ambient credentials with a quota project",
		quotaProject:     "billing-p",
		wantQuotaProject: "billing-p",
		status:           http.StatusOK,
		cluster: map[string]any{
			"endpoint":   "203.0.113.10",
			"masterAuth": masterAuth,
		},
		wantHost: "https://203.0.113.10",
		wantCA:   ca,
	}, {
		// The impersonated account may not bill the ambient one's quota
		// project, so none is sent.
		name:         "as a service account, with a quota project in ADC",
		impersonate:  planAccount,
		quotaProject: "billing-p",
		status:       http.StatusOK,
		cluster: map[string]any{
			"endpoint":   "203.0.113.10",
			"masterAuth": masterAuth,
		},
		wantHost: "https://203.0.113.10",
		wantCA:   ca,
	}, {
		// A runner's quota project in the environment reaches the ambient
		// lookup and is kept from the impersonated one, below.
		name:             "ambient credentials with a quota project in the environment",
		envQuotaProject:  "env-billing-p",
		wantQuotaProject: "env-billing-p",
		status:           http.StatusOK,
		cluster: map[string]any{
			"endpoint":   "203.0.113.10",
			"masterAuth": masterAuth,
		},
		wantHost: "https://203.0.113.10",
		wantCA:   ca,
	}, {
		name:            "as a service account, with a quota project in the environment",
		impersonate:     planAccount,
		envQuotaProject: "env-billing-p",
		status:          http.StatusOK,
		cluster: map[string]any{
			"endpoint":   "203.0.113.10",
			"masterAuth": masterAuth,
		},
		wantHost: "https://203.0.113.10",
		wantCA:   ca,
	}, {
		name:        "as a service account",
		impersonate: planAccount,
		status:      http.StatusOK,
		cluster: map[string]any{
			"endpoint":                    "203.0.113.10",
			"masterAuth":                  masterAuth,
			"controlPlaneEndpointsConfig": dnsEndpoint(true),
		},
		wantHost: "https://203.0.113.10",
		wantCA:   ca,
	}, {
		name:        "as a service account the caller can't impersonate",
		impersonate: planAccount,
		iamStatus:   http.StatusForbidden,
		status:      http.StatusOK,
		cluster: map[string]any{
			"endpoint":   "203.0.113.10",
			"masterAuth": masterAuth,
		},
		wantErr: "impersonate: status code 403",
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
			wantToken := accessToken
			if tc.impersonate != "" {
				wantToken = impersonatedToken
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/token":
					_ = json.NewEncoder(w).Encode(map[string]any{"access_token": accessToken, "token_type": "Bearer", "expires_in": 3600})
				case "/v1/projects/-/serviceAccounts/" + tc.impersonate + ":generateAccessToken":
					var req struct {
						Scope []string `json:"scope"`
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Errorf("decoding generateAccessToken request: %v", err)
					}
					if want := []string{cloudPlatformScope}; !slices.Equal(req.Scope, want) {
						t.Errorf("generateAccessToken scope: got = %q, want = %q", req.Scope, want)
					}
					if tc.iamStatus != 0 {
						http.Error(w, "denied", tc.iamStatus)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": impersonatedToken, "expireTime": time.Now().Add(time.Hour).Format(time.RFC3339)})
				case "/v1/projects/p/locations/us-central1/clusters/" + spec.name:
					// Checked here, in the server's goroutine, rather than
					// recorded for the test's: t.Errorf is safe to call from
					// any goroutine, a shared variable isn't.
					if got, want := r.Header.Get("Authorization"), "Bearer "+wantToken; got != want {
						t.Errorf("GKE API Authorization: got = %q, want = %q", got, want)
					}
					if got := r.Header.Get("X-Goog-User-Project"); got != tc.wantQuotaProject {
						t.Errorf("GKE API X-Goog-User-Project: got = %q, want = %q", got, tc.wantQuotaProject)
					}
					w.WriteHeader(tc.status)
					_ = json.NewEncoder(w).Encode(tc.cluster)
				default:
					http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", writeServiceAccountKey(t, srv.URL+"/token", tc.quotaProject))
			// Set in every case, so the runner's own value never leaks in; it
			// overrides the ADC file's.
			t.Setenv("GOOGLE_CLOUD_QUOTA_PROJECT", tc.envQuotaProject)
			fake, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatal(err)
			}

			spec := spec
			spec.dnsEndpoint = tc.dnsEndpoint
			spec.impersonate = tc.impersonate
			cfg, err := connectGKE(t.Context(), spec, gkeClientOptions{
				container: []option.ClientOption{option.WithEndpoint(srv.URL + "/")},
				// The IAM Credentials endpoint is fixed, so its requests are
				// sent to the fake instead.
				iamCredentials: []option.ClientOption{option.WithHTTPClient(&http.Client{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						r = r.Clone(r.Context())
						r.URL.Scheme, r.URL.Host = fake.Scheme, fake.Host
						return http.DefaultTransport.RoundTrip(r)
					}),
				})},
			})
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
			if got, want := auth, "Bearer "+wantToken; got != want {
				t.Errorf("Authorization: got = %q, want = %q", got, want)
			}
		})
	}
}

// TestConnectGKEClientCertificate drives an impersonated lookup against a fake
// GKE API that, like the mTLS endpoint, requires a client certificate. The
// SDK's transport trusts only the system roots, so the lookup runs in a child
// test process whose SSL_CERT_FILE holds the fake's CA, while the fake and its
// checks stay here.
func TestConnectGKEClientCertificate(t *testing.T) {
	if os.Getenv(mtlsChildEnv) != "" {
		connectGKEClientCertificateChild(t)
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("SSL_CERT_FILE replaces the system roots only on Linux")
	}
	dir := t.TempDir()
	caCert, caKey := newTestCert(t, "kube-provider-test-ca", nil, nil, func(c *x509.Certificate) {
		c.IsCA = true
		c.BasicConstraintsValid = true
		c.KeyUsage = x509.KeyUsageCertSign
	})
	serverCert, serverKey := newTestCert(t, "127.0.0.1", caCert, caKey, func(c *x509.Certificate) {
		c.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1)}
		c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	})
	clientCert, clientKey := newTestCert(t, "kube-provider-test-client", caCert, caKey, func(c *x509.Certificate) {
		c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
	})

	impersonatedToken := acctest.RandomWithPrefix("impersonated")
	const planAccount = "plan@p.iam.gserviceaccount.com"
	clusterName := acctest.RandomWithPrefix("c")

	// The token and IAM Credentials APIs, over plain HTTP.
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": acctest.RandomWithPrefix("token"), "token_type": "Bearer", "expires_in": 3600})
		case "/v1/projects/-/serviceAccounts/" + planAccount + ":generateAccessToken":
			_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": impersonatedToken, "expireTime": time.Now().Add(time.Hour).Format(time.RFC3339)})
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(auth.Close)

	var lookups atomic.Int32
	gke := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/projects/p/locations/us-central1/clusters/"+clusterName {
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
			return
		}
		lookups.Add(1)
		if got := len(r.TLS.PeerCertificates); got == 0 || r.TLS.PeerCertificates[0].Subject.CommonName != "kube-provider-test-client" {
			t.Errorf("GKE API client certificate: got %d certificates, want the test client's", got)
		}
		if got, want := r.Header.Get("Authorization"), "Bearer "+impersonatedToken; got != want {
			t.Errorf("GKE API Authorization: got = %q, want = %q", got, want)
		}
		if got := r.Header.Get("X-Goog-User-Project"); got != "" {
			t.Errorf("GKE API X-Goog-User-Project: got = %q, want none", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"endpoint":   "203.0.113.10",
			"masterAuth": map[string]any{"clusterCaCertificate": base64.StdEncoding.EncodeToString([]byte("ca"))},
		})
	}))
	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	gke.TLS = &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{serverCert.Raw}, PrivateKey: serverKey}},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    roots,
	}
	gke.StartTLS()
	t.Cleanup(gke.Close)

	caFile := writeTestPEM(t, dir, "ca.crt", "CERTIFICATE", caCert.Raw)
	clientCertFile := writeTestPEM(t, dir, "client.crt", "CERTIFICATE", clientCert.Raw)
	clientKeyDER, err := x509.MarshalPKCS8PrivateKey(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	clientKeyFile := writeTestPEM(t, dir, "client-key", "PRIVATE KEY", clientKeyDER)

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestConnectGKEClientCertificate$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		mtlsChildEnv+"=1",
		"SSL_CERT_FILE="+caFile,
		"SSL_CERT_DIR="+dir,
		"GOOGLE_API_USE_CLIENT_CERTIFICATE=true",
		"GOOGLE_APPLICATION_CREDENTIALS="+writeServiceAccountKey(t, auth.URL+"/token", "billing-p"),
		"GOOGLE_CLOUD_QUOTA_PROJECT=env-billing-p",
		"TEST_GKE_URL="+gke.URL,
		"TEST_AUTH_URL="+auth.URL,
		"TEST_CLIENT_CERT="+clientCertFile,
		"TEST_CLIENT_KEY="+clientKeyFile,
		"TEST_CLUSTER="+clusterName,
		"TEST_IMPERSONATE="+planAccount,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child lookup: %v\n%s", err, out)
	}
	if got := lookups.Load(); got != 1 {
		t.Errorf("GKE API lookups: got = %d, want = 1", got)
	}
}

// mtlsChildEnv marks the child process of TestConnectGKEClientCertificate.
const mtlsChildEnv = "TEST_CONNECT_GKE_MTLS_CHILD"

func connectGKEClientCertificateChild(t *testing.T) {
	cert, err := tls.LoadX509KeyPair(os.Getenv("TEST_CLIENT_CERT"), os.Getenv("TEST_CLIENT_KEY"))
	if err != nil {
		t.Fatal(err)
	}
	fake, err := url.Parse(os.Getenv("TEST_AUTH_URL"))
	if err != nil {
		t.Fatal(err)
	}
	spec := clusterSpec{
		typ:         "gke",
		project:     "p",
		location:    "us-central1",
		name:        os.Getenv("TEST_CLUSTER"),
		impersonate: os.Getenv("TEST_IMPERSONATE"),
	}
	cfg, err := connectGKE(t.Context(), spec, gkeClientOptions{
		container: []option.ClientOption{option.WithEndpoint(os.Getenv("TEST_GKE_URL") + "/")},
		transport: []option.ClientOption{option.WithClientCertSource(func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return &cert, nil
		})},
		iamCredentials: []option.ClientOption{option.WithHTTPClient(&http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				r = r.Clone(r.Context())
				r.URL.Scheme, r.URL.Host = fake.Scheme, fake.Host
				return http.DefaultTransport.RoundTrip(r)
			}),
		})},
	})
	if err != nil {
		t.Fatalf("connectGKE: %v", err)
	}
	if got, want := cfg.Host, "https://203.0.113.10"; got != want {
		t.Errorf("host: got = %q, want = %q", got, want)
	}
}

// newTestCert returns a certificate for cn, signed by parent, or self-signed
// when parent is nil, after edit adjusts its template.
func newTestCert(t *testing.T, cn string, parent *x509.Certificate, parentKey *ecdsa.PrivateKey, edit func(*x509.Certificate)) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	edit(tmpl)
	if parent == nil {
		parent, parentKey = tmpl, key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

// writeTestPEM writes der as a PEM block of type typ to name in dir and
// returns its path.
func writeTestPEM(t *testing.T, dir, name, typ string, der []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeServiceAccountKey writes a service account key that exchanges its
// signed assertion at tokenURI, with quotaProject as its quota_project_id
// unless that's empty, and returns its path.
func writeServiceAccountKey(t *testing.T, tokenURI, quotaProject string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generating key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("encoding key: %v", err)
	}
	fields := map[string]string{
		"type":           "service_account",
		"project_id":     "p",
		"private_key_id": acctest.RandString(8),
		"private_key":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"client_email":   "test@p.iam.gserviceaccount.com",
		"client_id":      "1",
		"token_uri":      tokenURI,
	}
	if quotaProject != "" {
		fields["quota_project_id"] = quotaProject
	}
	body, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("encoding service account key: %v", err)
	}
	path := filepath.Join(t.TempDir(), "key.json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("writing service account key: %v", err)
	}
	return path
}
