package poa

import "github.com/lengzhao/pluginkit"

func init() {
	pluginkit.Register("protocol/composed/poa/rules", New)
	pluginkit.Register("protocol/composed/poa/members", NewMembers)
	pluginkit.Register("protocol/composed/poa/governed-members", NewGoverned)
	pluginkit.Register("protocol/composed/poa/members-binding", NewMembersBinding)
	pluginkit.Register("protocol/composed/poa/choice", NewChoice)
	pluginkit.Register("protocol/composed/poa/sealer", NewSealer)
	pluginkit.Register("protocol/composed/poa/voter", NewVoter)
	pluginkit.Register("protocol/composed/poa/source-verifier", NewSourceVerifier)
	pluginkit.Register("protocol/composed/poa/neighbor-verifier", NewNeighborVerifier)
}
