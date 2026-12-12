package backend

import (
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/pluginkit"
)

func newMemoryPlugin() (capstorage.Backend, error) { return NewMemory(), nil }
func init() {
	pluginkit.Register("storage/backend/memory", newMemoryPlugin)
	pluginkit.Register("storage/backend/bolt", NewBolt)
}
