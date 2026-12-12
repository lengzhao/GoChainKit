package authority

import (
	"github.com/lengzhao/pluginkit"
)

func newChoice() (*Choice, error) { return &Choice{}, nil }
func init() {
	pluginkit.Register("choice/authority", newChoice)
}
