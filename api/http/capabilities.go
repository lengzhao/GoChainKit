package http

import (
	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/observe"
)

func (s *Server) Capabilities() []capability.Entry {
	return []capability.Entry{capability.Optional("observer", "HTTPObserver", s.deps.Observer)}
}
func (s *AdminServer) Capabilities() []capability.Entry {
	if !s.cfg.Enabled {
		return []capability.Entry{
			capability.Check("observer", "HTTPObserver", false, false, "admin listener disabled"),
			capability.Check("observer", "AdminObserver", false, false, "admin listener disabled"),
		}
	}
	_, ok := s.deps.Observer.(observe.AdminObserver)
	return []capability.Entry{
		capability.Optional("observer", "HTTPObserver", s.deps.Observer),
		capability.Check("observer", "AdminObserver", ok && !capability.IsNil(s.deps.Observer), !capability.IsNil(s.deps.Observer), "admin outcome metrics unavailable"),
	}
}
