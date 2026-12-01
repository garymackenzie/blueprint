package osinv

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strconv"
	"strings"
)

// readRelease parses os-release (etc/os-release, else usr/lib/os-release).
func readRelease(root fs.FS) Release {
	var b []byte
	for _, p := range []string{"etc/os-release", "usr/lib/os-release"} {
		var err error
		if b, err = fs.ReadFile(root, p); err == nil {
			break
		}
	}
	kv := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || strings.HasPrefix(k, "#") {
			continue
		}
		if uq, err := strconv.Unquote(v); err == nil {
			v = uq
		} else {
			v = strings.Trim(v, `"'`)
		}
		kv[k] = v
	}
	id := kv["ID"]
	if id == "" {
		id = "linux" // the os-release default
	}
	return Release{ID: id, VersionID: kv["VERSION_ID"], PrettyName: kv["PRETTY_NAME"], IDLike: kv["ID_LIKE"], Variant: kv["VARIANT_ID"]}
}

// rpmQueryFormat is what parsePackages expects from rpm -qa.
const rpmQueryFormat = `%{NAME}\t%{EPOCH}\t%{VERSION}-%{RELEASE}.%{ARCH}\n`

// parsePackages groups rpm -qa output by package name, versions sorted.
// gpg-pubkey entries (imported signing keys, not software) are skipped.
func parsePackages(out []byte) []Package {
	byName := map[string][]string{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 3 || f[0] == "" || f[0] == "gpg-pubkey" {
			continue
		}
		v := f[2]
		if f[1] != "(none)" && f[1] != "" && f[1] != "0" {
			v = f[1] + ":" + v
		}
		byName[f[0]] = append(byName[f[0]], v)
	}
	out2 := make([]Package, 0, len(byName))
	for n, vs := range byName {
		sort.Strings(vs)
		out2 = append(out2, Package{Name: n, Versions: vs})
	}
	sort.Slice(out2, func(i, j int) bool { return out2[i].Name < out2[j].Name })
	return out2
}

