package crosschain

import _ "embed"

//go:embed crosschain.go
var source string

// Source returns the base library linked into contract builds.
func Source() string { return source }
