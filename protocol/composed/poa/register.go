package poa

import "github.com/lengzhao/pluginkit"

func newChoice() (*Choice, error) { return &Choice{}, nil }
func init() {
	pluginkit.Register("protocol/composed/poa/rules", New)
	pluginkit.Register("protocol/composed/poa/members", NewMembers)
	pluginkit.Register("protocol/composed/poa/choice", newChoice)
	pluginkit.Register("protocol/composed/poa/sealer", NewSealer)
}
