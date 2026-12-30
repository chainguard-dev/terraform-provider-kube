/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	corev1apply "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	appsv1client "k8s.io/client-go/kubernetes/typed/apps/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// The acceptance tests run the provider against a real kube-apiserver and etcd,
// started by envtest from the binaries on PATH (the kube-apiserver-1.37-default
// and etcd-3.6 packages). They run only with TF_ACC=1. envtest runs no
// controllers, so the tests play the Deployment controller and finalizer owners
// themselves.

// testConfig reaches the envtest API server. It is nil unless TF_ACC is set.
var testConfig *rest.Config

// testEnv is the running envtest control plane, for adding users.
var testEnv *envtest.Environment

func TestMain(m *testing.M) {
	if os.Getenv(resource.EnvTfAcc) == "" {
		os.Exit(m.Run())
	}
	env := &envtest.Environment{ControlPlane: envtest.ControlPlane{
		APIServer: &envtest.APIServer{Path: mustLookPath("kube-apiserver")},
		Etcd:      &envtest.Etcd{Path: mustLookPath("etcd")},
	}}
	cfg, err := env.Start()
	if err != nil {
		fmt.Fprintf(os.Stderr, "starting envtest: %v\n", err)
		os.Exit(1)
	}
	testConfig = cfg
	testEnv = env
	code := m.Run()
	if err := env.Stop(); err != nil {
		fmt.Fprintf(os.Stderr, "stopping envtest: %v\n", err)
	}
	os.Exit(code)
}

func mustLookPath(bin string) string {
	path, err := exec.LookPath(bin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "acceptance tests need %s on PATH: %v\n", bin, err)
		os.Exit(1)
	}
	return path
}

// providerFactories serve the real provider with only the GKE lookup replaced:
// every cluster resolves to the envtest API server.
func providerFactories() map[string]func() (tfprotov6.ProviderServer, error) {
	return map[string]func() (tfprotov6.ProviderServer, error){
		"kube": providerserver.NewProtocol6WithError(&kubeProvider{
			connect: func(context.Context, clusterSpec) (*rest.Config, error) {
				return rest.CopyConfig(testConfig), nil
			},
		}),
	}
}

const providerConfig = `
provider "kube" {
  clusters = {
    test = { type = "gke", project = "unused", location = "unused", name = "unused" }
  }
}
`

// literal matches s as plain text: ExpectError takes only a regexp.
func literal(s string) *regexp.Regexp {
	return regexp.MustCompile(regexp.QuoteMeta(s))
}

// skipUnlessAcc skips before a test touches the API server, which only runs
// with TF_ACC.
func skipUnlessAcc(t *testing.T) {
	t.Helper()
	if testConfig == nil {
		t.Skipf("set %s=1 to run acceptance tests", resource.EnvTfAcc)
	}
}

func clientset(t *testing.T) *kubernetes.Clientset {
	t.Helper()
	cs, err := kubernetes.NewForConfig(testConfig)
	if err != nil {
		t.Fatalf("building clientset: %v", err)
	}
	return cs
}

func configMapConfig(name, extra, data string) string {
	return providerConfig + fmt.Sprintf(`
resource "kube_manifest" "test" {
  cluster = "test"
  %s
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = %q, namespace = "default" }
    data       = %s
  }
}
`, extra, name, data)
}

// checkConfigMapData compares the live ConfigMap's data with want.
func checkConfigMapData(t *testing.T, name string, want map[string]string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		cm, err := clientset(t).CoreV1().ConfigMaps("default").Get(t.Context(), name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if diff := cmp.Diff(want, cm.Data); diff != "" {
			return fmt.Errorf("data of %s: (-want, +got):\n%s", name, diff)
		}
		return nil
	}
}

func checkConfigMapGone(t *testing.T, name string) func(*terraform.State) error {
	return func(*terraform.State) error {
		_, err := clientset(t).CoreV1().ConfigMaps("default").Get(t.Context(), name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		return fmt.Errorf("configmap %s still exists", name)
	}
}

// applyAs writes data into the ConfigMap with server-side apply under another
// field manager, the way a controller or kubectl would.
func applyAs(t *testing.T, manager, name string, data map[string]string) {
	t.Helper()
	cm := corev1apply.ConfigMap(name, "default").WithData(data)
	if _, err := clientset(t).CoreV1().ConfigMaps("default").Apply(t.Context(), cm, metav1.ApplyOptions{FieldManager: manager, Force: true}); err != nil {
		t.Fatalf("applying as %s: %v", manager, err)
	}
}

func TestAccManifestCreateAndUpdate(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, name),
		Steps: []resource.TestStep{{
			Config: configMapConfig(name, "", `{ a = "1", b = "2" }`),
			Check: resource.ComposeTestCheckFunc(
				checkConfigMapData(t, name, map[string]string{"a": "1", "b": "2"}),
				resource.TestCheckResourceAttr("kube_manifest.test", "id", "test/v1/ConfigMap/default/"+name),
			),
		}, {
			// b is no longer in the manifest, so server-side apply removes it.
			Config: configMapConfig(name, "", `{ a = "3" }`),
			Check:  checkConfigMapData(t, name, map[string]string{"a": "3"}),
		}},
	})
}

func TestAccManifestLeavesOtherManagersFields(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, name),
		Steps: []resource.TestStep{{
			Config: configMapConfig(name, "", `{ a = "1" }`),
		}, {
			// A field the manifest doesn't set is not drift.
			PreConfig: func() { applyAs(t, "someone-else", name, map[string]string{"other": "x"}) },
			Config:    configMapConfig(name, "", `{ a = "1" }`),
			PlanOnly:  true,
		}, {
			Config: configMapConfig(name, "", `{ a = "2" }`),
			Check:  checkConfigMapData(t, name, map[string]string{"a": "2", "other": "x"}),
		}},
	})
}

func TestAccManifestDrift(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, name),
		Steps: []resource.TestStep{{
			Config: configMapConfig(name, "", `{ a = "1" }`),
		}, {
			PreConfig:          func() { applyAs(t, "someone-else", name, map[string]string{"a": "changed"}) },
			Config:             configMapConfig(name, "", `{ a = "1" }`),
			PlanOnly:           true,
			ExpectNonEmptyPlan: true,
		}, {
			Config: configMapConfig(name, "", `{ a = "1" }`),
			Check:  checkConfigMapData(t, name, map[string]string{"a": "1"}),
		}},
	})
}

func TestAccManifestReplacesOnIdentityChange(t *testing.T) {
	skipUnlessAcc(t)
	before, after := acctest.RandomWithPrefix("cm"), acctest.RandomWithPrefix("cm")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, after),
		Steps: []resource.TestStep{{
			Config: configMapConfig(before, "", `{ a = "1" }`),
		}, {
			Config: configMapConfig(after, "", `{ a = "1" }`),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("kube_manifest.test", plancheck.ResourceActionReplace)},
			},
			Check: resource.ComposeTestCheckFunc(
				checkConfigMapGone(t, before),
				checkConfigMapData(t, after, map[string]string{"a": "1"}),
			),
		}},
	})
}

func deploymentConfig(name, timeout string) string {
	return deploymentConfigWaiting(name, timeout, "{ ready = true }", 1)
}

// deploymentConfigWaiting is a Deployment with the given wait and replicas.
func deploymentConfigWaiting(name, timeout, wait string, replicas int) string {
	return providerConfig + fmt.Sprintf(`
resource "kube_manifest" "test" {
  cluster = "test"
  wait    = %[3]s
  timeout = %[2]q
  manifest = {
    apiVersion = "apps/v1"
    kind       = "Deployment"
    metadata   = { name = %[1]q, namespace = "default" }
    spec = {
      replicas = %[4]d
      selector = { matchLabels = { app = %[1]q } }
      template = {
        metadata = { labels = { app = %[1]q } }
        spec     = { containers = [{ name = "app", image = "example.invalid/app" }] }
      }
    }
  }
}
`, name, timeout, wait, replicas)
}

// rollOut plays the Deployment controller: it reports the named Deployment
// fully rolled out once it exists, until the test ends.
func rollOut(t *testing.T, name string) {
	deployments := clientset(t).AppsV1().Deployments("default")
	var wg sync.WaitGroup
	t.Cleanup(wg.Wait)
	wg.Go(func() {
		ctx := t.Context()
		for ctx.Err() == nil {
			d, err := deployments.Get(ctx, name, metav1.GetOptions{})
			if err == nil && d.Status.ObservedGeneration != d.Generation {
				d.Status = appsv1.DeploymentStatus{
					ObservedGeneration: d.Generation,
					Replicas:           1,
					UpdatedReplicas:    1,
					ReadyReplicas:      1,
					AvailableReplicas:  1,
					Conditions: []appsv1.DeploymentCondition{
						{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "MinimumReplicasAvailable"},
						{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "NewReplicaSetAvailable"},
					},
				}
				// A conflict means the Deployment changed under us: retry.
				_, _ = deployments.UpdateStatus(ctx, d, metav1.UpdateOptions{})
			}
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
	})
}

func TestAccManifestWaitForReady(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("deploy")
	rollOut(t, name)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			Config: deploymentConfig(name, "1m"),
		}},
	})
}

