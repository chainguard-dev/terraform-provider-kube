# cluster/apiVersion/kind/namespace/name, the form of the id attribute.
import {
  to = kube_manifest.web
  id = "us-central1/apps/v1/Deployment/apps/web"
}

# Cluster-scoped objects leave the namespace empty.
import {
  to = kube_manifest.reader
  id = "us-central1/rbac.authorization.k8s.io/v1/ClusterRole//reader"
}
