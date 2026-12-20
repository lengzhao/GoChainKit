// Package native preserves the original combined native API import path.
// New binaries can import api/http/bitcoin or api/http/evm independently.
package native

import (
	"github.com/lengzhao/GoChainKit/api"
	btc "github.com/lengzhao/GoChainKit/api/http/bitcoin"
	evm "github.com/lengzhao/GoChainKit/api/http/evm"
	"github.com/lengzhao/GoChainKit/core"
)

type Config = btc.Config
type Deps struct {
	Protocol core.ProtocolBound `json:"protocol"`
	Query    api.BlockSnapshots `json:"query"`
}
type BitcoinRoutes = btc.Routes
type EVMRoutes = evm.Routes

func NewBitcoin(c Config, d Deps) (*BitcoinRoutes, error) {
	return btc.New(c, btc.Deps{Protocol: d.Protocol, Query: d.Query})
}
func NewEVM(c Config, d Deps) (*EVMRoutes, error) {
	return evm.New(evm.Config(c), evm.Deps{Protocol: d.Protocol, Query: d.Query})
}
