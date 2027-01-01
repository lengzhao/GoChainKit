package object

import _ "embed"

//go:embed object.go
var source string

// Source returns the base library linked into contract builds.
func Source() string { return source }
