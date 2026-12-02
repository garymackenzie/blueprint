package render

import (
	"strings"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Field returns the value at path (an Expect or Ignore path) in a reported
// body decoded from JSON. A segment "name=x" on a list selects the item
// whose name is x.
func Field(body any, path string) (any, bool) {
	p, err := desired.ParsePath(path)
	if err != nil {
		return nil, false
	}
	cur := body
	for _, seg := range p {
		switch c := cur.(type) {
		case map[string]any:
			v, ok := c[seg]
			if !ok {
				return nil, false
			}
			cur = v
		case []any:
			name, ok := strings.CutPrefix(seg, "name=")
			if !ok {
				return nil, false
			}
			var found bool
			for _, item := range c {
				if m, isMap := item.(map[string]any); isMap && m["name"] == name {
					cur, found = m, true
					break
				}
			}
			if !found {
				return nil, false
			}
		default:
			return nil, false
		}
	}
	return cur, true
}
