package modules

import "embed"

// Builtins contains the module YAML bundled into the PENTA binary.
//
//go:embed dns/*.yaml email/*.yaml local/*.yaml mongodb/*.yaml mysql/*.yaml network/*.yaml postgres/*.yaml proxyvpn/*.yaml serviceapi/*.yaml tls/*.yaml web/*.yaml
var Builtins embed.FS
