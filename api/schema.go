// Package api contains the OpenAPI contract shipped with the server.
package api

import _ "embed"

//go:embed openapi.yaml
var OpenAPI []byte