func TestAccManifestWaitForReadyTimesOut(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("deploy")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		// The failed create stays in state, so destroy removes the Deployment
		// rather than leaving it behind.
		CheckDestroy: checkDeploymentGone(t, name),
		Steps: []resource.TestStep{{
			Config:      deploymentConfig(name, "3s"),
			ExpectError: literal("waiting for apps/v1/Deployment/default/" + name),
		}, {
			// Tracked and tainted, so the next plan replaces it. An untracked
			// Deployment would plan a create, and CheckDestroy never runs
			// against an empty state.
			Config:             deploymentConfig(name, "3s"),
			PlanOnly:           true,
			ExpectNonEmptyPlan: true,
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectResourceAction("kube_manifest.test", plancheck.ResourceActionReplace)},
			},
		}},
	})
}

// progressing is the Progressing condition of a rollout under way, and
// stalled that of one past its progress deadline.
var (
	progressing = appsv1.DeploymentCondition{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "ReplicaSetUpdated"}
	stalled     = appsv1.DeploymentCondition{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded"}
)

// rollOutPartly plays the Deployment controller midway through a rollout of
// the named Deployment: the new revision's ReplicaSet has 1 of 3 pods
// available, so kstatus never computes the Deployment Current. condition is
// the rollout's Progressing condition.
func rollOutPartly(t *testing.T, name string, condition appsv1.DeploymentCondition) {
	apps := clientset(t).AppsV1()
	deployments, replicaSets := apps.Deployments("default"), apps.ReplicaSets("default")
	var wg sync.WaitGroup
	t.Cleanup(wg.Wait)
	wg.Go(func() {
		ctx := t.Context()
		for ctx.Err() == nil {
			if d, err := deployments.Get(ctx, name, metav1.GetOptions{}); err == nil && d.Status.ObservedGeneration != d.Generation {
				// Errors, such as a conflict with the provider's apply, retry
				// on the next tick.
				_ = startRollout(ctx, deployments, replicaSets, d, condition)
			}
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
	})
}

// startRollout creates revision 1's ReplicaSet with one available pod, and
// reports the rollout with condition.
func startRollout(ctx context.Context, deployments appsv1client.DeploymentInterface, replicaSets appsv1client.ReplicaSetInterface, d *appsv1.Deployment, condition appsv1.DeploymentCondition) error {
	rs, err := replicaSets.Create(ctx, &appsv1.ReplicaSet{
		Name:            d.Name + "-1",
		Namespace:       d.Namespace,
		Labels:          d.Spec.Template.Labels,
		Annotations:     map[string]string{revisionAnnotation: "1"},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(d, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
		Spec:            appsv1.ReplicaSetSpec{Replicas: d.Spec.Replicas, Selector: d.Spec.Selector, Template: d.Spec.Template},
	}, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	} else if err == nil {
		rs.Status = appsv1.ReplicaSetStatus{Replicas: 3, ReadyReplicas: 1, AvailableReplicas: 1, ObservedGeneration: rs.Generation}
		if _, err := replicaSets.UpdateStatus(ctx, rs, metav1.UpdateOptions{}); err != nil {
			return err
		}
	}
	d.Status = appsv1.DeploymentStatus{
		ObservedGeneration: d.Generation,
		Replicas:           3,
		UpdatedReplicas:    3,
		ReadyReplicas:      1,
		AvailableReplicas:  1,
		Conditions:         []appsv1.DeploymentCondition{condition},
	}
	_, err = deployments.UpdateStatus(ctx, d, metav1.UpdateOptions{})
	return err
}

func TestAccManifestWaitAvailableReplicas(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("deploy")
	rollOutPartly(t, name, progressing)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			Config: deploymentConfigWaiting(name, "1m", "{ available_replicas = 1 }", 3),
		}},
	})
}

func TestAccManifestWaitAvailableReplicasTimesOut(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("deploy")
	rollOutPartly(t, name, progressing)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkDeploymentGone(t, name),
		Steps: []resource.TestStep{{
			// One pod of the new revision is available, so waiting for two
			// must not return.
			Config:      deploymentConfigWaiting(name, "5s", "{ available_replicas = 2 }", 3),
			ExpectError: regexp.MustCompile(`1 of 2 pods\s+of\s+the\s+new\s+revision\s+available`),
		}},
	})
}

// TestAccManifestWaitOutlastsProgressDeadline pins that a Deployment past its
// progress deadline doesn't end either wait early: the deadline may be the
// previous rollout's, so the wait runs until its timeout, whose error says
// what it was waiting for.
func TestAccManifestWaitOutlastsProgressDeadline(t *testing.T) {
	skipUnlessAcc(t)
	for _, tc := range []struct {
		name string
		wait string
		want *regexp.Regexp
	}{
		{"ready", "{ ready = true }", regexp.MustCompile(`last\s+status\s+Failed:\s+Progress\s+deadline\s+exceeded`)},
		{"available replicas", "{ available_replicas = 2 }", regexp.MustCompile(`1 of 2 pods\s+of\s+the\s+new\s+revision\s+available`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := acctest.RandomWithPrefix("deploy")
			rollOutPartly(t, name, stalled)
			resource.Test(t, resource.TestCase{
				ProtoV6ProviderFactories: providerFactories(),
				CheckDestroy:             checkDeploymentGone(t, name),
				Steps: []resource.TestStep{{
					Config:      deploymentConfigWaiting(name, "5s", tc.wait, 3),
					ExpectError: tc.want,
				}},
			})
		})
	}
}

// TestAccManifestWaitReadyOutlastsPartialRollout is the control for
// TestAccManifestWaitAvailableReplicas: the same rollout never satisfies the
// full wait.
func TestAccManifestWaitReadyOutlastsPartialRollout(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("deploy")
	rollOutPartly(t, name, progressing)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkDeploymentGone(t, name),
		Steps: []resource.TestStep{{
			Config:      deploymentConfigWaiting(name, "10s", "{ ready = true }", 3),
			ExpectError: literal("waiting for apps/v1/Deployment/default/" + name),
		}},
	})
}

// scaledDeploymentConfig is a Deployment whose manifest leaves the replicas
// to something else, running image, with the given wait.
func scaledDeploymentConfig(name, image, timeout, wait string) string {
	return providerConfig + fmt.Sprintf(`
resource "kube_manifest" "test" {
  cluster = "test"
  wait    = %[4]s
  timeout = %[3]q
  manifest = {
    apiVersion = "apps/v1"
    kind       = "Deployment"
    metadata   = { name = %[1]q, namespace = "default" }
    spec = {
      selector = { matchLabels = { app = %[1]q } }
      template = {
        metadata = { labels = { app = %[1]q } }
        spec     = { containers = [{ name = "app", image = %[2]q }] }
      }
    }
  }
}
`, name, image, timeout, wait)
}

// autoscaleToZero scales the named Deployment to zero through its scale
// subresource, as an autoscaler would.
func autoscaleToZero(t *testing.T, name string) {
	t.Helper()
	deployments := clientset(t).AppsV1().Deployments("default")
	sc, err := deployments.GetScale(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("GetScale: %v", err)
	}
	sc.Spec.Replicas = 0
	if _, err := deployments.UpdateScale(t.Context(), name, sc, metav1.UpdateOptions{FieldManager: "autoscaler"}); err != nil {
		t.Fatalf("UpdateScale: %v", err)
	}
}

// scaledRollout says how rollOutScaled plays the Deployment controller and
// the autoscaler that owns the Deployment's replicas.
type scaledRollout struct {
	// available makes each new revision's pod available.
	available bool
	// undo, once armed, scales the Deployment back to 0 the first time it is
	// above 0, before any new pod is available, as an autoscaler whose
	// cooldown ran out would.
	undo   bool
	armed  atomic.Bool
	undone atomic.Bool
}

