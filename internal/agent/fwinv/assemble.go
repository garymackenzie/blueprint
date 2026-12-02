package fwinv

import (
	"bytes"
	"encoding/json"
	"slices"
	"sort"
	"strconv"
)

// Components turns inventory members into components: installed members
// only, each with the version a rollback would restore, under unique keys,
// sorted by key.
func Components(d FirmwareDriver, members []Member) []Component {
	var out []Component
	previous := map[string]string{}
	for _, m := range members {
		c, role := d.Component(m)
		switch role {
		case RoleInstalled:
			out = append(out, c)
		case RolePrevious:
			previous[c.Key] = c.Version
		}
	}
	seen := map[string]int{}
	for i := range out {
		out[i].PreviousVersion = previous[out[i].Key]
		// Two members with one key (the same NIC model twice without a
		// distinguishing context): number them rather than lose one.
		if n := seen[out[i].Key]; n > 0 {
			seen[out[i].Key]++
			out[i].Key += " #" + strconv.Itoa(n+1)
		} else {
			seen[out[i].Key] = 1
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// Allowed keeps the driver's allowlisted attributes from a decoded
// attribute map; everything else (iSCSI CHAP secrets on Dell, contact
// details) is dropped here and never reported.
func Allowed(d FirmwareDriver, raw map[string]json.RawMessage) map[string]any {
	out := map[string]any{}
	for _, name := range d.Attributes() {
		v, ok := raw[name]
		if !ok {
			continue
		}
		var val any
		if json.Unmarshal(v, &val) == nil {
			out[name] = val
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Pending compares the current BIOS attributes with the pending settings
// object (HPE returns the full set, Dell only what changes): any difference
// is a change waiting for a reboot. It names only allowlisted attributes.
func Pending(d FirmwareDriver, current, pending map[string]json.RawMessage) (bool, []string) {
	changed := false
	var names []string
	for k, v := range pending {
		if cur, ok := current[k]; ok && jsonEqual(cur, v) {
			continue
		}
		changed = true
		if slices.Contains(d.Attributes(), k) {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	return changed, names
}

func jsonEqual(a, b json.RawMessage) bool {
	if bytes.Equal(a, b) {
		return true
	}
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	ax, _ := json.Marshal(x)
	by, _ := json.Marshal(y)
	return bytes.Equal(ax, by)
}
