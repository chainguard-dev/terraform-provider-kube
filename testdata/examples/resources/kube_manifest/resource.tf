# The same object on every cluster, with an ordinary for_each.
resource "kube_manifest" "config" {
  for_each = toset(["us-central1", "us-west-2"])

  cluster = each.key
  manifest = {
    apiVersion = "v1"
    kind       = "ConfigMap"
    metadata   = { name = "settings", namespace = "apps" }
    data       = { region = each.key }
  }
}

# Wait for one pod of a Deployment's new revision to be available after each
# apply, and leave the rest of the rollout running. wait = { ready = true }
# waits for the whole rollout instead.
resource "kube_manifest" "web" {
  cluster = "us-central1"
  wait    = { available_replicas = 1 }
  timeout = "5m"
  manifest = {
    apiVersion = "apps/v1"
    kind       = "Deployment"
    metadata   = { name = "web", namespace = "apps" }
    spec = {
      replicas = 2
      selector = { matchLabels = { app = "web" } }
      template = {
        metadata = { labels = { app = "web" } }
        spec     = { containers = [{ name = "web", image = "cgr.dev/chainguard/nginx" }] }
      }
    }
  }
}