// rollOutScaled plays the Deployment controller for the named Deployment:
// each generation it observes gets a ReplicaSet of the new revision with the
// Deployment's replicas, and, at zero replicas, nothing to wait for.
func rollOutScaled(t *testing.T, name string, r *scaledRollout) {
	apps := clientset(t).AppsV1()
	deployments, replicaSets := apps.Deployments("default"), apps.ReplicaSets("default")
	var wg sync.WaitGroup
	t.Cleanup(wg.Wait)
	wg.Go(func() {
		ctx := t.Context()
		for ctx.Err() == nil {
			// Errors, such as a conflict with the provider, retry on the next
			// tick.
			if d, err := deployments.Get(ctx, name, metav1.GetOptions{}); err == nil && d.Status.ObservedGeneration != d.Generation {
				replicas := *d.Spec.Replicas
				if replicas > 0 && r.undo && r.armed.Load() && !r.undone.Load() {
					if sc, err := deployments.GetScale(ctx, name, metav1.GetOptions{}); err == nil {
						sc.Spec.Replicas = 0
						if _, err := deployments.UpdateScale(ctx, name, sc, metav1.UpdateOptions{FieldManager: "autoscaler"}); err == nil {
							r.undone.Store(true)
						}
					}
				} else {
					_ = observeScaled(ctx, deployments, replicaSets, d, r.available)
				}
			}
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
	})
}

// observeScaled reports d's generation observed, with a ReplicaSet of the new
// revision holding d's replicas, whose pods are all available or none.
func observeScaled(ctx context.Context, deployments appsv1client.DeploymentInterface, replicaSets appsv1client.ReplicaSetInterface, d *appsv1.Deployment, available bool) error {
	replicas := *d.Spec.Replicas
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation}
	if replicas > 0 {
		revision := strconv.FormatInt(d.Generation, 10)
		rs, err := replicaSets.Create(ctx, &appsv1.ReplicaSet{
			Name:            d.Name + "-" + revision,
			Namespace:       d.Namespace,
			Labels:          d.Spec.Template.Labels,
			Annotations:     map[string]string{revisionAnnotation: revision},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(d, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
			Spec:            appsv1.ReplicaSetSpec{Replicas: d.Spec.Replicas, Selector: d.Spec.Selector, Template: d.Spec.Template},
		}, metav1.CreateOptions{})
		if err != nil {
			return err
		}
		var ready int32
		if available {
			ready = replicas
		}
		rs.Status = appsv1.ReplicaSetStatus{Replicas: replicas, ReadyReplicas: ready, AvailableReplicas: ready, ObservedGeneration: rs.Generation}
		if _, err := replicaSets.UpdateStatus(ctx, rs, metav1.UpdateOptions{}); err != nil {
			return err
		}
		d.Status.Replicas, d.Status.UpdatedReplicas, d.Status.ReadyReplicas, d.Status.AvailableReplicas = replicas, replicas, ready, ready
		d.Status.Conditions = []appsv1.DeploymentCondition{progressing}
	}
	_, err := deployments.UpdateStatus(ctx, d, metav1.UpdateOptions{})
	return err
}

// checkReplicas checks the named Deployment's replicas, and that the
// provider's apply doesn't own them, so the next apply leaves them be.
func checkReplicas(t *testing.T, name string, want int32) resource.TestCheckFunc {
	return func(*terraform.State) error {
		d, err := clientset(t).AppsV1().Deployments("default").Get(t.Context(), name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if got := *d.Spec.Replicas; got != want {
			return fmt.Errorf("replicas: got = %d, want = %d", got, want)
		}
		for _, mf := range d.ManagedFields {
			if mf.Manager == fieldManager && mf.Operation == metav1.ManagedFieldsOperationApply && strings.Contains(string(mf.FieldsV1.GetRawBytes()), `"f:replicas"`) {
				return fmt.Errorf("the apply owns spec.replicas: %s", mf.FieldsV1.GetRawBytes())
			}
		}
		return nil
	}
}

// TestAccManifestWaitScaleFromZero rolls out a new revision of a Deployment
// an autoscaler has scaled to zero, with a manifest that leaves the replicas
// out: the wait scales it to 1 and waits for the new pod. The next plan is
// empty, as the replicas aren't the manifest's.
func TestAccManifestWaitScaleFromZero(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("deploy")
	rollOutScaled(t, name, &scaledRollout{available: true})
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			Config: scaledDeploymentConfig(name, "example.invalid/app:1", "1m", "{ available_replicas = 1 }"),
			Check:  checkReplicas(t, name, 1),
		}, {
			PreConfig: func() { autoscaleToZero(t, name) },
			Config:    scaledDeploymentConfig(name, "example.invalid/app:2", "1m", "{ available_replicas = 1 }"),
			Check:     checkReplicas(t, name, 1),
		}},
	})
}

// TestAccManifestWaitScaleFromZeroForbidden scales from zero as a user who
// may not use the scale subresource: the apply fails and names the
// permission, rather than pass a revision it never saw start.
func TestAccManifestWaitScaleFromZeroForbidden(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("deploy")
	rollOutScaled(t, name, &scaledRollout{available: true})
	all := []string{"get", "list", "watch", "create", "update", "patch", "delete"}
	noScale := connectAs(userWithRules(t,
		rbacv1.PolicyRule{APIGroups: []string{"apps"}, Resources: []string{"deployments", "replicasets"}, Verbs: all},
	))
	resource.Test(t, resource.TestCase{
		CheckDestroy: checkDeploymentGone(t, name),
		Steps: []resource.TestStep{{
			ProtoV6ProviderFactories: providerFactories(),
			Config:                   scaledDeploymentConfig(name, "example.invalid/app:1", "1m", "{ available_replicas = 1 }"),
		}, {
			PreConfig:                func() { autoscaleToZero(t, name) },
			ProtoV6ProviderFactories: noScale,
			Config:                   scaledDeploymentConfig(name, "example.invalid/app:2", "1m", "{ available_replicas = 1 }"),
			ExpectError:              regexp.MustCompile(`needs\s+get\s+and\s+update\s+on\s+deployments/scale`),
		}},
	})
}

// TestAccManifestWaitKeepsSetZeroReplicas applies a manifest that sets
// replicas to 0: the wait has nothing to wait for and leaves them at 0.
func TestAccManifestWaitKeepsSetZeroReplicas(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("deploy")
	rollOutScaled(t, name, &scaledRollout{available: true})
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			Config: deploymentConfigWaiting(name, "1m", "{ available_replicas = 1 }", 0),
			Check: func(*terraform.State) error {
				d, err := clientset(t).AppsV1().Deployments("default").Get(t.Context(), name, metav1.GetOptions{})
				if err != nil {
					return err
				}
				if got := *d.Spec.Replicas; got != 0 {
					return fmt.Errorf("replicas: got = %d, want = 0", got)
				}
				return nil
			},
		}},
	})
}

// TestAccManifestWaitScaleFromZeroAgain has the autoscaler scale the
// Deployment back to zero before its new pod is available: the wait scales it
// up again rather than count zero replicas as done.
func TestAccManifestWaitScaleFromZeroAgain(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("deploy")
	r := &scaledRollout{available: true, undo: true}
	rollOutScaled(t, name, r)
	wait := "{ available_replicas = 1 }"
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			Config: scaledDeploymentConfig(name, "example.invalid/app:1", "1m", wait),
		}, {
			PreConfig: func() {
				autoscaleToZero(t, name)
				r.armed.Store(true)
			},
			Config: scaledDeploymentConfig(name, "example.invalid/app:2", "1m", wait),
			Check: resource.ComposeTestCheckFunc(checkReplicas(t, name, 1), func(*terraform.State) error {
				if !r.undone.Load() {
					return errors.New("the autoscaler never scaled the Deployment back to zero")
				}
				return nil
			}),
		}},
	})
}

// TestAccManifestWaitScaleFromZeroTimesOut rolls out a revision whose pod
// never becomes available, from zero replicas: the apply fails at its timeout
// and says what it was waiting for.
func TestAccManifestWaitScaleFromZeroTimesOut(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("deploy")
	rollOutScaled(t, name, &scaledRollout{})
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkDeploymentGone(t, name),
		Steps: []resource.TestStep{{
			Config: scaledDeploymentConfig(name, "example.invalid/app:1", "1m", "null"),
		}, {
			PreConfig:   func() { autoscaleToZero(t, name) },
			Config:      scaledDeploymentConfig(name, "example.invalid/app:2", "5s", "{ available_replicas = 1 }"),
			ExpectError: regexp.MustCompile(`0 of 1 pods\s+of\s+the\s+new\s+revision\s+available`),
		}},
	})
}

func TestAccManifestWaitRejected(t *testing.T) {
	skipUnlessAcc(t)
	configMap := func(wait string) string {
		return providerConfig + fmt.Sprintf(`
resource "kube_manifest" "test" {
  cluster  = "test"
  wait     = %s
  manifest = { apiVersion = "v1", kind = "ConfigMap", metadata = { name = "never", namespace = "default" } }
}
`, wait)
	}
	for _, tc := range []struct {
		name   string
		config string
		want   string
	}{
		{"both set", deploymentConfigWaiting("never", "1m", "{ ready = true, available_replicas = 1 }", 1), "Set exactly one of ready and available_replicas."},
		{"neither set", deploymentConfigWaiting("never", "1m", "{}", 1), "Set exactly one of ready and available_replicas."},
		{"ready false", deploymentConfigWaiting("never", "1m", "{ ready = false }", 1), "ready must be true."},
		{"no replicas", deploymentConfigWaiting("never", "1m", "{ available_replicas = 0 }", 1), "available_replicas must be at least 1."},
		{"not a Deployment", configMap("{ available_replicas = 1 }"), "available_replicas only applies to apps Deployments"},
		{"a Deployment in another group", providerConfig + `
resource "kube_manifest" "test" {
  cluster  = "test"
  wait     = { available_replicas = 1 }
  manifest = { apiVersion = "example.com/v1", kind = "Deployment", metadata = { name = "never", namespace = "default" } }
}
`, "available_replicas only applies to apps Deployments"},
		{"not a Deployment, data unknown at plan", providerConfig + `
resource "terraform_data" "value" {
  input = "x"
}

resource "kube_manifest" "test" {
  cluster = "test"
  wait    = { available_replicas = 1 }
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = "never", namespace = "default" }
    data       = { a = terraform_data.value.output }
  }
}
`, "available_replicas only applies to apps Deployments"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resource.Test(t, resource.TestCase{
				ProtoV6ProviderFactories: providerFactories(),
				Steps: []resource.TestStep{{
					Config:      tc.config,
					PlanOnly:    true,
					ExpectError: literal(tc.want),
				}},
			})
		})
	}
}

