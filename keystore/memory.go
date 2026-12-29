package keystore

import wk "github.com/lengzhao/WalletKit/keystore"

const MaxMaterialBytes = wk.MaxMaterialBytes

type Memory = wk.Memory

func NewMemory() *Memory { return wk.NewMemory() }
