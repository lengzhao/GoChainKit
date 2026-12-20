package asset

import _ "embed"

//go:embed asset.go
var source string

// Source returns the base library linked into contract builds.
func Source() string { return source }