// TestAccManifestWaitRejectedOnceKnown sets wait from values only known after
// apply: the plan can't check them, and the apply must reject them before the
// object is created.
func TestAccManifestWaitRejectedOnceKnown(t *testing.T) {
	skipUnlessAcc(t)
	for _, tc := range []struct {
		name  string
		input string
		wait  string
		want  string
	}{
		{"ready false", "false", "{ ready = terraform_data.value.output }", "ready must be true."},
		{"no replicas", "0", "{ available_replicas = terraform_data.value.output }", "available_replicas must be at least 1."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := acctest.RandomWithPrefix("cm")
			resource.Test(t, resource.TestCase{
				ProtoV6ProviderFactories: providerFactories(),
				CheckDestroy:             checkConfigMapGone(t, name),
				Steps: []resource.TestStep{{
					Config: providerConfig + fmt.Sprintf(`
resource "terraform_data" "value" {
  input = %[2]s
}

resource "kube_manifest" "test" {
  cluster  = "test"
  wait     = %[3]s
  manifest = { apiVersion = "v1", kind = "ConfigMap", metadata = { name = %[1]q, namespace = "default" } }
}
`, name, tc.input, tc.wait),
					ExpectError: literal(tc.want),
				}, {
					// The rejected apply must not have created the object: a
					// created one would be tainted in state and removed by
					// destroy, which CheckDestroy can't tell apart.
					PreConfig: func() {
						_, err := clientset(t).CoreV1().ConfigMaps("default").Get(t.Context(), name, metav1.GetOptions{})
						if !apierrors.IsNotFound(err) {
							t.Fatalf("ConfigMap %s after the rejected apply: got err = %v, want not found", name, err)
						}
					},
					Config: providerConfig,
				}},
			})
		})
	}
}

func checkDeploymentGone(t *testing.T, name string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		_, err := clientset(t).AppsV1().Deployments("default").Get(t.Context(), name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		return fmt.Errorf("deployment %s still exists", name)
	}
}

func TestAccManifestDeleteWaitsForFinalizers(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	configMaps := clientset(t).CoreV1().ConfigMaps("default")

	// Hold the ConfigMap with a finalizer, and release it only once its
	// deletion has started, as the finalizer's owner would.
	var wg sync.WaitGroup
	t.Cleanup(wg.Wait)
	wg.Go(func() {
		ctx := t.Context()
		for ctx.Err() == nil {
			cm, err := configMaps.Get(ctx, name, metav1.GetOptions{})
			if err == nil && cm.DeletionTimestamp != nil {
				cm.Finalizers = nil
				if _, err := configMaps.Update(ctx, cm, metav1.UpdateOptions{}); err == nil {
					return
				}
			}
			select {
			case <-ctx.Done():
			case <-time.After(100 * time.Millisecond):
			}
		}
	})

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, name),
		Steps: []resource.TestStep{{
			Config: providerConfig + fmt.Sprintf(`
resource "kube_manifest" "test" {
  cluster = "test"
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = %q, namespace = "default", finalizers = ["example.com/hold"] }
  }
}
`, name),
		}},
	})
}

func TestAccManifestCustomResourceWithItsDefinition(t *testing.T) {
	skipUnlessAcc(t)
	group := acctest.RandomWithPrefix("g") + ".example.com"
	name := acctest.RandomWithPrefix("w")
	widgets := schema.GroupVersionResource{Group: group, Version: "v1", Resource: "widgets"}

	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			Config: providerConfig + fmt.Sprintf(`
resource "kube_manifest" "crd" {
  cluster = "test"
  wait    = { ready = true }
  manifest = {
    apiVersion = "apiextensions.k8s.io/v1"
    kind       = "CustomResourceDefinition"
    metadata   = { name = "widgets.%[1]s" }
    spec = {
      group = %[1]q
      names = { kind = "Widget", plural = "widgets", singular = "widget", listKind = "WidgetList" }
      scope = "Namespaced"
      versions = [{
        name    = "v1"
        served  = true
        storage = true
        schema = { openAPIV3Schema = {
          type       = "object"
          properties = { spec = { type = "object", properties = { size = { type = "string" } } } }
        } }
      }]
    }
  }
}

resource "kube_manifest" "widget" {
  cluster = "test"
  manifest = {
    apiVersion = "%[1]s/v1"
    kind       = "Widget"
    metadata   = { name = %[2]q, namespace = "default" }
    spec       = { size = "large" }
  }
  depends_on = [kube_manifest.crd]
}
`, group, name),
			Check: func(*terraform.State) error {
				dyn, err := dynamic.NewForConfig(testConfig)
				if err != nil {
					return err
				}
				w, err := dyn.Resource(widgets).Namespace("default").Get(t.Context(), name, metav1.GetOptions{})
				if err != nil {
					return err
				}
				if got, want := w.Object["spec"], map[string]any{"size": "large"}; !cmp.Equal(got, want) {
					return fmt.Errorf("widget spec: got = %v, want = %v", got, want)
				}
				return nil
			},
		}},
	})
}

func TestAccManifestsFunction(t *testing.T) {
	skipUnlessAcc(t)
	a, b := acctest.RandomWithPrefix("cm"), acctest.RandomWithPrefix("cm")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy: resource.ComposeTestCheckFunc(
			checkConfigMapGone(t, a),
			checkConfigMapGone(t, b),
		),
		Steps: []resource.TestStep{{
			// count rather than for_each: the testing framework can't destroy
			// for_each instances keyed by strings.
			Config: providerConfig + fmt.Sprintf(`
locals {
  objects = provider::kube::manifests(<<-EOT
    ---
    apiVersion: v1
    kind: ConfigMap
    metadata:
      name: %[1]s
      namespace: default
    data:
      replicas: "3"
    ---
    apiVersion: v1
    kind: ConfigMap
    metadata:
      name: %[2]s
      namespace: default
  EOT
  )
  keys = sort(keys(local.objects))
}

resource "kube_manifest" "test" {
  count    = length(local.keys)
  cluster  = "test"
  manifest = local.objects[local.keys[count.index]]
}

output "keys" {
  value = local.keys
}
`, a, b),
			ConfigStateChecks: []statecheck.StateCheck{
				statecheck.ExpectKnownOutputValue("keys", knownvalue.SetExact([]knownvalue.Check{
					knownvalue.StringExact("ConfigMap/default/" + a),
					knownvalue.StringExact("ConfigMap/default/" + b),
				})),
			},
			Check: resource.ComposeTestCheckFunc(
				checkConfigMapData(t, a, map[string]string{"replicas": "3"}),
				checkConfigMapData(t, b, nil),
			),
		}},
	})
}

func TestAccManifestDryRunRejectsAtPlan(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, name),
		Steps: []resource.TestStep{{
			// A ConfigMap has no spec, so the API server rejects the field.
			Config: providerConfig + fmt.Sprintf(`
resource "kube_manifest" "test" {
  cluster = "test"
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = %q, namespace = "default" }
    spec       = { a = "1" }
  }
}
`, name),
			PlanOnly:    true,
			ExpectError: literal("Dry run rejected the manifest"),
		}},
	})
}

func TestAccManifestDryRunRunsAdmission(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	label := acctest.RandomWithPrefix("deny")
	denyLabel(t, label, "")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, name),
		Steps: []resource.TestStep{{
			Config: providerConfig + fmt.Sprintf(`
resource "kube_manifest" "test" {
  cluster = "test"
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = %q, namespace = "default", labels = { %q = "x" } }
  }
}
`, name, label),
			PlanOnly:    true,
			ExpectError: literal("denied by " + label),
		}},
	})
}

