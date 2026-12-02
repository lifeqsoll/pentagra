package profiles

import "embed"

// Builtins contains the profile YAML bundled into the PENTA binary.
//
//go:embed email/*.yaml web/*.yaml databases/*.yaml infrastructure/*.yaml network/*.yaml proxyvpn/*.yaml serviceapi/*.yaml
var Builtins embed.FS
