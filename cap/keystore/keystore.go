// Package keystore preserves the WalletKit storage contracts.
package keystore

import wk "github.com/lengzhao/WalletKit/cap/keystore"

type ID = wk.ID
type Store = wk.Store
type SecretSource = wk.SecretSource

var (
	ErrNotFound = wk.ErrNotFound
	ErrExists   = wk.ErrExists
	ErrDecrypt  = wk.ErrDecrypt
	ErrInvalid  = wk.ErrInvalid
)