// denyLabel installs a ValidatingAdmissionPolicy that rejects ConfigMaps
// carrying label, with reason if it isn't empty, and waits until the API
// server enforces it.
func denyLabel(t *testing.T, label, reason string) {
	t.Helper()
	dyn, err := dynamic.NewForConfig(testConfig)
	if err != nil {
		t.Fatalf("building dynamic client: %v", err)
	}
	policies := dyn.Resource(schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicies"})
	validation := map[string]any{
		"expression": fmt.Sprintf("!has(object.metadata.labels) || !(%q in object.metadata.labels)", label),
		"message":    "denied by " + label,
	}
	if reason != "" {
		validation["reason"] = reason
	}
	bindings := dyn.Resource(schema.GroupVersionResource{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicybindings"})
	policy := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1",
		"kind":       "ValidatingAdmissionPolicy",
		"metadata":   map[string]any{"name": label},
		"spec": map[string]any{
			"matchConstraints": map[string]any{"resourceRules": []any{map[string]any{
				"apiGroups": []any{""}, "apiVersions": []any{"v1"},
				"operations": []any{"CREATE", "UPDATE"}, "resources": []any{"configmaps"},
			}}},
			"validations": []any{validation},
		},
	}}
	binding := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "admissionregistration.k8s.io/v1",
		"kind":       "ValidatingAdmissionPolicyBinding",
		"metadata":   map[string]any{"name": label},
		"spec":       map[string]any{"policyName": label, "validationActions": []any{"Deny"}},
	}}
	if _, err := policies.Create(t.Context(), policy, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating policy: %v", err)
	}
	if _, err := bindings.Create(t.Context(), binding, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating binding: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		_ = bindings.Delete(ctx, label, metav1.DeleteOptions{})
		_ = policies.Delete(ctx, label, metav1.DeleteOptions{})
	})

	// Policies take effect asynchronously: probe with a dry-run create.
	probe := &corev1.ConfigMap{GenerateName: "probe-", Labels: map[string]string{label: "x"}}
	if err := wait.PollUntilContextTimeout(t.Context(), 100*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		_, err := clientset(t).CoreV1().ConfigMaps("default").Create(ctx, probe, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
		return err != nil, nil
	}); err != nil {
		t.Fatalf("waiting for the policy to take effect: %v", err)
	}
}

func TestAccManifestDryRunReportsForbiddenAdmission(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	label := acctest.RandomWithPrefix("deny")
	// Admission answers 403 here, as a missing permission does, but the
	// identity may patch, so this is a rejection.
	denyLabel(t, label, "Forbidden")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, name),
		Steps: []resource.TestStep{{
			Config: providerConfig + fmt.Sprintf(`
resource "kube_manifest" "test" {
  cluster = "test"
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = %q, namespace = "default", labels = { %q = "x" } }
  }
}
`, name, label),
			PlanOnly:    true,
			ExpectError: literal("denied by " + label),
		}},
	})
}

func TestAccManifestDryRunSkipsWithoutPatchPermission(t *testing.T) {
	skipUnlessAcc(t)
	resource.Test(t, resource.TestCase{
		// A read-only identity, as a pull request's plan runs under.
		ProtoV6ProviderFactories: connectAs(reader(t)),
		Steps: []resource.TestStep{{
			Config:             configMapIn("default", acctest.RandomWithPrefix("cm")),
			PlanOnly:           true,
			ExpectNonEmptyPlan: true,
		}},
	})
}

func TestAccManifestDryRunSkipsCreateWithoutCreatePermission(t *testing.T) {
	skipUnlessAcc(t)
	resource.Test(t, resource.TestCase{
		// Applying a new object authorizes create as well as patch.
		ProtoV6ProviderFactories: connectAs(userWith(t, "get", "list", "watch", "patch")),
		Steps: []resource.TestStep{{
			Config:             configMapIn("default", acctest.RandomWithPrefix("cm")),
			PlanOnly:           true,
			ExpectNonEmptyPlan: true,
		}},
	})
}

func TestAccManifestDryRunSkipsChangeWithoutPatchPermission(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	readOnly := connectAs(reader(t))
	resource.Test(t, resource.TestCase{
		CheckDestroy: checkConfigMapGone(t, name),
		Steps: []resource.TestStep{{
			ProtoV6ProviderFactories: providerFactories(),
			Config:                   configMapConfig(name, "", `{ a = "1" }`),
		}, {
			// A pull request changes the object: refresh and the dry run of the
			// change both run as the reader.
			ProtoV6ProviderFactories: readOnly,
			Config:                   configMapConfig(name, "", `{ a = "2" }`),
			PlanOnly:                 true,
			ExpectNonEmptyPlan:       true,
		}, {
			// Back to the applied config, so destroy runs as the writer.
			ProtoV6ProviderFactories: providerFactories(),
			Config:                   configMapConfig(name, "", `{ a = "1" }`),
		}},
	})
}

func TestAccManifestDryRunSkipsMissingNamespace(t *testing.T) {
	skipUnlessAcc(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			// The namespace would come from another resource in the same apply.
			Config:             configMapIn(acctest.RandomWithPrefix("ns"), acctest.RandomWithPrefix("cm")),
			PlanOnly:           true,
			ExpectNonEmptyPlan: true,
		}},
	})
}

func TestAccManifestDryRunSkipsMissingCluster(t *testing.T) {
	skipUnlessAcc(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: failingConnect(fmt.Errorf("describing cluster: %w", errClusterNotReady)),
		Steps: []resource.TestStep{{
			Config:             configMapIn("default", acctest.RandomWithPrefix("cm")),
			PlanOnly:           true,
			ExpectNonEmptyPlan: true,
		}},
	})
}

func TestAccManifestDryRunFailsOnCredentialError(t *testing.T) {
	skipUnlessAcc(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: failingConnect(errors.New("finding Google credentials: could not find default credentials")),
		Steps: []resource.TestStep{{
			Config:      configMapIn("default", acctest.RandomWithPrefix("cm")),
			PlanOnly:    true,
			ExpectError: literal("could not find default credentials"),
		}},
	})
}

// reader returns the configuration of a user who may get, list and watch
// every object but change none.
func reader(t *testing.T) *rest.Config {
	t.Helper()
	return userWith(t, "get", "list", "watch")
}

// userWith returns the configuration of a user who may use verbs on every
// object. envtest runs no controller manager, so the aggregated ClusterRoles
// such as view have no rules, and the test binds its own.
func userWith(t *testing.T, verbs ...string) *rest.Config {
	t.Helper()
	return userWithRules(t, rbacv1.PolicyRule{APIGroups: []string{"*"}, Resources: []string{"*"}, Verbs: verbs})
}

// userWithRules adds a user whose cluster role holds rules.
func userWithRules(t *testing.T, rules ...rbacv1.PolicyRule) *rest.Config {
	t.Helper()
	name := acctest.RandomWithPrefix("user")
	user, err := testEnv.ControlPlane.AddUser(envtest.User{Name: name}, testConfig)
	if err != nil {
		t.Fatalf("adding user: %v", err)
	}
	role := &rbacv1.ClusterRole{
		Name:  name,
		Rules: rules,
	}
	binding := &rbacv1.ClusterRoleBinding{
		Name:     name,
		RoleRef:  rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: name},
		Subjects: []rbacv1.Subject{{APIGroup: "rbac.authorization.k8s.io", Kind: "User", Name: name}},
	}
	rbac := clientset(t).RbacV1()
	if _, err := rbac.ClusterRoles().Create(t.Context(), role, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating role %s: %v", name, err)
	}
	if _, err := rbac.ClusterRoleBindings().Create(t.Context(), binding, metav1.CreateOptions{}); err != nil {
		t.Fatalf("binding %s: %v", name, err)
	}
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		_ = rbac.ClusterRoleBindings().Delete(ctx, name, metav1.DeleteOptions{})
		_ = rbac.ClusterRoles().Delete(ctx, name, metav1.DeleteOptions{})
	})
	return user.Config()
}

// connectAs serves the provider with every cluster resolving to the envtest
// API server as cfg's user.
func connectAs(cfg *rest.Config) map[string]func() (tfprotov6.ProviderServer, error) {
	return map[string]func() (tfprotov6.ProviderServer, error){
		"kube": providerserver.NewProtocol6WithError(&kubeProvider{
			connect: func(context.Context, clusterSpec) (*rest.Config, error) {
				return rest.CopyConfig(cfg), nil
			},
		}),
	}
}

// failingConnect serves the provider with every cluster failing to connect
// with err.
func failingConnect(err error) map[string]func() (tfprotov6.ProviderServer, error) {
	return map[string]func() (tfprotov6.ProviderServer, error){
		"kube": providerserver.NewProtocol6WithError(&kubeProvider{
			connect: func(context.Context, clusterSpec) (*rest.Config, error) {
				return nil, err
			},
		}),
	}
}

func configMapIn(namespace, name string) string {
	return providerConfig + fmt.Sprintf(`
resource "kube_manifest" "test" {
  cluster = "test"
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = %q, namespace = %q }
  }
}
`, name, namespace)
}

func TestAccManifestDryRunSkipsUnchanged(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	label := acctest.RandomWithPrefix("deny")
	config := providerConfig + fmt.Sprintf(`
resource "kube_manifest" "test" {
  cluster = "test"
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = %q, namespace = "default", labels = { %q = "x" } }
  }
}
`, name, label)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, name),
		Steps: []resource.TestStep{{
			Config: config,
		}, {
			// A policy that would reject the object doesn't fail a plan that
			// leaves it unchanged: the dry run only covers planned changes.
			PreConfig: func() { denyLabel(t, label, "") },
			Config:    config,
			PlanOnly:  true,
		}},
	})
}

