/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sschema "k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

const (
	fieldManager   = "terraform-kube"
	defaultTimeout = "10m"
)

var (
	_ resource.Resource                   = (*manifestResource)(nil)
	_ resource.ResourceWithConfigure      = (*manifestResource)(nil)
	_ resource.ResourceWithModifyPlan     = (*manifestResource)(nil)
	_ resource.ResourceWithImportState    = (*manifestResource)(nil)
	_ resource.ResourceWithValidateConfig = (*manifestResource)(nil)
)

func newManifestResource() resource.Resource {
	return &manifestResource{}
}

type manifestResource struct {
	clusters *clusterSet
}

type manifestModel struct {
	ID               types.String  `tfsdk:"id"`
	UID              types.String  `tfsdk:"uid"`
	Cluster          types.String  `tfsdk:"cluster"`
	Manifest         types.Dynamic `tfsdk:"manifest"`
	Wait             types.Object  `tfsdk:"wait"`
	ForceConflicts   types.Bool    `tfsdk:"force_conflicts"`
	Timeout          types.String  `tfsdk:"timeout"`
	DefaultNamespace types.String  `tfsdk:"default_namespace"`
}

// waitModel is the wait attribute, which ValidateConfig holds to exactly one
// set field.
type waitModel struct {
	Ready             types.Bool  `tfsdk:"ready"`
	AvailableReplicas types.Int64 `tfsdk:"available_replicas"`
}

var waitAttrTypes = map[string]attr.Type{
	"ready":              types.BoolType,
	"available_replicas": types.Int64Type,
}

func (r *manifestResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_manifest"
}

func (r *manifestResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "One Kubernetes object, written with server-side apply to the named cluster.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description:   "cluster/apiVersion/kind/namespace/name of the object.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"uid": schema.StringAttribute{
				Description:   "metadata.uid of the live object. It changes only when the object is created again, here or out of band, so it ties a reference to this one incarnation, such as an IAM binding for a Kubernetes service account.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"cluster": schema.StringAttribute{
				Description:   "Key of the provider's clusters map to apply the object to.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"manifest": schema.DynamicAttribute{
				Description: "The object, as an HCL object. Null attributes are left out.",
				Required:    true,
			},
			"wait": schema.SingleNestedAttribute{
				Description: "What to wait for after each apply, up to timeout. Set exactly one of its attributes. Without it, the apply doesn't wait.",
				Optional:    true,
				Attributes: map[string]schema.Attribute{
					"ready": schema.BoolAttribute{
						Description: "Wait until the object reports ready (kstatus Current), which for a Deployment means its whole rollout: every pod of the new revision available and the old ones gone. Must be true when set.",
						Optional:    true,
					},
					"available_replicas": schema.Int64Attribute{
						Description: "Deployments only: wait until this many pods of the new revision are available, or as many as the Deployment has replicas when that is fewer. The rollout carries on after the apply. When the manifest leaves spec.replicas out, so something else such as an autoscaler owns them, the wait scales a Deployment at zero replicas to 1 through the scale subresource, again whenever it drops back to zero during the wait, so the new revision has a pod to prove it starts. Whatever owns the replicas takes over after the apply. A manifest that sets spec.replicas, even to 0, is never scaled. Needs list permission on the namespace's ReplicaSets, and get and update on the Deployment's scale subresource when the manifest leaves spec.replicas out.",
						Optional:    true,
					},
				},
			},
			"force_conflicts": schema.BoolAttribute{
				Description: "Take over fields another field manager owns with a different value. When false, such a conflict fails the plan and the apply instead. Defaults to true.",
				Optional:    true,
				Computed:    true,
				Default:     booldefault.StaticBool(true),
			},
			"default_namespace": schema.StringAttribute{
				Description: "Namespace for a namespaced object whose manifest sets none, as kubectl's --namespace does, such as a Helm release's namespace for charts that don't template it. Ignored for cluster-scoped objects. When unset, such objects go to \"default\".",
				Optional:    true,
			},
			"timeout": schema.StringAttribute{
				Description: "How long to wait for readiness and for deletion to finish, as a Go duration. Defaults to \"10m\".",
				Optional:    true,
				Computed:    true,
				Default:     stringdefault.StaticString(defaultTimeout),
				Validators:  []validator.String{durationValidator{}},
			},
		},
	}
}

