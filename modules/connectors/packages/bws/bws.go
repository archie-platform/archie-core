// Package bws is the Bitwarden Secrets Manager SDK package: a manifest and a
// script that core runs in process through pkghost. Core accepts it through
// the package API like any other package, so nothing here is compiled into a
// connector.
package bws

import (
	_ "embed"
)

//go:embed manifest.json
var manifest []byte

//go:embed index.ts
var script []byte

// Manifest is the package's static declaration, as the package API takes it.
func Manifest() []byte { return manifest }

// Script is the package's source, as the package API takes it.
func Script() []byte { return script }