func TestAccManifestImport(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, name),
		Steps: []resource.TestStep{{
			// Installed by something else, as Helm would.
			PreConfig: func() { applyAs(t, "helm", name, map[string]string{"a": "1", "b": "2"}) },
			Config: configMapConfig(name, "", `{ a = "1" }`) + fmt.Sprintf(`
import {
  to = kube_manifest.test
  id = "test/v1/ConfigMap/default/%s"
}
`, name),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("kube_manifest.test", plancheck.ResourceActionUpdate)},
			},
			// Applying the same value of a makes the two managers share it,
			// and b stays with the manager that set it.
			Check: resource.ComposeTestCheckFunc(
				checkConfigMapData(t, name, map[string]string{"a": "1", "b": "2"}),
				checkOwnedFields(t, name, map[string][]string{"terraform-kube": {"a"}, "helm": {"a", "b"}}),
				resource.TestCheckResourceAttr("kube_manifest.test", "id", "test/v1/ConfigMap/default/"+name),
				checkUID(t, name, new(string)),
			),
		}},
	})
}

// checkOwnedFields compares which data keys of the ConfigMap each field
// manager owns.
func checkOwnedFields(t *testing.T, name string, want map[string][]string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		cm, err := clientset(t).CoreV1().ConfigMaps("default").Get(t.Context(), name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		got := make(map[string][]string, len(cm.ManagedFields))
		for _, mf := range cm.ManagedFields {
			var fields struct {
				Data map[string]any `json:"f:data"`
			}
			if err := json.Unmarshal(mf.FieldsV1.GetRawBytes(), &fields); err != nil {
				return err
			}
			for k := range fields.Data {
				if key, ok := strings.CutPrefix(k, "f:"); ok {
					got[mf.Manager] = append(got[mf.Manager], key)
				}
			}
		}
		if diff := cmp.Diff(want, got, cmpopts.SortSlices(func(a, b string) bool { return a < b })); diff != "" {
			return fmt.Errorf("owned data keys (-want, +got):\n%s", diff)
		}
		return nil
	}
}

// requestLog records the path of every request the provider sends.
type requestLog struct {
	mu    sync.Mutex
	paths []string
}

func (l *requestLog) secretPaths() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, p := range l.paths {
		if strings.Contains(p, "/secrets") {
			out = append(out, p)
		}
	}
	return out
}

// recordingFactories serve the real provider like providerFactories, with
// every request it sends recorded in log.
func recordingFactories(log *requestLog) map[string]func() (tfprotov6.ProviderServer, error) {
	return map[string]func() (tfprotov6.ProviderServer, error){
		"kube": providerserver.NewProtocol6WithError(&kubeProvider{
			connect: func(context.Context, clusterSpec) (*rest.Config, error) {
				cfg := rest.CopyConfig(testConfig)
				cfg.Wrap(func(rt http.RoundTripper) http.RoundTripper {
					return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
						log.mu.Lock()
						log.paths = append(log.paths, req.URL.Path)
						log.mu.Unlock()
						return rt.RoundTrip(req)
					})
				})
				return cfg, nil
			},
		}),
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// TestAccManifestRefusesSecretBeforeRequest plans a Secret manifest and then
// imports a Secret ID into a ConfigMap manifest, and checks that neither sent
// a request for a Secret, before importing the ConfigMap the same way.
func TestAccManifestRefusesSecretBeforeRequest(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	secret := acctest.RandomWithPrefix("creds")
	if _, err := clientset(t).CoreV1().Secrets("default").Create(t.Context(), &corev1.Secret{
		Name:       secret,
		Namespace:  "default",
		StringData: map[string]string{"token": "do-not-read"},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating the Secret: %v", err)
	}
	t.Cleanup(func() {
		_ = clientset(t).CoreV1().Secrets("default").Delete(context.Background(), secret, metav1.DeleteOptions{})
	})
	// The import ID is an expression, as in a configuration that derives it
	// from a module output, not a literal. The testing framework can't read
	// state for a for_each instance, so the resource and import are single.
	computed := func(id string) string {
		return providerConfig + fmt.Sprintf(`
locals {
  ids = { adopt = %q }
}

resource "kube_manifest" "test" {
  cluster  = "test"
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = %q, namespace = "default" }
    data       = { a = "1" }
  }
}

import {
  to = kube_manifest.test
  id = local.ids["adopt"]
}
`, id, name)
	}
	log := &requestLog{}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: recordingFactories(log),
		CheckDestroy:             checkConfigMapGone(t, name),
		Steps: []resource.TestStep{{
			// A manifest naming the existing Secret, as a configuration that
			// lets a controller fill in its data would.
			Config: providerConfig + fmt.Sprintf(`
resource "kube_manifest" "secret" {
  cluster  = "test"
  manifest = {
    apiVersion = "v1"
    kind       = "Secret"
    metadata   = { name = %q, namespace = "default" }
    data       = { token = "" }
  }
}
`, secret),
			ExpectError: literal(secretRefusedSummary),
		}, {
			PreConfig:   func() { applyAs(t, "helm", name, map[string]string{"a": "1"}) },
			Config:      computed("test/v1/Secret/default/" + secret),
			ExpectError: literal(secretRefusedSummary),
		}, {
			PreConfig: func() {
				if got := log.secretPaths(); len(got) != 0 {
					t.Fatalf("the refused import sent requests for Secrets: %v", got)
				}
			},
			Config: computed("test/v1/ConfigMap/default/" + name),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("kube_manifest.test", plancheck.ResourceActionUpdate)},
			},
			Check: checkConfigMapData(t, name, map[string]string{"a": "1"}),
		}},
	})
}

func TestAccManifestImportRefusesMissingObject(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			Config: configMapConfig(name, "", `{ a = "1" }`) + fmt.Sprintf(`
import {
  to = kube_manifest.test
  id = "test/v1/ConfigMap/default/%s"
}
`, name),
			ExpectError: literal("Cannot import non-existent remote object"),
		}},
	})
}

func TestAccManifestForceConflicts(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, name),
		Steps: []resource.TestStep{{
			Config: configMapConfig(name, "", `{ a = "1" }`),
		}, {
			// Another manager takes a over, and the dry run reports the
			// conflict at plan.
			PreConfig:   func() { applyAs(t, "someone-else", name, map[string]string{"a": "theirs"}) },
			Config:      configMapConfig(name, "force_conflicts = false", `{ a = "2" }`),
			ExpectError: literal(`conflict with "someone-else"`),
		}, {
			Config: configMapConfig(name, "force_conflicts = true", `{ a = "2" }`),
			Check:  checkConfigMapData(t, name, map[string]string{"a": "2"}),
		}},
	})
}

func TestAccManifestUnconfiguredClusterFailsPlan(t *testing.T) {
	skipUnlessAcc(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			Config: providerConfig + fmt.Sprintf(`
resource "kube_manifest" "test" {
  cluster = "tset"
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = %q, namespace = "default" }
  }
}
`, acctest.RandomWithPrefix("cm")),
			PlanOnly:    true,
			ExpectError: literal(`cluster "tset" is not in the provider's clusters map`),
		}},
	})
}

func TestAccManifestRemovedClusterExplainsWayOut(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, name),
		Steps: []resource.TestStep{{
			Config: configMapConfig(name, "", `{ a = "1" }`),
		}, {
			// The cluster leaves the map together with its resources.
			Config: `
provider "kube" {
  clusters = {}
}
`,
			ExpectError: regexp.MustCompile(`(?s)cluster "test" is not in the provider's clusters map.*terraform state rm`),
		}, {
			Config: configMapConfig(name, "", `{ a = "1" }`),
		}},
	})
}

func TestAccManifestDeleteNamesFinalizers(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	config := providerConfig + fmt.Sprintf(`
resource "kube_manifest" "test" {
  cluster = "test"
  timeout = "3s"
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = %q, namespace = "default", finalizers = ["example.com/hold"] }
  }
}
`, name)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, name),
		Steps: []resource.TestStep{{
			Config: config,
		}, {
			Config:      config,
			Destroy:     true,
			ExpectError: literal("finalizers still set: example.com/hold"),
		}, {
			// Release the object, as the finalizer's owner would.
			PreConfig: func() {
				configMaps := clientset(t).CoreV1().ConfigMaps("default")
				cm, err := configMaps.Get(t.Context(), name, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("getting configmap: %v", err)
				}
				cm.Finalizers = nil
				if _, err := configMaps.Update(t.Context(), cm, metav1.UpdateOptions{}); err != nil {
					t.Fatalf("removing finalizer: %v", err)
				}
			},
			Config:  config,
			Destroy: true,
		}},
	})
}

// configMapInDefault leaves the namespace out, as helm_template output often
// does, so the object lands in "default".
func configMapInDefault(name string) string {
	return providerConfig + fmt.Sprintf(`
resource "kube_manifest" "test" {
  cluster = "test"
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = %q }
    data       = { a = "1" }
  }
}
`, name)
}

func TestAccManifestImportWithoutNamespaceUpdates(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, name),
		Steps: []resource.TestStep{{
			PreConfig: func() { applyAs(t, "helm", name, map[string]string{"a": "1", "b": "2"}) },
			Config: configMapInDefault(name) + fmt.Sprintf(`
import {
  to = kube_manifest.test
  id = "test/v1/ConfigMap/default/%s"
}
`, name),
			// Replacing would delete the object and the fields helm owns.
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("kube_manifest.test", plancheck.ResourceActionUpdate)},
			},
			Check: checkConfigMapData(t, name, map[string]string{"a": "1", "b": "2"}),
		}},
	})
}

