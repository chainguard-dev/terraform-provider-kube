# Each key names a cluster that kube_manifest resources pick with their
# cluster argument. Clusters are looked up through their cloud's API when
# first used, so every value here can be known before the clusters exist.
provider "kube" {
  clusters = {
    us-central1 = {
      type     = "gke"
      project  = "my-project"
      location = "us-central1"
      name     = "my-gke-cluster"
    }
    # Reached as a service account the ambient credentials can mint tokens
    # for, such as a read-only one for plans.
    us-central1-plan = {
      type                        = "gke"
      project                     = "my-project"
      location                    = "us-central1"
      name                        = "my-gke-cluster"
      impersonate_service_account = "k8s-plan@my-project.iam.gserviceaccount.com"
    }
    us-west-2 = {
      type     = "eks"
      location = "us-west-2"
      name     = "my-eks-cluster"
    }
  }
}
