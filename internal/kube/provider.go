/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/function"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var _ provider.ProviderWithFunctions = (*kubeProvider)(nil)

// New returns the provider factory providerserver.Serve expects.
func New() provider.Provider {
	return &kubeProvider{connect: connectCluster}
}

type kubeProvider struct {
	connect connectFunc
}

type providerModel struct {
	Clusters map[string]clusterModel `tfsdk:"clusters"`
}

type clusterModel struct {
	Type        types.String `tfsdk:"type"`
	Project     types.String `tfsdk:"project"`
	Location    types.String `tfsdk:"location"`
	Name        types.String `tfsdk:"name"`
	DNSEndpoint types.Bool   `tfsdk:"dns_endpoint"`
	// Impersonate is the service account a gke cluster is reached as.
	Impersonate types.String `tfsdk:"impersonate_service_account"`
}

func (p *kubeProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "kube"
}

func (p *kubeProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Applies Kubernetes manifests to the clusters named here; each resource picks one with its cluster argument.",
		Attributes: map[string]schema.Attribute{
			"clusters": schema.MapNestedAttribute{
				Description: "Clusters by the key resources name in their cluster argument. Optional, so a configuration that " +
					"only carries modules whose kube_manifest resources it doesn't create, such as one with count = 0, needs no " +
					"provider block.",
				Optional: true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"type": schema.StringAttribute{
							Description: `Cluster type: "gke" or "eks".`,
							Required:    true,
						},
						"project":  schema.StringAttribute{Description: "GCP project of a gke cluster. Not set for eks.", Optional: true},
						"location": schema.StringAttribute{Description: "Region or zone of a gke cluster, or AWS region of an eks cluster.", Required: true},
						"name":     schema.StringAttribute{Description: "Cluster name.", Required: true},
						"dns_endpoint": schema.BoolAttribute{
							Description: "Connect to a gke cluster through its DNS endpoint, which checks the caller's container.clusters.connect permission, " +
								"rather than its IP endpoint. The DNS endpoint must allow external traffic. Not set for eks.",
							Optional: true,
						},
						"impersonate_service_account": schema.StringAttribute{
							Description: "Email of a service account to reach a gke cluster as. The ambient Google credentials mint its " +
								"tokens, so they need roles/iam.serviceAccountTokenCreator on it, and its tokens both describe the cluster " +
								"and authenticate to it, so the cluster's RBAC sees that account. Unset, the ambient credentials are used " +
								"directly. Not set for eks.",
							Optional: true,
						},
					},
				},
			},
		},
	}
}

func (p *kubeProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var cfg providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}

	specs := make(map[string]clusterSpec, len(cfg.Clusters))
	for key, c := range cfg.Clusters {
		if c.Type.IsUnknown() || c.Project.IsUnknown() || c.Location.IsUnknown() || c.Name.IsUnknown() || c.DNSEndpoint.IsUnknown() || c.Impersonate.IsUnknown() {
			resp.Diagnostics.AddError("Unknown cluster configuration",
				"Cluster "+key+" has a value that is only known after apply. Create clusters in a separate configuration that is applied first.")
			continue
		}
		spec, err := clusterSpecFor(c)
		if err != nil {
			resp.Diagnostics.AddError("Invalid cluster configuration", "Cluster "+key+": "+err.Error())
			continue
		}
		specs[key] = spec
	}
	if resp.Diagnostics.HasError() {
		return
	}

	set := newClusterSet(specs, p.connect)
	resp.ResourceData = set
	resp.DataSourceData = set
}

func (p *kubeProvider) Resources(context.Context) []func() resource.Resource {
	return []func() resource.Resource{newManifestResource}
}

func (p *kubeProvider) DataSources(context.Context) []func() datasource.DataSource {
	return nil
}

func (p *kubeProvider) Functions(context.Context) []func() function.Function {
	return []func() function.Function{newManifestsFunction}
}

// clusterSpecFor checks that c sets the fields its type needs.
func clusterSpecFor(c clusterModel) (clusterSpec, error) {
	spec := clusterSpec{
		typ:         c.Type.ValueString(),
		project:     c.Project.ValueString(),
		location:    c.Location.ValueString(),
		name:        c.Name.ValueString(),
		dnsEndpoint: c.DNSEndpoint.ValueBool(),
		impersonate: c.Impersonate.ValueString(),
	}
	switch spec.typ {
	case "gke":
		if spec.project == "" {
			return clusterSpec{}, errors.New(`type "gke" needs a project`)
		}
		// An empty account would quietly fall back to the ambient credentials.
		if !c.Impersonate.IsNull() && spec.impersonate == "" {
			return clusterSpec{}, errors.New(`impersonate_service_account is empty, set it to null to use the ambient credentials`)
		}
	case "eks":
		if !c.Project.IsNull() {
			return clusterSpec{}, errors.New(`type "eks" takes no project, its account comes from the AWS credentials`)
		}
		if !c.DNSEndpoint.IsNull() {
			return clusterSpec{}, errors.New(`type "eks" takes no dns_endpoint, it's a gke setting`)
		}
		if !c.Impersonate.IsNull() {
			return clusterSpec{}, errors.New(`type "eks" takes no impersonate_service_account, it's a gke setting`)
		}
	default:
		return clusterSpec{}, fmt.Errorf(`unsupported type %q, want "gke" or "eks"`, spec.typ)
	}
	return spec, nil
}