func TestAccManifestExplicitDefaultNamespaceUpdates(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, name),
		Steps: []resource.TestStep{{
			Config: configMapInDefault(name),
		}, {
			Config: configMapConfig(name, "", `{ a = "1" }`),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("kube_manifest.test", plancheck.ResourceActionUpdate)},
			},
		}},
	})
}

func TestAccManifestIdentityChangeWithUnknownDataReplaces(t *testing.T) {
	skipUnlessAcc(t)
	before, after := acctest.RandomWithPrefix("cm"), acctest.RandomWithPrefix("cm")
	config := func(name, value string) string {
		return providerConfig + fmt.Sprintf(`
# Changing input makes output unknown until apply.
resource "terraform_data" "value" {
  input = %[2]q
}

resource "kube_manifest" "test" {
  cluster = "test"
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = %[1]q, namespace = "default" }
    data       = { a = terraform_data.value.output }
  }
}
`, name, value)
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, after),
		Steps: []resource.TestStep{{
			Config: config(before, "1"),
		}, {
			Config: config(after, "2"),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("kube_manifest.test", plancheck.ResourceActionReplace)},
			},
			Check: resource.ComposeTestCheckFunc(
				checkConfigMapGone(t, before),
				checkConfigMapData(t, after, map[string]string{"a": "2"}),
			),
		}},
	})
}

func TestAccManifestServerSpellingIsNotDrift(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("quota")
	config := providerConfig + fmt.Sprintf(`
resource "kube_manifest" "test" {
  cluster = "test"
  manifest = {
    apiVersion = "v1"
    kind       = "ResourceQuota"
    metadata   = { name = %q, namespace = "default" }
    spec       = { hard = { "requests.memory" = "1024Mi", "requests.cpu" = "1000m" } }
  }
}
`, name)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			// The server stores 1Gi and 1. The empty plan the framework
			// expects after this apply is the assertion.
			Config: config,
			Check: func(*terraform.State) error {
				q, err := clientset(t).CoreV1().ResourceQuotas("default").Get(t.Context(), name, metav1.GetOptions{})
				if err != nil {
					return err
				}
				memory := q.Spec.Hard[corev1.ResourceRequestsMemory]
				if got, want := memory.String(), "1Gi"; got != want {
					return fmt.Errorf("stored requests.memory: got = %q, want = %q", got, want)
				}
				return nil
			},
		}},
	})
}

func TestAccManifestRespelledOpaqueStringIsDrift(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, name),
		Steps: []resource.TestStep{{
			Config: configMapConfig(name, "", `{ a = "1000" }`),
		}, {
			// The same quantity, but not the same string for whoever reads it.
			PreConfig:          func() { applyAs(t, "someone-else", name, map[string]string{"a": "1k"}) },
			Config:             configMapConfig(name, "", `{ a = "1000" }`),
			PlanOnly:           true,
			ExpectNonEmptyPlan: true,
		}, {
			Config: configMapConfig(name, "", `{ a = "1000" }`),
			Check:  checkConfigMapData(t, name, map[string]string{"a": "1000"}),
		}},
	})
}

func TestAccManifestUnknownNameReplaces(t *testing.T) {
	skipUnlessAcc(t)
	before, after := acctest.RandomWithPrefix("cm"), acctest.RandomWithPrefix("cm")
	config := func(name string) string {
		return providerConfig + fmt.Sprintf(`
# Changing input makes output, and so the name, unknown until apply.
resource "terraform_data" "name" {
  input = %q
}

resource "kube_manifest" "test" {
  cluster = "test"
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = terraform_data.name.output, namespace = "default" }
  }
}
`, name)
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, after),
		Steps: []resource.TestStep{{
			Config: config(before),
		}, {
			Config: config(after),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("kube_manifest.test", plancheck.ResourceActionReplace)},
			},
			Check: resource.ComposeTestCheckFunc(
				checkConfigMapGone(t, before),
				checkConfigMapData(t, after, nil),
			),
		}},
	})
}

func TestAccManifestCreateRefusesExistingObject(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	t.Cleanup(func() {
		_ = clientset(t).CoreV1().ConfigMaps("default").Delete(context.WithoutCancel(t.Context()), name, metav1.DeleteOptions{})
	})
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			// Installed by something else, as Helm would.
			PreConfig:   func() { applyAs(t, "helm", name, map[string]string{"a": "helm"}) },
			Config:      configMapConfig(name, "", `{ a = "terraform" }`),
			ExpectError: literal("v1/ConfigMap/default/" + name + " already exists"),
		}},
	})
	// The refused create leaves the object as its owner set it.
	if err := checkConfigMapData(t, name, map[string]string{"a": "helm"})(nil); err != nil {
		t.Error(err)
	}
}

func TestAccManifestInvalidTimeoutFailsPlan(t *testing.T) {
	skipUnlessAcc(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			Config:      configMapConfig(acctest.RandomWithPrefix("cm"), `timeout = "5 m"`, `{ a = "1" }`),
			PlanOnly:    true,
			ExpectError: literal("Invalid duration"),
		}},
	})
}

func TestAccManifestClusterScopedNamespaceIsNotIdentity(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("reader")
	config := func(metadata string) string {
		return providerConfig + fmt.Sprintf(`
resource "kube_manifest" "test" {
  cluster = "test"
  manifest = {
    apiVersion = "rbac.authorization.k8s.io/v1"
    kind       = "ClusterRole"
    metadata   = %s
    rules      = [{ apiGroups = [""], resources = ["configmaps"], verbs = ["get"] }]
  }
}
`, metadata)
	}
	clusterRoles := clientset(t).RbacV1().ClusterRoles()
	var uid k8stypes.UID
	sameUID := func(*terraform.State) error {
		cr, err := clusterRoles.Get(t.Context(), name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if uid == "" {
			uid = cr.UID
		}
		if cr.UID != uid {
			return fmt.Errorf("uid: got = %s, want = %s, the object was replaced", cr.UID, uid)
		}
		return nil
	}
	update := resource.ConfigPlanChecks{
		PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("kube_manifest.test", plancheck.ResourceActionUpdate)},
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			// Charts set this. The API server clears it on a cluster-scoped kind.
			Config: config(fmt.Sprintf(`{ name = %q, namespace = "foo" }`, name)),
			Check: resource.ComposeTestCheckFunc(
				sameUID,
				resource.TestCheckResourceAttr("kube_manifest.test", "id", "test/rbac.authorization.k8s.io/v1/ClusterRole//"+name),
			),
		}, {
			Config:           config(fmt.Sprintf(`{ name = %q }`, name)),
			ConfigPlanChecks: update,
			Check:            sameUID,
		}, {
			Config:           config(fmt.Sprintf(`{ name = %q, namespace = "bar" }`, name)),
			ConfigPlanChecks: update,
			Check:            sameUID,
		}},
	})
}

func TestAccManifestImportWithEmptyNamespace(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, name),
		Steps: []resource.TestStep{{
			PreConfig: func() { applyAs(t, "helm", name, map[string]string{"a": "1"}) },
			// The namespace is left empty in the ID, which parseID accepts.
			Config: configMapConfig(name, "", `{ a = "2" }`) + fmt.Sprintf(`
import {
  to = kube_manifest.test
  id = "test/v1/ConfigMap//%s"
}
`, name),
			Check: resource.ComposeTestCheckFunc(
				checkConfigMapData(t, name, map[string]string{"a": "2"}),
				resource.TestCheckResourceAttr("kube_manifest.test", "id", "test/v1/ConfigMap/default/"+name),
			),
		}},
	})
}

func TestAccManifestDefaultNamespace(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	config := func(namespace string) string {
		return providerConfig + fmt.Sprintf(`
resource "kube_manifest" "test" {
  cluster           = "test"
  default_namespace = %q
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = %q }
  }
}
`, namespace, name)
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapIn(t, "kube-system", name, false),
		Steps: []resource.TestStep{{
			Config: config("kube-public"),
			Check: resource.ComposeTestCheckFunc(
				checkConfigMapIn(t, "kube-public", name, true),
				checkConfigMapIn(t, "default", name, false),
				resource.TestCheckResourceAttr("kube_manifest.test", "id", "test/v1/ConfigMap/kube-public/"+name),
			),
		}, {
			// Another default namespace is another object.
			Config: config("kube-system"),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("kube_manifest.test", plancheck.ResourceActionReplace)},
			},
			Check: resource.ComposeTestCheckFunc(
				checkConfigMapIn(t, "kube-public", name, false),
				checkConfigMapIn(t, "kube-system", name, true),
			),
		}},
	})
}

