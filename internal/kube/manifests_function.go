/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

package kube

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/function"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/json"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

var _ function.Function = (*manifestsFunction)(nil)

func newManifestsFunction() function.Function {
	return &manifestsFunction{}
}

type manifestsFunction struct{}

func (f *manifestsFunction) Metadata(_ context.Context, _ function.MetadataRequest, resp *function.MetadataResponse) {
	resp.Name = "manifests"
}

func (f *manifestsFunction) Definition(_ context.Context, _ function.DefinitionRequest, resp *function.DefinitionResponse) {
	resp.Definition = function.Definition{
		Summary: "Decodes a multi-document YAML stream into objects keyed kind/namespace/name.",
		Description: "Decodes a multi-document YAML stream, such as the manifest output of helm_template, " +
			"into an object keyed kind/namespace/name, ready for for_each over kube_manifest. " +
			"The namespace part is empty when a document sets none. Empty documents are skipped.",
		Parameters: []function.Parameter{
			function.StringParameter{Name: "yaml", Description: "The YAML stream."},
		},
		Return: function.DynamicReturn{},
	}
}

func (f *manifestsFunction) Run(ctx context.Context, req function.RunRequest, resp *function.RunResponse) {
	var stream string
	resp.Error = function.ConcatFuncErrors(resp.Error, req.Arguments.Get(ctx, &stream))
	if resp.Error != nil {
		return
	}
	objs, err := decodeManifests(stream)
	if err != nil {
		resp.Error = function.NewArgumentFuncError(0, err.Error())
		return
	}
	got, err := fromAny(objs)
	if err != nil {
		resp.Error = function.NewFuncError(err.Error())
		return
	}
	resp.Error = function.ConcatFuncErrors(resp.Error, resp.Result.Set(ctx, types.DynamicValue(got)))
}

// decodeManifests decodes every non-empty document of stream and keys it by
// kind/namespace/name.
func decodeManifests(stream string) (map[string]any, error) {
	reader := utilyaml.NewYAMLReader(bufio.NewReader(strings.NewReader(stream)))
	out := make(map[string]any)
	for i := 0; ; i++ {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading document %d: %w", i, err)
		}
		js, err := yaml.YAMLToJSON(doc)
		if err != nil {
			return nil, fmt.Errorf("document %d: %w", i, err)
		}
		// apimachinery's json keeps integers as int64 rather than float64.
		var obj any
		if err := json.Unmarshal(js, &obj); err != nil {
			return nil, fmt.Errorf("document %d: %w", i, err)
		}
		if obj == nil {
			continue
		}
		m, ok := obj.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("document %d is not an object", i)
		}
		u := unstructured.Unstructured{Object: m}
		if u.GetKind() == "" || u.GetName() == "" {
			return nil, fmt.Errorf("document %d has no kind or metadata.name", i)
		}
		key := u.GetKind() + "/" + u.GetNamespace() + "/" + u.GetName()
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("document %d: %s appears more than once", i, key)
		}
		out[key] = m
	}
}
