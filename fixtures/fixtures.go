// Package fixtures embeds the fictional reference cases, policy and replay inputs.
package fixtures

import "embed"

//go:embed *.json
var FS embed.FS