// checkConfigMapIn checks whether the named ConfigMap exists in namespace.
func checkConfigMapIn(t *testing.T, namespace, name string, want bool) resource.TestCheckFunc {
	return func(*terraform.State) error {
		_, err := clientset(t).CoreV1().ConfigMaps(namespace).Get(t.Context(), name, metav1.GetOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if got := err == nil; got != want {
			return fmt.Errorf("configmap %s/%s exists: got = %t, want = %t", namespace, name, got, want)
		}
		return nil
	}
}

func TestAccManifestUnknownNamespace(t *testing.T) {
	skipUnlessAcc(t)
	role, viaMetadata, cm := acctest.RandomWithPrefix("reader"), acctest.RandomWithPrefix("reader"), acctest.RandomWithPrefix("cm")
	config := func(namespace string) string {
		return providerConfig + fmt.Sprintf(`
# Changing input makes output, and so the namespace, unknown until apply.
resource "terraform_data" "ns" {
  input = %[1]q
}

resource "kube_manifest" "role" {
  cluster           = "test"
  default_namespace = terraform_data.ns.output
  manifest = {
    apiVersion = "rbac.authorization.k8s.io/v1"
    kind       = "ClusterRole"
    metadata   = { name = %[2]q }
  }
}

resource "kube_manifest" "via_metadata" {
  cluster = "test"
  manifest = {
    apiVersion = "rbac.authorization.k8s.io/v1"
    kind       = "ClusterRole"
    metadata   = { name = %[3]q, namespace = terraform_data.ns.output }
  }
}

resource "kube_manifest" "cm" {
  cluster           = "test"
  default_namespace = terraform_data.ns.output
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = %[4]q }
  }
}
`, namespace, role, viaMetadata, cm)
	}
	clusterRoles := clientset(t).RbacV1().ClusterRoles()
	uids := map[string]k8stypes.UID{}
	keepUIDs := func(*terraform.State) error {
		for _, name := range []string{role, viaMetadata} {
			cr, err := clusterRoles.Get(t.Context(), name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			if want, ok := uids[name]; ok && cr.UID != want {
				return fmt.Errorf("uid of %s: got = %s, want = %s, the object was replaced", name, cr.UID, want)
			}
			uids[name] = cr.UID
		}
		return nil
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapIn(t, "kube-system", cm, false),
		Steps: []resource.TestStep{{
			Config: config("kube-public"),
			Check:  keepUIDs,
		}, {
			// The namespace means nothing to a cluster-scoped kind, so they stay.
			// The ConfigMap moves to another namespace, so it is replaced.
			Config: config("kube-system"),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("kube_manifest.role", plancheck.ResourceActionUpdate),
					plancheck.ExpectResourceAction("kube_manifest.via_metadata", plancheck.ResourceActionUpdate),
					plancheck.ExpectResourceAction("kube_manifest.cm", plancheck.ResourceActionReplace),
				},
			},
			Check: resource.ComposeTestCheckFunc(
				keepUIDs,
				checkConfigMapIn(t, "kube-public", cm, false),
				checkConfigMapIn(t, "kube-system", cm, true),
			),
		}},
	})
}

func TestAccManifestDryRunSkipsUnknownNamespace(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	configMaps := clientset(t).CoreV1().ConfigMaps("default")
	// An unrelated object with the same name in default, which a dry run
	// against default would try, and fail, to change.
	if _, err := configMaps.Create(t.Context(), &corev1.ConfigMap{
		Name:      name,
		Data:      map[string]string{"a": "unrelated"},
		Immutable: new(true),
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating unrelated configmap: %v", err)
	}
	t.Cleanup(func() {
		_ = configMaps.Delete(context.WithoutCancel(t.Context()), name, metav1.DeleteOptions{})
	})
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapIn(t, "kube-public", name, false),
		Steps: []resource.TestStep{{
			Config: providerConfig + fmt.Sprintf(`
resource "terraform_data" "ns" {
  input = "kube-public"
}

resource "kube_manifest" "test" {
  cluster           = "test"
  default_namespace = terraform_data.ns.output
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = %q }
    data       = { a = "mine" }
  }
}
`, name),
			Check: checkConfigMapIn(t, "kube-public", name, true),
		}},
	})
}

func TestAccManifestMoveToMissingClusterPlansReplace(t *testing.T) {
	skipUnlessAcc(t)
	name := acctest.RandomWithPrefix("cm")
	config := func(cluster, namespace string) string {
		return fmt.Sprintf(`
provider "kube" {
  clusters = {
    test = { type = "gke", project = "unused", location = "unused", name = "test" }
    new  = { type = "gke", project = "unused", location = "unused", name = "new" }
  }
}

resource "kube_manifest" "test" {
  cluster = %q
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = %q, namespace = %q }
  }
}
`, cluster, name, namespace)
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
			"kube": providerserver.NewProtocol6WithError(&kubeProvider{
				connect: func(_ context.Context, spec clusterSpec) (*rest.Config, error) {
					if spec.name == "new" {
						return nil, fmt.Errorf("describing cluster: %w", errClusterNotReady)
					}
					return rest.CopyConfig(testConfig), nil
				},
			}),
		},
		CheckDestroy: checkConfigMapGone(t, name),
		Steps: []resource.TestStep{{
			Config: config("test", "default"),
		}, {
			// The new cluster doesn't exist yet, and the namespace changes too.
			Config:             config("new", "kube-public"),
			PlanOnly:           true,
			ExpectNonEmptyPlan: true,
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PostApplyPostRefresh: []plancheck.PlanCheck{plancheck.ExpectResourceAction("kube_manifest.test", plancheck.ResourceActionReplace)},
			},
		}},
	})
}

func TestAccProviderRefusesUnknownClusterValues(t *testing.T) {
	skipUnlessAcc(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		Steps: []resource.TestStep{{
			// The name comes from a resource the same apply creates.
			Config: fmt.Sprintf(`
resource "terraform_data" "cluster" {
  input = "created-in-this-apply"
}

provider "kube" {
  clusters = {
    test = { type = "gke", project = "unused", location = "unused", name = terraform_data.cluster.output }
  }
}

resource "kube_manifest" "test" {
  cluster = "test"
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = %q, namespace = "default" }
  }
}
`, acctest.RandomWithPrefix("cm")),
			ExpectError: literal("Unknown cluster configuration"),
		}},
	})
}

// uidConfig is a ConfigMap and a resource replaced whenever its uid changes,
// as an IAM binding for a service account's uid would be.
func uidConfig(name, data string) string {
	return configMapConfig(name, "", data) + `
resource "terraform_data" "binding" {
  triggers_replace = kube_manifest.test.uid
}
`
}

// checkUID compares the uid attribute with the live ConfigMap's
// metadata.uid, and records it in uid.
func checkUID(t *testing.T, name string, uid *string) resource.TestCheckFunc {
	return func(s *terraform.State) error {
		cm, err := clientset(t).CoreV1().ConfigMaps("default").Get(t.Context(), name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		*uid = string(cm.UID)
		return resource.TestCheckResourceAttr("kube_manifest.test", "uid", *uid)(s)
	}
}

func TestAccManifestUID(t *testing.T) {
	skipUnlessAcc(t)
	before, after := acctest.RandomWithPrefix("cm"), acctest.RandomWithPrefix("cm")
	var created, recreated, renamed string
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: providerFactories(),
		CheckDestroy:             checkConfigMapGone(t, after),
		Steps: []resource.TestStep{{
			Config: uidConfig(before, `{ a = "1" }`),
			Check:  checkUID(t, before, &created),
		}, {
			// An in-place update keeps the object, so the uid is known in the
			// plan and nothing that depends on it changes.
			Config: uidConfig(before, `{ a = "2" }`),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("kube_manifest.test", plancheck.ResourceActionUpdate),
					plancheck.ExpectResourceAction("terraform_data.binding", plancheck.ResourceActionNoop),
				},
			},
			Check: func(s *terraform.State) error {
				return resource.TestCheckResourceAttrPtr("kube_manifest.test", "uid", &created)(s)
			},
		}, {
			// Recreated out of band: the refresh reads the new uid, which
			// replaces what depends on it.
			PreConfig: func() {
				cms := clientset(t).CoreV1().ConfigMaps("default")
				if err := cms.Delete(t.Context(), before, metav1.DeleteOptions{}); err != nil {
					t.Fatalf("deleting %s: %v", before, err)
				}
				applyAs(t, "terraform-kube", before, map[string]string{"a": "2"})
			},
			Config: uidConfig(before, `{ a = "2" }`),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("kube_manifest.test", plancheck.ResourceActionNoop),
					plancheck.ExpectResourceAction("terraform_data.binding", plancheck.ResourceActionReplace),
				},
			},
			Check: resource.ComposeTestCheckFunc(
				checkUID(t, before, &recreated),
				func(*terraform.State) error {
					if recreated == created {
						return fmt.Errorf("uid %s didn't change when the object was recreated", created)
					}
					return nil
				},
			),
		}, {
			// A replace creates a new object, whose uid is only known after
			// apply.
			Config: uidConfig(after, `{ a = "2" }`),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("kube_manifest.test", plancheck.ResourceActionReplace),
					plancheck.ExpectUnknownValue("kube_manifest.test", tfjsonpath.New("uid")),
					plancheck.ExpectResourceAction("terraform_data.binding", plancheck.ResourceActionReplace),
				},
			},
			Check: checkUID(t, after, &renamed),
		}},
	})
}
