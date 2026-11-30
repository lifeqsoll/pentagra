package tools

import "embed"

// Builtins contains the embedded, validated tool catalog.
//
//go:embed catalog/*.yaml
var Builtins embed.FS
