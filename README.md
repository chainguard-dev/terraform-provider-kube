# terraform-provider-kube

A small Terraform provider that applies Kubernetes objects to several clusters from one provider configuration. Its address is `registry.terraform.io/chainguard-dev/kube`.

Terraform can't `for_each` over providers, so a module that deploys to every regional cluster would need one provider alias per cluster. This provider takes a map of clusters instead, and each `kube_manifest` names its cluster in a `cluster` argument, so a module deploys everywhere with an ordinary `for_each`.

The generated reference is in [docs/](./docs/): the [provider](./docs/index.md), the [`kube_manifest` resource](./docs/resources/manifest.md) and the [`manifests` function](./docs/functions/manifests.md).

## Usage

```hcl
terraform {
  required_providers {
    kube = {
      source = "chainguard-dev/kube"
    }
  }
}
```

## Clusters

```hcl
provider "kube" {
  clusters = {
    us-central1 = { type = "gke", project = "my-project", location = "us-central1", name = "my-gke-cluster" }
    us-west-2   = { type = "eks", location = "us-west-2", name = "my-eks-cluster" }
  }
}
```

- `gke` clusters are looked up through the GKE API and authenticated with the ambient Google credentials. They're reached through their IP endpoint unless `dns_endpoint = true`.
- `eks` clusters are looked up with `DescribeCluster` and authenticated with the IAM token `aws eks get-token` issues, from the ambient AWS credentials.

`dns_endpoint = true` connects to a `gke` cluster through its DNS endpoint (`*.gke.goog`), which checks `container.clusters.connect` on the caller's Google identity, so the cluster's public IP endpoint can be closed. The DNS endpoint must allow external traffic (`control_plane_endpoints_config.dns_endpoint_config.allow_external_traffic` on the cluster). If it doesn't, connecting fails and says so. The DNS endpoint serves a publicly trusted Google certificate, which is verified against the system roots rather than the cluster CA.

`impersonate_service_account` reaches a `gke` cluster as that service account instead of the ambient Google identity. The ambient credentials mint its tokens through the IAM Credentials API, so they need `roles/iam.serviceAccountTokenCreator` on it. Its tokens are used both to look the cluster up and to call it, so the cluster's RBAC sees that account. The lookup then sends no quota project, from an ADC file's `quota_project_id` or `GOOGLE_CLOUD_QUOTA_PROJECT`, since that account may not be allowed to bill it. Without impersonation the lookup uses the ambient credentials as before, quota project included. This is for an identity that GKE RBAC can't name, such as a federated workload identity principal: bind the roles to the service account and let that identity impersonate it, as the Google provider's `impersonate_service_account` does.

A cluster is looked up when a resource first uses it, so every value in the map can be known at plan time, even before the cluster exists. `clusters` can be left out, or the provider block dropped, in a configuration that creates no `kube_manifest`, such as one that only carries a module whose kube resources have `count = 0`: Terraform configures the provider for such a module all the same. Create clusters in a separate configuration that is applied first: values only known after apply are refused.

A cluster key must stay in the map until every resource on it is destroyed. If the cluster is gone already, remove its resources with `terraform state rm`.

## How kube_manifest applies objects