func (r *manifestResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	set, ok := req.ProviderData.(*clusterSet)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data", fmt.Sprintf("got %T", req.ProviderData))
		return
	}
	r.clusters = set
}

// ValidateConfig refuses a Secret (see isSecret) and checks the wait
// attribute: exactly one kind of wait, and a partial rollout wait only on a
// Deployment.
func (r *manifestResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var config manifestModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if isSecret(config.Manifest) {
		resp.Diagnostics.AddAttributeError(path.Root("manifest"), secretRefusedSummary, secretRefusedDetail)
		return
	}
	if config.Wait.IsNull() || config.Wait.IsUnknown() {
		return
	}
	var w waitModel
	resp.Diagnostics.Append(config.Wait.As(ctx, &w, basetypes.ObjectAsOptions{})...)
	if resp.Diagnostics.HasError() || w.Ready.IsUnknown() || w.AvailableReplicas.IsUnknown() {
		return
	}
	waitPath := path.Root("wait")
	switch {
	case w.Ready.IsNull() == w.AvailableReplicas.IsNull():
		resp.Diagnostics.AddAttributeError(waitPath, "Invalid wait", "Set exactly one of ready and available_replicas.")
	case !w.Ready.IsNull() && !w.Ready.ValueBool():
		resp.Diagnostics.AddAttributeError(waitPath.AtName("ready"), "Invalid wait", "ready must be true. Remove wait to not wait.")
	case !w.AvailableReplicas.IsNull() && w.AvailableReplicas.ValueInt64() < 1:
		resp.Diagnostics.AddAttributeError(waitPath.AtName("available_replicas"), "Invalid wait", "available_replicas must be at least 1.")
	case !w.AvailableReplicas.IsNull():
		// Only the kind has to be known: an image built in the same apply must
		// not put the check off until then.
		apiVersion, versionKnown := stringAt(config.Manifest, "apiVersion")
		kind, kindKnown := stringAt(config.Manifest, "kind")
		// A manifest without an apiVersion or kind fails its own checks.
		if !versionKnown || !kindKnown || apiVersion == "" || kind == "" {
			return
		}
		if gv, _ := k8sschema.ParseGroupVersion(apiVersion); gv.Group != "apps" || kind != "Deployment" {
			resp.Diagnostics.AddAttributeError(waitPath.AtName("available_replicas"), "Invalid wait",
				fmt.Sprintf("available_replicas only applies to apps Deployments, and this manifest is a %s %s. Use ready = true instead.", apiVersion, kind))
		}
	}
}

