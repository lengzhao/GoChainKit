package secret

import (
	wk "github.com/lengzhao/WalletKit/keystore/secret"
	"github.com/lengzhao/pluginkit"
)

type Environment = wk.Environment
type Config = wk.Config

func NewEnvironment(c Config, d struct{}) (*Environment, error) { return wk.NewEnvironment(c, d) }
func init()                                                     { pluginkit.Register("keystore/secret/env", NewEnvironment) }
