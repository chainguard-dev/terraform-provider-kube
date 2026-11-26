data "helm_template" "tetragon" {
  name       = "tetragon"
  namespace  = "kube-system"
  repository = "https://helm.cilium.io"
  chart      = "tetragon"
  version    = "1.4.1"
}

# One kube_manifest per rendered object, keyed kind/namespace/name.
resource "kube_manifest" "tetragon" {
  for_each = provider::kube::manifests(data.helm_template.tetragon.manifest)

  cluster = "us-central1"
  # Rendered documents carry a namespace only where the chart templates one.
  default_namespace = data.helm_template.tetragon.namespace
  manifest          = each.value
}