// ModifyPlan replaces the object when its identity changes: server-side apply
// would otherwise create the new object and leave the old one behind. It then
// dry-runs any object the plan creates or changes, so the API server's
// validation and admission show up in the plan instead of at apply.
func (r *manifestResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var plan manifestModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if isSecret(plan.Manifest) {
		resp.Diagnostics.AddAttributeError(path.Root("manifest"), secretRefusedSummary, secretRefusedDetail)
		return
	}

	if !req.State.Raw.IsNull() {
		var state manifestModel
		resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
		if resp.Diagnostics.HasError() {
			return
		}
		if state.Manifest.Equal(plan.Manifest) && state.DefaultNamespace.Equal(plan.DefaultNamespace) {
			return
		}
		// A move to another cluster is a replace already, through cluster's
		// own plan modifier, and that cluster may not exist yet.
		if plan.Cluster.Equal(state.Cluster) {
			// Compared before anything else in the manifest has to be known: a
			// data value created in the same apply must not hide a rename. An
			// identity only known after apply may change, so it replaces too.
			planned, plannedKnown := identityOf(&plan)
			current, currentKnown := identityOf(&state)
			same := plannedKnown && currentKnown
			if same {
				var err error
				if same, err = r.sameObject(ctx, plan.Cluster.ValueString(), planned, current); err != nil {
					resp.Diagnostics.AddAttributeError(path.Root("manifest"), "Resolving object identity", err.Error())
					return
				}
			}
			if !same {
				// Terraform replaces only for paths whose value changed, and
				// either attribute can move the object.
				resp.RequiresReplace = append(resp.RequiresReplace, path.Root("manifest"), path.Root("default_namespace"))
			}
		}
	}

	planned, err := toObject(plan.Manifest)
	if errors.Is(err, errUnknown) {
		return
	}
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("manifest"), "Invalid manifest", err.Error())
		return
	}

	// An unknown value would otherwise dry-run with its zero value: another
	// namespace's object, or no forcing.
	if id, _ := identityOf(&plan); plan.Cluster.IsUnknown() || plan.ForceConflicts.IsUnknown() || id.namespaceUnknown {
		return
	}
	err = r.dryRun(ctx, &plan, planned, req.State.Raw.IsNull())
	if denied, ok := errors.AsType[*patchDeniedError](err); ok {
		resp.Diagnostics.AddAttributeWarning(path.Root("manifest"), "Manifest not checked with the API server", denied.Error())
		return
	}
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("manifest"), "Dry run rejected the manifest", err.Error())
	}
}

// patchDeniedError reports a dry run the plan's identity isn't allowed to
// make, such as a read-only identity planning a change. The plan goes ahead
// without the check, which the apply's identity makes when it applies.
type patchDeniedError struct {
	object string
}

func (e *patchDeniedError) Error() string {
	return fmt.Sprintf("The plan's identity may not apply %s, so the plan didn't dry-run the change. The apply still checks it.", e.object)
}

// dryRun applies obj with a server-side dry run. Objects it can't check yet
// are skipped: those on a cluster that doesn't exist yet, as on the first
// apply of a new environment, and those whose kind or namespace the same
// apply creates first. One the identity may not patch returns a
// *patchDeniedError. Any other connection error, such as missing
// credentials, fails the plan as the apply would.
func (r *manifestResource) dryRun(ctx context.Context, plan *manifestModel, obj map[string]any, creating bool) error {
	if r.clusters == nil {
		return nil
	}
	if _, err := r.clusters.client(ctx, plan.Cluster.ValueString()); errors.Is(err, errClusterNotReady) {
		tflog.Debug(ctx, "Skipping dry run: cluster doesn't exist yet", map[string]any{"error": err.Error()})
		return nil
	} else if err != nil {
		return err
	}
	ri, u, err := r.resourceFor(ctx, plan, obj)
	if meta.IsNoMatchError(err) {
		tflog.Debug(ctx, "Skipping dry run: kind not served yet", map[string]any{"error": err.Error()})
		return nil
	}
	if err != nil {
		return err
	}
	_, err = serverSideApply(ctx, ri, u, plan.ForceConflicts.ValueBool(), true)
	if apierrors.IsNotFound(err) {
		// Server-side apply creates missing objects, so this is the namespace.
		tflog.Debug(ctx, "Skipping dry run: namespace not created yet", map[string]any{"error": err.Error()})
		return nil
	}
	if apierrors.IsForbidden(err) {
		// Admission can answer 403 too, and that is a rejection the plan
		// must report. Only a missing permission skips the check: patch,
		// which a server-side apply always needs, and create for an object
		// it creates.
		verbs := []string{"patch"}
		if creating {
			verbs = append(verbs, "create")
		}
		allowed, aerr := r.mayApply(ctx, plan.Cluster.ValueString(), u, verbs)
		if aerr != nil {
			return fmt.Errorf("server-side apply of %s: %w (checking access: %w)", identity(u), err, aerr)
		}
		if !allowed {
			tflog.Debug(ctx, "Skipping dry run: no permission to patch", map[string]any{"error": err.Error()})
			return &patchDeniedError{object: identity(u)}
		}
	}
	if err != nil {
		return fmt.Errorf("server-side apply of %s: %w", identity(u), err)
	}
	return nil
}

