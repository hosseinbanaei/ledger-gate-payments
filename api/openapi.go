// Package api holds the published API description.
package api

import _ "embed"

//go:embed openapi.yaml
var OpenAPI []byte