- `kube_manifest` never manages a `Secret`, in any group and however the kind is cased. Every operation refuses one before it sends any request: reading an object gets the whole live object, data included, even values a controller such as External Secrets writes after apply, so a configuration that keeps credentials out of its plans can rely on `kube_manifest` never reading one. Manage Secrets another way. A Secret an earlier release left in state fails its refresh; remove it with `terraform state rm`, which leaves the Secret in the cluster.
- Creating an object that already exists fails, rather than taking it over from whoever manages it. Import it, or add a `moved` block when only a `for_each` key changed.
- Every apply is a server-side apply under the field manager `terraform-kube`. Fields the manifest stops setting are removed. Fields other managers own, such as an autoscaler's `spec.replicas`, are left alone and aren't drift.
- With `force_conflicts` (the default), a field another manager set to a different value is taken over. Turn it off to fail instead.
- Plans compare only the fields the manifest sets with the live object, and a field is drift only when applying would change it. When they differ, a server-side dry run tells the two apart, so the server's own spelling of a value, such as `1Gi` for `1024Mi`, isn't drift.
- A change of apiVersion, kind, namespace or name replaces the object, and so does one only known after apply. An empty namespace means `default_namespace`, or `default` when that's unset. Cluster-scoped kinds ignore the namespace, so adding or dropping one doesn't replace them.
- Plans dry-run every object they create or change, so schema errors, admission rejections and, without `force_conflicts`, conflicts fail the plan. The dry run is skipped for objects it can't check yet: those on a cluster that doesn't exist yet, and those whose kind or namespace the same apply creates. It is also skipped, with a warning, for objects the plan's identity may not patch, such as a read-only identity planning a pull request. An admission policy that answers 403 still fails the plan. Such an identity can't dry-run on refresh either, so its plans show the server's own spelling of a value as drift, with a warning. Any other connection error, such as missing credentials, fails the plan.
- A kind that appears mid-apply, from a CRD created earlier in the same apply, is found by refreshing discovery. Order the two with `depends_on`, and set `wait = { ready = true }` on the CRD.
- `wait = { ready = true }` waits after each apply until the object reports ready (kstatus Current), which for a Deployment means its whole rollout. `wait = { available_replicas = N }` waits only until N pods of a Deployment's new revision are available, or as many as it has replicas when that's fewer, and leaves the rest of the rollout running. Counting them reads the Deployment's ReplicaSets, so the provider's identity needs `list` on `replicasets` in the namespace. The wait can scale a Deployment from zero: when the manifest leaves `spec.replicas` out, so something else such as an autoscaler owns them, and the Deployment is at zero replicas, the provider sets them to 1 through the scale subresource, and again whenever they drop back to zero during the wait, so the new revision has a pod to prove it starts. The autoscaler takes over after the apply. That needs `get` and `update` on `deployments/scale`. A manifest that sets `spec.replicas`, even to 0, is never scaled, and its wait counts at most that many pods. An object that kstatus reports failed, such as a failed Job, stops the wait early. A Deployment doesn't: its progress deadline may still be the previous rollout's while the new one starts, so its wait runs until it's done or `timeout`, and a timeout says what it was still waiting for.
- With `wait`, a created object that never gets ready stays in state, tainted, so the next apply replaces it rather than leaving it behind. An update that never gets ready fails that apply only: the next plan reads the object as updated and has nothing to do, so check the rollout itself.
- Destroy deletes in the background and waits until the object is gone. A deletion that times out names the finalizers still holding the object.

## Helm charts

Render a chart with the HashiCorp Helm provider's `helm_template` data source and apply each object:

```hcl
resource "kube_manifest" "tetragon" {
  for_each = provider::kube::manifests(data.helm_template.tetragon.manifest)

  cluster           = "us-central1"
  default_namespace = data.helm_template.tetragon.namespace
  manifest          = each.value
}
```

Helm puts the release namespace on the request at install time, so rendered documents carry `metadata.namespace` only where the chart templates it. `default_namespace` fills that in for namespaced kinds, as `kubectl --namespace` does, and cluster-scoped kinds ignore it.

`provider::kube::manifests` keys each object `kind/namespace/name`, with an empty namespace when a document sets none. A chart that renders a Secret fails the plan, since `kube_manifest` refuses Secrets; turn the Secret off in the chart's values or manage it another way. Charts that rely on `lookup` or hooks need more than this.

## Importing objects

`terraform import` and `import` blocks take the form of the `id` attribute, `cluster/apiVersion/kind/namespace/name`, with an empty namespace for cluster-scoped objects. The first plan after an import shows the manifest's fields as an update, because applying adds them to `terraform-kube`.

A field the manifest sets to the value it already has is then shared with the manager that set it, such as `helm`, rather than taken over. If the manifest later drops that field, the field stays for as long as the other manager still claims it.

An import ID that names a `Secret` is refused before any request, whatever the receiving manifest declares, as every other operation on a Secret is.

## Development

```bash
go build ./... && go vet ./... && go test -race ./... && golangci-lint run ./...
```

The acceptance tests apply real configurations with the terraform CLI against a kube-apiserver and etcd that envtest starts from the binaries on `PATH`. They run only with `TF_ACC=1`:

```bash
apk add kube-apiserver-1.37-default etcd-3.6   # from Wolfi
TF_ACC=1 go test ./...
```

Run `go generate ./...` after changing a schema, a description or an example under `testdata/examples/`, and commit the regenerated `docs/`.

To try a local build against a real configuration, build into a directory a `dev_overrides` entry for `chainguard-dev/kube` points at, and run `terraform plan` with that CLI configuration:

```bash
go build -o "$HOME/bin/kube-provider/terraform-provider-kube" .
```
