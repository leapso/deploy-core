// Package spec embeds the API contract and its interactive documentation.
package spec

import (
	"embed"
	"regexp"
)

//go:embed openapi.yaml
var OpenAPI []byte

// Contract = "major.minor" version of the contract, compared with the one of the interface.
var Contract = string(regexp.MustCompile(`(?m)^  version: "(\d+\.\d+)"`).FindSubmatch(OpenAPI)[1])

//go:embed swagger
var Swagger embed.FS