// mayApply asks the API server whether the provider's identity may apply u
// with each of verbs.
func (r *manifestResource) mayApply(ctx context.Context, cluster string, u *unstructured.Unstructured, verbs []string) (bool, error) {
	c, mapping, err := r.mapping(ctx, cluster, u.GroupVersionKind())
	if err != nil {
		return false, err
	}
	reviews := c.dynamic.Resource(k8sschema.GroupVersionResource{Group: "authorization.k8s.io", Version: "v1", Resource: "selfsubjectaccessreviews"})
	for _, verb := range verbs {
		review := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "authorization.k8s.io/v1",
			"kind":       "SelfSubjectAccessReview",
			"spec": map[string]any{
				"resourceAttributes": map[string]any{
					"verb":      verb,
					"group":     mapping.Resource.Group,
					"version":   mapping.Resource.Version,
					"resource":  mapping.Resource.Resource,
					"namespace": u.GetNamespace(),
					"name":      u.GetName(),
				},
			},
		}}
		got, err := reviews.Create(ctx, review, metav1.CreateOptions{})
		if err != nil {
			return false, err
		}
		allowed, _, err := unstructured.NestedBool(got.Object, "status", "allowed")
		if err != nil || !allowed {
			return false, err
		}
	}
	return true, nil
}

func (r *manifestResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan manifestModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// A kind only known at apply reaches here unchecked by ModifyPlan.
	if isSecret(plan.Manifest) {
		resp.Diagnostics.AddError(secretRefusedSummary, secretRefusedDetail)
		return
	}
	if err := r.mustNotExist(ctx, &plan); err != nil {
		resp.Diagnostics.AddError("Creating object", err.Error())
		return
	}
	if err := r.apply(ctx, &plan); err != nil {
		resp.Diagnostics.AddError("Applying manifest", err.Error())
		return
	}
	// The object exists from here on: state is saved before the wait, so an
	// object that never gets ready stays tracked, tainted, and is replaced or
	// destroyed by a later run instead of left behind.
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	if err := r.waitAfterApply(ctx, &plan); err != nil {
		resp.Diagnostics.AddError("Waiting after apply", err.Error())
	}
}

