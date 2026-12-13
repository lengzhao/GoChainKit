// Package capability defines read-only operational reports. Reports describe
// the selected consumer's actual behavior, not consensus rules or readiness.
package capability

import "reflect"

type Status string

const (
	Enabled  Status = "enabled"
	Disabled Status = "disabled"
	Degraded Status = "degraded"
)

type Entry struct {
	Component  string `json:"component"`
	Dependency string `json:"dependency"`
	Capability string `json:"capability"`
	Status     Status `json:"status"`
	Reason     string `json:"reason,omitempty"`
}

// Reporter returns caller-owned values. Dependency and reason are fixed
// implementation labels; never put config values, credentials or errors here.
type Reporter interface{ Capabilities() []Entry }

// IsNil also recognizes typed nil values in injected interfaces.
func IsNil(v any) bool {
	if v == nil {
		return true
	}
	r := reflect.ValueOf(v)
	switch r.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func, reflect.Interface:
		return r.IsNil()
	}
	return false
}

// Check distinguishes an intentionally omitted prerequisite from a configured
// dependency whose optional capability is unavailable.
func Check(dependency, name string, enabled, configured bool, fallback string) Entry {
	e := Entry{Dependency: dependency, Capability: name, Status: Enabled}
	if !enabled {
		e.Status = Disabled
		e.Reason = fallback
		if configured {
			e.Status = Degraded
		}
	}
	return e
}
func Optional(dependency, name string, value any) Entry {
	return Check(dependency, name, !IsNil(value), false, "not configured")
}
