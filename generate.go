// generate.go drives docs/ generation via tfplugindocs. Invoked with:
//
//	go generate ./...
//
// at the repo root. The file is intentionally NOT behind a build
// constraint: `go generate` only scans files satisfying the active
// build context, so a `//go:build tools` tag would make `go generate`
// silently skip it (which is the failure mode the first PR-F attempt
// hit on Windows). With no constraint, the file compiles into the
// provider binary too — but it carries no imports and no code beyond
// the //go:generate directive, so the binary impact is zero bytes.
//
// tfplugindocs itself is gated behind the //go:build tools tag in
// tools/tools.go, so it never pulls into the provider binary's
// dependency graph at compile time.

package main

//go:generate go run github.com/hashicorp/terraform-plugin-docs/cmd/tfplugindocs generate --rendered-provider-name "vnetiq"
