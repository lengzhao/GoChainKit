// Package trusted passes the reference protocols' unverified transaction
// constructor between sibling packages without exporting it.
package trusted

import "github.com/lengzhao/GoChainKit/core"

// KVTransaction wraps a kv.Transaction value without verifying its signature.
// It is set by protocol/kv during initialization and may only be applied to
// transactions of a block that was verified when it was wrapped or that is
// read back through core.TrustedDecoder.
var KVTransaction func(any) (core.Transaction, error)
