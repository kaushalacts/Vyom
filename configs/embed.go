// Package configs embeds Vyom's example configuration so the binary can
// write it out from any working directory.
package configs

import _ "embed"

// Example is the contents of vyom.example.yaml.
//
//go:embed vyom.example.yaml
var Example []byte
