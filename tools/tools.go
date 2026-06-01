//go:build tools
// +build tools

// Package tools tracks build-time tool dependencies that aren't imported
// by production code but must stay in go.mod / go.sum so go generate +
// CI can resolve them.
//
// Currently:
//   - github.com/hashicorp/terraform-plugin-docs/cmd/tfplugindocs —
//     drives docs/ generation from examples/ + the schema descriptions
//     declared on the resource/provider. Invoked via the //go:generate
//     directive in generate.go at the repo root.
//
// The //go:build tools tag means this file never compiles into the
// provider binary; only `go mod tidy` (which scans every file regardless
// of build constraints) walks the blank imports below to keep tool
// versions pinned in go.sum.
package tools

import (
	_ "github.com/hashicorp/terraform-plugin-docs/cmd/tfplugindocs"
)