// parseSnapper parses `snapper --jsonout list` for the root config.
func parseSnapper(out []byte) ([]Snapshot, error) {
	var doc map[string][]struct {
		Number      int    `json:"number"`
		Default     bool   `json:"default"`
		Active      bool   `json:"active"`
		Type        string `json:"type"`
		PreNumber   *int   `json:"pre-number"`
		Date        string `json:"date"`
		Cleanup     string `json:"cleanup"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, fmt.Errorf("parsing snapper output: %w", err)
	}
	var snaps []Snapshot
	for _, s := range doc["root"] {
		if s.Number == 0 {
			continue // "current": the live filesystem, not a snapshot
		}
		sn := Snapshot{Number: s.Number, Type: s.Type, Date: s.Date, Description: s.Description, Cleanup: s.Cleanup, Active: s.Active, Default: s.Default}
		if s.PreNumber != nil {
			sn.PreNumber = *s.PreNumber
		}
		snaps = append(snaps, sn)
	}
	return snaps, nil
}

// rootMount describes the mount at "/" from /proc/mounts.
type rootMount struct {
	fstype   string
	readOnly bool
	subvol   string
}

func parseRootMount(mounts []byte) (rootMount, bool) {
	var m rootMount
	found := false
	for _, line := range strings.Split(string(mounts), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[1] != "/" {
			continue
		}
		m = rootMount{fstype: f[2]} // the last mount at "/" wins
		for _, o := range strings.Split(f[3], ",") {
			switch {
			case o == "ro":
				m.readOnly = true
			case strings.HasPrefix(o, "subvol="):
				m.subvol = strings.TrimPrefix(o, "subvol=")
			}
		}
		found = true
	}
	return m, found
}

// snapshotOf returns the snapper snapshot number in a btrfs subvolume path
// ("/@/.snapshots/12/snapshot" -> "12").
func snapshotOf(subvol string) string {
	parts := strings.Split(strings.Trim(subvol, "/"), "/")
	for i := 0; i+2 < len(parts); i++ {
		if parts[i] == ".snapshots" && parts[i+2] == "snapshot" {
			if _, err := strconv.Atoi(parts[i+1]); err == nil {
				return parts[i+1]
			}
		}
	}
	return ""
}

// sysctlDirs are read in this order; a later setting of a key wins, and a
// file name in an earlier directory hides the same name in later ones
// (sysctl.d(5)). /etc/sysctl.conf is read last.
var sysctlDirs = []string{"etc/sysctl.d", "run/sysctl.d", "usr/local/lib/sysctl.d", "usr/lib/sysctl.d", "lib/sysctl.d"}

// configuredSysctls returns the keys set in sysctl configuration and where,
// with their live values.
func configuredSysctls(root fs.FS) []Sysctl {
	set := map[string]Sysctl{}
	for _, p := range sysctlFiles(root) {
		b, err := fs.ReadFile(root, p)
		if err != nil {
			continue
		}
		for _, kv := range parseSysctlConf(b) {
			set[kv[0]] = Sysctl{Key: kv[0], Configured: kv[1], Source: "/" + p}
		}
	}
	out := make([]Sysctl, 0, len(set))
	for _, s := range set {
		b, err := fs.ReadFile(root, "proc/sys/"+procPath(s.Key))
		if err == nil {
			s.Live = strings.Join(strings.Fields(string(b)), " ") // multi-value keys are tab-separated
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// sysctlFiles lists the configuration files in the order they apply.
func sysctlFiles(root fs.FS) []string {
	files := map[string]string{} // base name -> path, first directory wins
	for _, d := range sysctlDirs {
		ents, err := fs.ReadDir(root, d)
		if err != nil {
			continue
		}
		for _, e := range ents {
			if _, seen := files[e.Name()]; !seen && !e.IsDir() && strings.HasSuffix(e.Name(), ".conf") {
				files[e.Name()] = path.Join(d, e.Name())
			}
		}
	}
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names) // applied in lexical order of file name
	order := make([]string, 0, len(names)+1)
	for _, n := range names {
		order = append(order, files[n])
	}
	return append(order, "etc/sysctl.conf")
}

// procPath is a sysctl key's path under /proc/sys (sysctl.d(5)): if the
// first separator is "/", the key is a path and its dots are literal
// (net/ipv4/conf/eth0.100/rp_filter); if it is ".", dots and slashes swap.
func procPath(key string) string {
	if i := strings.IndexAny(key, "./"); i >= 0 && key[i] == '/' {
		return key // first separator a slash: dots are literal
	}
	return strings.NewReplacer(".", "/", "/", ".").Replace(key)
}

// parseSysctlConf returns a file's key/value settings in order. Glob keys
// (net.ipv4.conf.*.rp_filter) are skipped: they apply to many keys.
func parseSysctlConf(b []byte) [][2]string {
	var out [][2]string
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimPrefix(strings.TrimSpace(k), "-") // "-key": ignore errors setting it
		if k == "" || strings.ContainsAny(k, "*?[") {
			continue
		}
		out = append(out, [2]string{k, strings.TrimSpace(v)})
	}
	return out
}

// parseUnits merges `systemctl list-unit-files --output=json` and
// `systemctl list-units --all --output=json`.
func parseUnits(files, units []byte) ([]Unit, error) {
	var uf []struct {
		UnitFile string `json:"unit_file"`
		State    string `json:"state"`
		Preset   string `json:"preset"`
	}
	var ul []struct {
		Unit   string `json:"unit"`
		Active string `json:"active"`
		Sub    string `json:"sub"`
	}
	if err := json.Unmarshal(files, &uf); err != nil {
		return nil, fmt.Errorf("parsing unit files: %w", err)
	}
	if len(units) > 0 {
		if err := json.Unmarshal(units, &ul); err != nil {
			return nil, fmt.Errorf("parsing units: %w", err)
		}
	}
	by := map[string]*Unit{}
	for _, f := range uf {
		name := path.Base(f.UnitFile)
		by[name] = &Unit{Name: name, State: f.State, Preset: f.Preset}
	}
	for _, u := range ul {
		if strings.Contains(u.Unit, "@") && !strings.HasSuffix(u.Unit, "@.service") {
			continue // template instances (getty@tty1) churn; their template is reported
		}
		x, ok := by[u.Unit]
		if !ok {
			x = &Unit{Name: u.Unit}
			by[u.Unit] = x
		}
		x.Active, x.Sub = u.Active, u.Sub
	}
	out := make([]Unit, 0, len(by))
	for _, u := range by {
		if u.Name != "" {
			out = append(out, *u)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// versionField returns the first token starting with "v" followed by a
// digit, or else the first token with a digit, in the first line of a
// --version output ("k3s version v1.31.4+k3s1 (a562d090)" -> "v1.31.4+k3s1").
func versionField(out []byte) string {
	first, _, _ := strings.Cut(string(out), "\n")
	fields := strings.Fields(first)
	for _, f := range fields {
		if len(f) > 1 && f[0] == 'v' && f[1] >= '0' && f[1] <= '9' {
			return f
		}
	}
	for _, f := range fields {
		if strings.ContainsAny(f, "0123456789") && !strings.Contains(f, "/") {
			return f
		}
	}
	return ""
}