func (r *manifestResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state manifestModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if isSecret(plan.Manifest) || isSecret(state.Manifest) {
		resp.Diagnostics.AddError(secretRefusedSummary, secretRefusedDetail)
		return
	}
	// ModifyPlan replaces on any identity change, so this only guards against
	// applying a different object in place and leaving the old one behind.
	planned, _ := identityOf(&plan)
	current, _ := identityOf(&state)
	same, err := r.sameObject(ctx, plan.Cluster.ValueString(), planned, current)
	if err != nil {
		resp.Diagnostics.AddError("Resolving object identity", err.Error())
		return
	}
	if !same {
		resp.Diagnostics.AddError("Identity changed in place",
			fmt.Sprintf("The object changed from %s to %s without being replaced. Run terraform apply again to replace it.", current, planned))
		return
	}
	if err := r.apply(ctx, &plan); err != nil {
		resp.Diagnostics.AddError("Applying manifest", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	if err := r.waitAfterApply(ctx, &plan); err != nil {
		resp.Diagnostics.AddError("Waiting after apply", err.Error())
	}
}

func (r *manifestResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state manifestModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// State an earlier release wrote may hold a Secret. Its refresh would GET
	// the data, so it fails until the Secret leaves state.
	if isSecret(state.Manifest) {
		resp.Diagnostics.AddError(secretRefusedSummary, secretRefusedDetail)
		return
	}

	obj, err := toObject(state.Manifest)
	if err != nil {
		resp.Diagnostics.AddError("Reading stored manifest", err.Error())
		return
	}
	ri, u, err := r.resourceFor(ctx, &state, obj)
	if err != nil {
		resp.Diagnostics.AddError("Resolving object", err.Error())
		return
	}
	live, err := ri.Get(ctx, u.GetName(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError("Reading object", err.Error())
		return
	}

	projected, err := project(ctx, state.Manifest, live.Object, nil)
	if err != nil {
		resp.Diagnostics.AddError("Comparing live object", err.Error())
		return
	}
	// A difference may only be the server's spelling of the manifest's
	// values, such as "1Gi" for "1024Mi". Compare with what applying would
	// produce, which only the server knows. A failed dry run leaves the
	// difference reported as drift.
	if !projected.Equal(state.Manifest) {
		applied, err := serverSideApply(ctx, ri, u, true, true)
		if apierrors.IsForbidden(err) {
			resp.Diagnostics.AddWarning("Drift not checked with the API server",
				fmt.Sprintf("Reading %s found values that differ from the manifest, and the identity may not dry-run it to tell the server's own spelling of a value, such as 1Gi for 1024Mi, from a real change. The plan shows both as drift.", identity(u)))
		} else if err != nil {
			tflog.Debug(ctx, "Reporting drift without a dry run", map[string]any{"error": err.Error()})
		} else {
			var appliedObj any = applied.Object
			if projected, err = project(ctx, state.Manifest, live.Object, &appliedObj); err != nil {
				resp.Diagnostics.AddError("Comparing live object", err.Error())
				return
			}
		}
	}
	manifest, ok := projected.(types.Dynamic)
	if !ok {
		resp.Diagnostics.AddError("Comparing live object", fmt.Sprintf("projected manifest is a %T, want a dynamic value", projected))
		return
	}
	state.Manifest = manifest
	// The ID names the object as resolved on the cluster, so an import ID
	// that left the namespace to its default matches what apply reports.
	state.ID = types.StringValue(state.Cluster.ValueString() + "/" + identity(u))
	state.UID = types.StringValue(string(live.GetUID()))
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *manifestResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state manifestModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// Waiting for the deletion GETs the object until it is gone.
	if isSecret(state.Manifest) {
		resp.Diagnostics.AddError(secretRefusedSummary, secretRefusedDetail)
		return
	}
	timeout, err := time.ParseDuration(state.Timeout.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Invalid timeout", err.Error())
		return
	}

	obj, err := toObject(state.Manifest)
	if err != nil {
		resp.Diagnostics.AddError("Reading stored manifest", err.Error())
		return
	}
	ri, u, err := r.resourceFor(ctx, &state, obj)
	if err != nil {
		resp.Diagnostics.AddError("Resolving object", err.Error())
		return
	}
	policy := metav1.DeletePropagationBackground
	if err := ri.Delete(ctx, u.GetName(), metav1.DeleteOptions{PropagationPolicy: &policy}); err != nil && !apierrors.IsNotFound(err) {
		resp.Diagnostics.AddError("Deleting object", err.Error())
		return
	}
	if err := waitGone(ctx, ri, u.GetName(), timeout); err != nil {
		resp.Diagnostics.AddError("Waiting for deletion", err.Error())
	}
}

// ImportState takes an ID in the form of the id attribute and stores the
// object's identity. Read then checks the object exists, and the next plan
// shows the manifest's fields as an update, because applying adds them to the
// resource's field manager.
//
// It refuses a Secret before any request, as every other operation does (see
// isSecret). The import ID, unlike the manifest, may be computed where no
// review sees it.
func (r *manifestResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	cluster, obj, err := parseID(req.ID)
	if err != nil {
		resp.Diagnostics.AddError("Invalid import ID", err.Error())
		return
	}
	if kind, _ := obj["kind"].(string); strings.EqualFold(kind, "Secret") {
		resp.Diagnostics.AddError(secretRefusedSummary, fmt.Sprintf("%q names a Secret. %s", req.ID, secretRefusedDetail))
		return
	}
	manifest, err := fromAny(obj)
	if err != nil {
		resp.Diagnostics.AddError("Invalid import ID", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &manifestModel{
		ID:               types.StringValue(req.ID),
		UID:              types.StringNull(),
		Cluster:          types.StringValue(cluster),
		Manifest:         types.DynamicValue(manifest),
		Wait:             types.ObjectNull(waitAttrTypes),
		ForceConflicts:   types.BoolValue(true),
		Timeout:          types.StringValue(defaultTimeout),
		DefaultNamespace: types.StringNull(),
	})...)
}

// parseID splits cluster/apiVersion/kind/namespace/name, where apiVersion may
// hold a group, into the cluster and the object's identity.
func parseID(id string) (string, map[string]any, error) {
	parts := strings.Split(id, "/")
	n := len(parts)
	if n != 5 && n != 6 {
		return "", nil, fmt.Errorf("got %q, want cluster/apiVersion/kind/namespace/name with an empty namespace for cluster-scoped objects", id)
	}
	cluster, apiVersion := parts[0], strings.Join(parts[1:n-3], "/")
	kind, namespace, name := parts[n-3], parts[n-2], parts[n-1]
	if cluster == "" || parts[1] == "" || parts[n-4] == "" || kind == "" || name == "" {
		return "", nil, fmt.Errorf("got %q, want cluster/apiVersion/kind/namespace/name with only the namespace empty", id)
	}
	metadata := map[string]any{"name": name}
	if namespace != "" {
		metadata["namespace"] = namespace
	}
	return cluster, map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": metadata}, nil
}

// apply writes the planned object with server-side apply and fills in the
// computed ID and UID.
func (r *manifestResource) apply(ctx context.Context, plan *manifestModel) error {
	if _, err := time.ParseDuration(plan.Timeout.ValueString()); err != nil {
		return fmt.Errorf("invalid timeout: %w", err)
	}
	obj, err := toObject(plan.Manifest)
	if err != nil {
		return err
	}
	ri, u, err := r.resourceFor(ctx, plan, obj)
	if err != nil {
		return err
	}
	applied, err := serverSideApply(ctx, ri, u, plan.ForceConflicts.ValueBool(), false)
	if err != nil {
		return fmt.Errorf("server-side apply of %s: %w", identity(u), err)
	}
	plan.ID = types.StringValue(plan.Cluster.ValueString() + "/" + identity(u))
	plan.UID = types.StringValue(string(applied.GetUID()))
	return nil
}

// waitAfterApply waits for what the plan's wait attribute asks for, if anything.
func (r *manifestResource) waitAfterApply(ctx context.Context, plan *manifestModel) error {
	if plan.Wait.IsNull() {
		return nil
	}
	var w waitModel
	if diags := plan.Wait.As(ctx, &w, basetypes.ObjectAsOptions{}); diags.HasError() {
		return fmt.Errorf("reading wait: %v", diags)
	}
	timeout, err := time.ParseDuration(plan.Timeout.ValueString())
	if err != nil {
		return fmt.Errorf("invalid timeout: %w", err)
	}
	obj, err := toObject(plan.Manifest)
	if err != nil {
		return err
	}
	ri, u, err := r.resourceFor(ctx, plan, obj)
	if err != nil {
		return err
	}
	if w.AvailableReplicas.IsNull() {
		err = waitReady(ctx, ri, u.GetName(), timeout)
	} else {
		var c *clusterClient
		if c, err = r.clusters.client(ctx, plan.Cluster.ValueString()); err != nil {
			return err
		}
		replicaSets := c.dynamic.Resource(replicaSetsResource).Namespace(u.GetNamespace())
		// Replicas the manifest sets are the caller's to keep, even at 0.
		scaleFromZero := !setAt(plan.Manifest, "spec", "replicas")
		err = waitAvailable(ctx, ri, replicaSets, u.GetName(), w.AvailableReplicas.ValueInt64(), scaleFromZero, timeout)
	}
	if err != nil {
		return fmt.Errorf("waiting for %s: %w", identity(u), err)
	}
	return nil
}

// serverSideApply applies u under fieldManager and returns the object as
// the server left it, or would leave it on a dry run. With force, it takes
// over fields other managers own with a different value.
func serverSideApply(ctx context.Context, ri dynamic.ResourceInterface, u *unstructured.Unstructured, force, dryRun bool) (*unstructured.Unstructured, error) {
	body, err := json.Marshal(u.Object)
	if err != nil {
		return nil, err
	}
	opts := metav1.PatchOptions{FieldManager: fieldManager, Force: new(force)}
	if dryRun {
		opts.DryRun = []string{metav1.DryRunAll}
	}
	return ri.Patch(ctx, u.GetName(), k8stypes.ApplyPatchType, body, opts)
}

// mustNotExist refuses to create an object that is already there: applying
// would quietly take it over from whoever manages it, and destroying this
// resource would then delete it from under them.
func (r *manifestResource) mustNotExist(ctx context.Context, plan *manifestModel) error {
	obj, err := toObject(plan.Manifest)
	if err != nil {
		return err
	}
	ri, u, err := r.resourceFor(ctx, plan, obj)
	if err != nil {
		return err
	}
	_, err = ri.Get(ctx, u.GetName(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("checking whether %s exists: %w", identity(u), err)
	}
	return fmt.Errorf("%s already exists. Import it to manage it, or, if a for_each key changed, "+
		"add a moved block so the object isn't destroyed and created again", identity(u))
}

// resourceFor resolves obj's kind to a client for its resource on m's
// cluster. A namespaced object without a namespace gets m's default
// namespace, and a cluster-scoped one loses any namespace it sets, which the
// API server would ignore.
func (r *manifestResource) resourceFor(ctx context.Context, m *manifestModel, obj map[string]any) (dynamic.ResourceInterface, *unstructured.Unstructured, error) {
	u := &unstructured.Unstructured{Object: obj}
	if u.GetName() == "" {
		return nil, nil, errors.New("manifest has no metadata.name")
	}
	c, mapping, err := r.mapping(ctx, m.Cluster.ValueString(), u.GroupVersionKind())
	if err != nil {
		return nil, nil, err
	}
	if mapping.Scope.Name() != meta.RESTScopeNameNamespace {
		u.SetNamespace("")
		return c.dynamic.Resource(mapping.Resource), u, nil
	}
	if u.GetNamespace() == "" {
		u.SetNamespace(cmp.Or(m.DefaultNamespace.ValueString(), "default"))
	}
	return c.dynamic.Resource(mapping.Resource).Namespace(u.GetNamespace()), u, nil
}

// mapping resolves gvk to its resource on cluster.
func (r *manifestResource) mapping(ctx context.Context, cluster string, gvk k8sschema.GroupVersionKind) (*clusterClient, *meta.RESTMapping, error) {
	if r.clusters == nil {
		return nil, nil, errors.New("provider is not configured")
	}
	c, err := r.clusters.client(ctx, cluster)
	if err != nil {
		return nil, nil, err
	}
	mapping, err := c.mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if meta.IsNoMatchError(err) {
		// The kind may be a CRD created after discovery was cached.
		c.mapper.Reset()
		mapping, err = c.mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("resolving %s: %w", gvk, err)
	}
	return c, mapping, nil
}

// sameObject reports whether a and b name the same object. The API server
// ignores the namespace of a cluster-scoped object, so when only the
// namespace differs or isn't known yet, the kind's scope on the cluster
// decides.
func (r *manifestResource) sameObject(ctx context.Context, cluster string, a, b objectIdentity) (bool, error) {
	if a == b && !a.namespaceUnknown {
		return true, nil
	}
	a.namespace, b.namespace = "", ""
	a.namespaceUnknown, b.namespaceUnknown = false, false
	if a != b {
		return false, nil
	}
	_, mapping, err := r.mapping(ctx, cluster, k8sschema.FromAPIVersionAndKind(a.apiVersion, a.kind))
	if err != nil {
		return false, err
	}
	return mapping.Scope.Name() != meta.RESTScopeNameNamespace, nil
}

func identity(u *unstructured.Unstructured) string {
	return strings.Join([]string{u.GetAPIVersion(), u.GetKind(), u.GetNamespace(), u.GetName()}, "/")
}

// objectIdentity names an object: its apiVersion, kind, namespace and name.
// namespaceUnknown marks a namespace only known after apply, which only
// matters for a namespaced kind.
type objectIdentity struct {
	apiVersion, kind, namespace, name string
	namespaceUnknown                  bool
}

func (o objectIdentity) String() string {
	return strings.Join([]string{o.apiVersion, o.kind, o.namespace, o.name}, "/")
}

// identityOf returns the identity of m's manifest before it is applied, and
// false when its apiVersion, kind or name is only known after apply. An empty
// namespace reads as m's default namespace, the one resourceFor applies a
// namespaced object to.
func identityOf(m *manifestModel) (objectIdentity, bool) {
	var id objectIdentity
	var known bool
	if id.apiVersion, known = stringAt(m.Manifest, "apiVersion"); !known {
		return objectIdentity{}, false
	}
	if id.kind, known = stringAt(m.Manifest, "kind"); !known {
		return objectIdentity{}, false
	}
	if id.name, known = stringAt(m.Manifest, "metadata", "name"); !known {
		return objectIdentity{}, false
	}
	id.namespace, known = stringAt(m.Manifest, "metadata", "namespace")
	switch {
	case !known, id.namespace == "" && m.DefaultNamespace.IsUnknown():
		id.namespace, id.namespaceUnknown = "", true
	case id.namespace == "":
		id.namespace = cmp.Or(m.DefaultNamespace.ValueString(), "default")
	}
	return id, true
}

// stringAt reads the string at path in v. A missing, null or non-string
// value reads as "", and known is false when the value or an object on its
// path is unknown.
func stringAt(v attr.Value, path ...string) (s string, known bool) {
	v, known = valueAt(v, path...)
	str, ok := v.(basetypes.StringValue)
	if !known || !ok || str.IsNull() {
		return "", known
	}
	return str.ValueString(), true
}

// setAt reports whether v holds a value at path that is known to be set. An
// unknown one, which may turn out null, doesn't count.
func setAt(v attr.Value, path ...string) bool {
	v, known := valueAt(v, path...)
	return known && v != nil && !v.IsNull()
}

// valueAt returns the value at path in v, nil when it is missing, and known
// is false when the value or an object on its path is unknown.
func valueAt(v attr.Value, path ...string) (_ attr.Value, known bool) {
	for _, key := range path {
		v = unwrapDynamic(v)
		if v == nil || v.IsNull() {
			return nil, true
		}
		if v.IsUnknown() {
			return nil, false
		}
		switch o := v.(type) {
		case basetypes.ObjectValue:
			v = o.Attributes()[key]
		case basetypes.MapValue:
			v = o.Elements()[key]
		default:
			return nil, true
		}
	}
	v = unwrapDynamic(v)
	if v != nil && v.IsUnknown() {
		return nil, false
	}
	return v, true
}

// unwrapDynamic returns the value a known dynamic value holds.
func unwrapDynamic(v attr.Value) attr.Value {
	for {
		d, ok := v.(basetypes.DynamicValue)
		if !ok || d.IsNull() || d.IsUnknown() {
			return v
		}
		v = d.UnderlyingValue()
	}
}

// kube_manifest manages no Secret. Every operation refuses one before it
// sends any request: Read GETs the whole live object before projecting it
// onto the manifest's fields, so a Secret's data, including values a
// controller such as External Secrets writes after apply, would reach the
// plan process and the projected fields would reach plan and state. The plan
// and apply paths and Delete's wait read the object too. Callers that keep
// credentials out of their plans rely on this for any configuration that
// uses kube_manifest, whatever identity plans it.
const (
	secretRefusedSummary = "kube_manifest refuses Secrets"
	secretRefusedDetail  = "kube_manifest never manages a Secret, because reading one would bring its data into the plan. Manage the Secret another way, such as with External Secrets. If an earlier release left one in state, remove it from state with terraform state rm; the Secret itself stays in the cluster."
)

// isSecret reports whether a manifest's kind is known and is Secret, in any
// group and however it is cased.
func isSecret(manifest attr.Value) bool {
	kind, known := stringAt(manifest, "kind")
	return known && strings.EqualFold(kind, "Secret")
}
