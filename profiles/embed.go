package profiles

import "embed"

// Builtins contains the profile YAML bundled into the PENTA binary.
//
//go:embed web/*.yaml databases/*.yaml
var Builtins embed.FS
