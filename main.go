/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// terraform-provider-kube applies Kubernetes manifests to one of several
// clusters named in a single provider configuration. Every resource picks its
// cluster with a `cluster` argument, so a module can loop over clusters with
// for_each and no per-cluster provider aliases.
package main

// Run `go generate` after changing a schema, a description or an example.
//go:generate go run github.com/hashicorp/terraform-plugin-docs/cmd/tfplugindocs@v0.25.0 generate --provider-name kube --examples-dir testdata/examples

import (
	"context"
	"flag"
	"os"
	"os/signal"

	"github.com/chainguard-dev/clog"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"

	"github.com/chainguard-dev/terraform-provider-kube/internal/kube"
)

func main() {
	debug := flag.Bool("debug", false, "run with support for debuggers like delve")
	flag.Parse()

	// Terraform stops providers itself and go-plugin ignores interrupts, so
	// this context never ends the provider. Catching SIGTERM here would stop
	// it from exiting on SIGTERM, because Serve doesn't watch the context.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	if err := providerserver.Serve(ctx, kube.New, providerserver.ServeOpts{
		Address: "registry.terraform.io/chainguard-dev/kube",
		Debug:   *debug,
	}); err != nil {
		clog.FatalContextf(ctx, "serving provider: %v", err)
	}
}
