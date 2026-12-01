package osinv

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"hash"
	"io/fs"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/go-cmp/cmp"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// fakeRunner answers commands from a table keyed by the command line.
type fakeRunner struct {
	out   map[string][]byte
	err   map[string]error
	calls []string
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	cmd := strings.Join(append([]string{name}, args...), " ")
	f.calls = append(f.calls, cmd)
	if err, ok := f.err[cmd]; ok {
		return nil, err
	}
	if out, ok := f.out[cmd]; ok {
		return out, nil
	}
	return nil, errors.New("exec: " + name + ": not found")
}

func (f *fakeRunner) count(prefix string) int {
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

const (
	rpmCmd       = "rpm -qa --queryformat " + rpmQueryFormat
	snapperCmd   = "snapper --jsonout list --disable-used-space"
	unitFilesCmd = "systemctl list-unit-files --type=service,timer,socket --output=json --no-pager"
	unitsCmd     = "systemctl list-units --type=service,timer,socket --all --output=json --no-pager"
)

func suseRunner(t *testing.T) *fakeRunner {
	t.Helper()
	return &fakeRunner{out: map[string][]byte{
		rpmCmd:                         fixture(t, "rpm-qa.txt"),
		snapperCmd:                     fixture(t, "snapper.json"),
		unitFilesCmd:                   fixture(t, "unit-files.json"),
		unitsCmd:                       fixture(t, "units.json"),
		"/usr/local/bin/k3s --version": []byte("k3s version v1.31.4+k3s1 (a562d090)\ngo version go1.22.9\n"),
		"/var/lib/rancher/k3s/data/current/bin/containerd --version": []byte("containerd github.com/k3s-io/containerd v1.7.23-k3s2 9d6b5ab\n"),
	}}
}

func file(s string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte(s), Mode: 0o644, ModTime: time.Unix(1700000000, 0)}
}

func slMicroFS(t *testing.T) fstest.MapFS {
	t.Helper()
	return fstest.MapFS{
		"etc/os-release":            &fstest.MapFile{Data: fixture(t, "sl-micro.os-release")},
		"proc/sys/kernel/osrelease": file("6.4.0-28-default\n"),
		"proc/sys/kernel/arch":      file("x86_64\n"),
		"proc/cmdline":              file("BOOT_IMAGE=/boot/vmlinuz root=UUID=abc rootflags=subvol=@/.snapshots/12/snapshot ignition.config.url=https://u:pw@cfg/x quiet\n"),
		"proc/mounts": file("sysfs /sys sysfs rw 0 0\n/dev/vda3 / btrfs ro,relatime,ssd,space_cache=v2,subvolid=270,subvol=/@/.snapshots/12/snapshot 0 0\n" +
			"/dev/vda3 /var btrfs rw,subvol=/@/var 0 0\n"),
		"usr/lib/sysimage/rpm/rpmdb.sqlite":               file("db"),
		"usr/lib/sysctl.d/50-default.conf":                file("# defaults\nkernel.sysrq = 0\nnet.ipv4.ip_forward = 0\n"),
		"etc/sysctl.d/90-k3s.conf":                        file("net.ipv4.ip_forward=1\n-net.ipv6.conf.all.forwarding = 1\nnet/core/somaxconn = 4096\nnet/ipv4/conf/eth0.100/rp_filter = 2\nnet.ipv4.conf.*.rp_filter = 2\n; comment\nnot a setting\n"),
		"usr/lib/sysctl.d/90-k3s.conf":                    file("vm.swappiness = 99\n"), // hidden by etc/sysctl.d/90-k3s.conf
		"etc/sysctl.conf":                                 file("vm.max_map_count = 262144\n"),
		"proc/sys/net/ipv4/ip_forward":                    file("1\n"),
		"proc/sys/net/core/somaxconn":                     file("4096\n"),
		"proc/sys/net/ipv4/conf/eth0.100/rp_filter":       file("2\n"),
		"proc/sys/kernel/sysrq":                           file("16\n"),
		"proc/sys/net/ipv4/ip_local_port_range":           file("32768\t60999\n"),
		"usr/local/bin/k3s":                               file("ELF"),
		"var/lib/rancher/k3s/data/current/bin/containerd": file("ELF"),
		"etc/rancher/k3s/config.yaml":                     file("token: K10secret::server:abc\nwrite-kubeconfig-mode: \"0644\"\nnode-label:\n  - zone=a\n"),
		"etc/rancher/k3s/config.yaml.d/15-labels.yaml":    file("node-label+:\n  - role=edge\nnode-taint+: edge=true:NoSchedule\n"),
		"etc/rancher/k3s/config.yaml.d/10-ds.yaml":        file("datastore-endpoint: postgres://k3s:pw@db/k3s\nwrite-kubeconfig-mode: \"0600\"\n"),
		"etc/rancher/k3s/config.yaml.d/20-bad.yaml":       file("token: [unclosed\n"),
		"etc/chrony.conf":                                 file("pool 2.suse.pool.ntp.org iburst\n"),
		"etc/systemd/system/k3s.service":                  file("[Service]\nExecStart=/usr/local/bin/k3s server\n"),
	}
}

func TestSLMicroInventory(t *testing.T) {
	t.Parallel()
	run := suseRunner(t)
	d := New(Sources{Root: slMicroFS(t), Run: run})
	if d.Name() != "sle-micro" {
		t.Fatalf("driver = %s", d.Name())
	}
	inv := d.Inventory(t.Context())

	if inv.Release.ID != "sl-micro" || inv.Release.VersionID != "6.1" || inv.Release.PrettyName != "SUSE Linux Micro 6.1" {
		t.Errorf("release = %+v", inv.Release)
	}
	if !inv.Rollback.Possible || inv.CurrentSnapshot != "12" || !inv.PendingReboot {
		t.Errorf("rollback %+v, current %q, pending %v", inv.Rollback, inv.CurrentSnapshot, inv.PendingReboot)
	}
	if inv.Kernel.Release != "6.4.0-28-default" || inv.Kernel.Arch != "x86_64" || strings.Contains(inv.Kernel.Cmdline, "pw@") {
		t.Errorf("kernel = %+v", inv.Kernel)
	}
	wantPkgs := []Package{
		{Name: "kernel-default", Versions: []string{"6.4.0-24.1.x86_64", "6.4.0-28.1.x86_64"}},
		{Name: "openssh-server", Versions: []string{"9.6p1-3.2.x86_64"}},
		{Name: "perl", Versions: []string{"1:5.38.2-1.1.x86_64"}},
		{Name: "systemd", Versions: []string{"254.20-1.1.x86_64"}},
	}
	if diff := cmp.Diff(wantPkgs, inv.Packages); diff != "" {
		t.Errorf("packages (-want +got):\n%s", diff)
	}
	if len(inv.Snapshots) != 3 || inv.Snapshots[1].Number != 12 || !inv.Snapshots[1].Active || !inv.Snapshots[2].Default {
		t.Errorf("snapshots = %+v", inv.Snapshots)
	}
	wantSysctl := []Sysctl{
		{Key: "kernel.sysrq", Configured: "0", Live: "16", Source: "/usr/lib/sysctl.d/50-default.conf"},
		{Key: "net.ipv4.ip_forward", Configured: "1", Live: "1", Source: "/etc/sysctl.d/90-k3s.conf"},
		{Key: "net.ipv6.conf.all.forwarding", Configured: "1", Source: "/etc/sysctl.d/90-k3s.conf"},
		{Key: "net/core/somaxconn", Configured: "4096", Live: "4096", Source: "/etc/sysctl.d/90-k3s.conf"},
		{Key: "net/ipv4/conf/eth0.100/rp_filter", Configured: "2", Live: "2", Source: "/etc/sysctl.d/90-k3s.conf"},
		{Key: "vm.max_map_count", Configured: "262144", Source: "/etc/sysctl.conf"},
	}
	if diff := cmp.Diff(wantSysctl, inv.Sysctls); diff != "" {
		t.Errorf("sysctls (-want +got):\n%s", diff)
	}
	wantUnits := []Unit{
		{Name: "cups.socket", State: "masked", Preset: "disabled"},
		{Name: "getty@.service", State: "static"},
		{Name: "k3s.service", State: "enabled", Preset: "disabled", Active: "failed", Sub: "failed"},
		{Name: "sshd.service", State: "enabled", Preset: "enabled", Active: "active", Sub: "running"},
		{Name: "systemd-journald.socket", Active: "active", Sub: "running"},
		{Name: "transactional-update.timer", State: "enabled", Preset: "enabled"},
	}
	if diff := cmp.Diff(wantUnits, inv.Units); diff != "" {
		t.Errorf("units (-want +got):\n%s", diff)
	}
	var paths []string
	for _, f := range inv.ManagedFiles {
		paths = append(paths, f.Path)
		if f.SHA256 == "" || f.Mode != "0644" {
			t.Errorf("managed file %+v not hashed", f)
		}
	}
	if diff := cmp.Diff([]string{"/etc/chrony.conf", "/etc/rancher/k3s/config.yaml", "/etc/sysctl.conf", "/etc/sysctl.d/90-k3s.conf", "/etc/systemd/system/k3s.service"}, paths); diff != "" {
		t.Errorf("managed files (-want +got):\n%s", diff)
	}
	if len(inv.Kubernetes) != 1 {
		t.Fatalf("kubernetes = %+v", inv.Kubernetes)
	}
	k := inv.Kubernetes[0]
	cfg, _ := json.Marshal(k.Config)
	if k.Name != "k3s" || k.Version != "v1.31.4+k3s1" || k.Binary != "/usr/local/bin/k3s" ||
		string(cfg) != `{"datastore-endpoint":"postgres://[redacted]@db/k3s","node-label":["zone=a","role=edge"],"node-taint":["edge=true:NoSchedule"],"token":"[redacted]","write-kubeconfig-mode":"0600"}` ||
		k.ConfigError != "20-bad.yaml: not valid YAML" {
		t.Errorf("k3s = %+v, config %s", k, cfg)
	}
	if len(inv.Runtimes) != 1 || inv.Runtimes[0].Version != "v1.7.23-k3s2" {
		t.Errorf("runtimes = %+v", inv.Runtimes)
	}
	if len(inv.Unavailable) != 0 {
		t.Errorf("unavailable = %v", inv.Unavailable)
	}

	// Packages are re-read only when the rpm database changes.
	d.Inventory(t.Context())
	if n := run.count("rpm "); n != 1 {
		t.Errorf("rpm ran %d times for an unchanged database", n)
	}
	// A write that only reached the WAL file still counts as a change.
	d2 := New(Sources{Root: fsysWithWAL(t), Run: run})
	d2.Inventory(t.Context())
	fs2 := fsysWithWAL(t)
	fs2["usr/lib/sysimage/rpm/rpmdb.sqlite-wal"] = file("wal grew")
	d2.(*driver).src.Root = fs2
	d2.Inventory(t.Context())
	if n := run.count("rpm "); n != 3 {
		t.Errorf("rpm ran %d times in total, want 3 (a WAL-only change must re-read)", n)
	}
}

func TestSLES16Rollback(t *testing.T) {
	t.Parallel()
	base := func(mounts string, snapperConfig bool) fstest.MapFS {
		m := fstest.MapFS{
			"etc/os-release":           &fstest.MapFile{Data: fixture(t, "sles16.os-release")},
			"proc/mounts":              file(mounts),
			"var/lib/rpm/rpmdb.sqlite": file("db"),
		}
		if snapperConfig {
			m["etc/snapper/configs/root"] = file("SUBVOLUME=\"/\"\n")
		}
		return m
	}
	tests := []struct {
		name     string
		fs       fstest.MapFS
		possible bool
		reason   string
	}{
		{"btrfs with snapper", base("/dev/sda2 / btrfs rw,subvol=/@/.snapshots/1/snapshot 0 0\n", true), true, "zypper with snapper"},
		{"btrfs without snapper", base("/dev/sda2 / btrfs rw,subvol=/@ 0 0\n", false), false, "without a snapper root configuration"},
		{"xfs", base("/dev/sda2 / xfs rw 0 0\n", true), false, "is xfs, not btrfs"},
		{"no mounts", fstest.MapFS{"etc/os-release": &fstest.MapFile{Data: fixture(t, "sles16.os-release")}}, false, "could not be read"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			d := New(Sources{Root: tt.fs, Run: suseRunner(t)})
			if d.Name() != "sles16" {
				t.Fatalf("driver = %s", d.Name())
			}
			inv := d.Inventory(t.Context())
			if inv.Rollback.Possible != tt.possible || !strings.Contains(inv.Rollback.Reason, tt.reason) {
				t.Errorf("rollback = %+v", inv.Rollback)
			}
		})
	}
}

func TestUnprivilegedDegradesBySection(t *testing.T) {
	t.Parallel()
	denied := errors.New("exit status 1: no permissions")
	run := suseRunner(t)
	run.err = map[string]error{snapperCmd: denied, unitsCmd: errors.New("bus unavailable"), "/usr/local/bin/k3s --version": denied}
	fsys := slMicroFS(t)
	fsys["etc/rancher/k3s/config.yaml"] = &fstest.MapFile{Data: []byte("token: x"), Mode: 0o600}
	delete(fsys, "etc/rancher/k3s/config.yaml.d/20-bad.yaml")
	inv := New(Sources{Root: deny{fsys, "etc/rancher/k3s/config.yaml"}, Run: run}).Inventory(t.Context())

	for _, s := range []string{"snapshots", "unit states", "k3s version"} {
		if inv.Unavailable[s] == "" {
			t.Errorf("section %q not reported unavailable: %v", s, inv.Unavailable)
		}
	}
	if inv.CurrentSnapshot != "12" || !inv.Rollback.Possible {
		t.Error("current snapshot and rollback should come from /proc/mounts without privilege")
	}
	if len(inv.Units) == 0 || inv.Units[0].Active != "" {
		t.Errorf("unit files alone should still be reported: %+v", inv.Units)
	}
	if k := inv.Kubernetes[0]; !strings.Contains(k.ConfigError, "config.yaml: permission denied") {
		t.Errorf("k3s config error = %q", k.ConfigError)
	}
	for _, f := range inv.ManagedFiles {
		if f.Path == "/etc/rancher/k3s/config.yaml" && (f.Error != "permission denied" || f.SHA256 != "") {
			t.Errorf("unreadable managed file = %+v", f)
		}
	}
}

// deny makes one path unreadable, like a root-only file for the agent.
type deny struct {
	fstest.MapFS
	path string
}

func (d deny) Open(name string) (fs.File, error) {
	if name == d.path {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}
	return d.MapFS.Open(name)
}

func (d deny) ReadFile(name string) ([]byte, error) {
	if name == d.path {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}
	return d.MapFS.ReadFile(name)
}

func TestGenericDriver(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{
		"usr/lib/os-release":        file("ID=ubuntu\nVERSION_ID=\"24.04\"\nPRETTY_NAME='Ubuntu 24.04 LTS'\nID_LIKE=debian\n"),
		"proc/mounts":               file("/dev/mmcblk0p2 / ext4 rw 0 0\n"),
		"proc/sys/kernel/osrelease": file("6.8.0-1004-raspi\n"),
	}
	run := &fakeRunner{out: map[string][]byte{unitFilesCmd: fixture(t, "unit-files.json"), unitsCmd: []byte("[]")}}
	d := New(Sources{Root: fsys, Run: run})
	inv := d.Inventory(t.Context())
	if d.Name() != "generic" || inv.Release.PrettyName != "Ubuntu 24.04 LTS" || inv.Rollback.Possible || len(inv.Units) != 5 {
		t.Errorf("generic inventory = %+v", inv)
	}
	if run.count("snapper") != 0 || run.count("rpm") != 0 || len(inv.Unavailable) != 0 {
		t.Errorf("generic driver ran %v, unavailable %v", run.calls, inv.Unavailable)
	}
	// No runner at all: still an inventory.
	inv = New(Sources{Root: fsys}).Inventory(t.Context())
	if inv.Unavailable["units"] == "" || inv.Kernel.Release == "" {
		t.Errorf("without commands: %+v", inv)
	}
}

func TestDriverFor(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		r    Release
		want string
	}{
		{Release{ID: "sl-micro"}, "sle-micro"},
		{Release{ID: "opensuse-leap-micro"}, "sle-micro"},
		{Release{ID: "sles", VersionID: "16.1"}, "sles16"},
		{Release{ID: "opensuse-tumbleweed"}, "sles16"},
		{Release{ID: "something", IDLike: "suse opensuse"}, "sles16"},
		{Release{ID: "ubuntu", IDLike: "debian"}, "generic"},
		{Release{ID: "linux"}, "generic"},
	} {
		if got := driverFor(tt.r); got != tt.want {
			t.Errorf("driverFor(%+v) = %s, want %s", tt.r, got, tt.want)
		}
	}
	if r := readRelease(fstest.MapFS{}); r.ID != "linux" {
		t.Errorf("missing os-release: %+v", r)
	}
}

func TestParsers(t *testing.T) {
	t.Parallel()
	if _, err := parseSnapper([]byte("not json")); err == nil {
		t.Error("bad snapper output accepted")
	}
	if _, err := parseUnits([]byte("x"), nil); err == nil {
		t.Error("bad unit files accepted")
	}
	if _, err := parseUnits([]byte("[]"), []byte("x")); err == nil {
		t.Error("bad units accepted")
	}
	for in, want := range map[string]string{
		"/@/.snapshots/12/snapshot": "12", "@/.snapshots/7/snapshot": "7", "/@": "", "/@/.snapshots/x/snapshot": "",
	} {
		if got := snapshotOf(in); got != want {
			t.Errorf("snapshotOf(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"k3s version v1.31.4+k3s1 (a562d090)\ngo": "v1.31.4+k3s1",
		"rke2 version v1.31.3+rke2r1 (abc)":       "v1.31.3+rke2r1",
		"containerd containerd.io 1.7.24 88bf19b": "1.7.24",
		"no version here":                         "",
	} {
		if got := versionField([]byte(in)); got != want {
			t.Errorf("versionField(%q) = %q, want %q", in, got, want)
		}
	}
	if _, ok := parseRootMount([]byte("sysfs /sys sysfs rw 0 0\n")); ok {
		t.Error("found a root mount that isn't there")
	}
}

func TestManagedFileEdgeCases(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{
		"etc/dir/x": file("x"),
		"etc/big":   &fstest.MapFile{Data: make([]byte, 10), Mode: 0o600},
	}
	got := managedFiles(fsys, []string{"etc/dir", "etc/big", "etc/big", "etc/missing", "["}, nil)
	if len(got) != 2 || got[0].Path != "/etc/big" || got[0].Mode != "0600" || got[1].Error != "not a regular file" {
		t.Errorf("managedFiles = %+v", got)
	}
	if mf := hashFile(fsys, "etc/missing", nil); mf.Error == "" {
		t.Error("missing file hashed")
	}
}

func TestResources(t *testing.T) {
	t.Parallel()
	inv := New(Sources{Root: slMicroFS(t), Run: suseRunner(t)}).Inventory(t.Context())
	rs, err := inv.Resources()
	if err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	for _, r := range rs {
		count[r.GetKey().GetKind()]++
		if r.GetKey().GetApiVersion() != APIVersion || r.GetResourceVersion() == "" {
			t.Errorf("bad resource %v", r.GetKey())
		}
		if strings.Contains(string(r.GetJson()), "K10secret") || strings.Contains(string(r.GetJson()), ":pw@") {
			t.Errorf("credential leaked in %s %s: %s", r.GetKey().GetKind(), r.GetKey().GetName(), r.GetJson())
		}
	}
	want := map[string]int{"OSRelease": 1, "Kernel": 1, "Package": 4, "Snapshot": 3, "Sysctl": 6, "SystemdUnit": 6, "ManagedFile": 5, "KubernetesDistribution": 1, "ContainerRuntime": 1}
	if diff := cmp.Diff(want, count); diff != "" {
		t.Errorf("resource kinds (-want +got):\n%s", diff)
	}
	// Same inventory, same versions; a changed item changes only its version.
	again, _ := inv.Resources()
	inv.Sysctls[0].Live = "1"
	changed, _ := inv.Resources()
	diffs := 0
	for i := range rs {
		if rs[i].GetResourceVersion() != again[i].GetResourceVersion() {
			t.Fatal("versions not stable")
		}
		if rs[i].GetResourceVersion() != changed[i].GetResourceVersion() {
			diffs++
		}
	}
	if diffs != 1 {
		t.Errorf("one change altered %d versions", diffs)
	}
	// A name the protocol can't carry is skipped.
	bad := &Inventory{Units: []Unit{{Name: "bad\x00unit"}}}
	if rs, err := bad.Resources(); err != nil || len(rs) != 2 {
		t.Errorf("invalid name: %d resources, %v", len(rs), err)
	}
}

func fsysWithWAL(t *testing.T) fstest.MapFS {
	t.Helper()
	m := slMicroFS(t)
	m["usr/lib/sysimage/rpm/rpmdb.sqlite-wal"] = file("wal")
	return m
}

func TestProcPath(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"net.ipv4.ip_forward":              "net/ipv4/ip_forward",
		"net/ipv4/conf/eth0.100/rp_filter": "net/ipv4/conf/eth0.100/rp_filter",
		"net.ipv4.conf.eth0/100.rp_filter": "net/ipv4/conf/eth0.100/rp_filter",
	} {
		if got := procPath(in); got != want {
			t.Errorf("procPath(%q) = %q, want %q", in, got, want)
		}
	}
}

// fakePriv is a PrivilegedSource.
type fakePriv struct {
	p   *Privileged
	err error
}

func (f fakePriv) Privileged(context.Context) (*Privileged, error) { return f.p, f.err }

func TestPrivilegedMerge(t *testing.T) {
	t.Parallel()
	run := suseRunner(t)
	run.err = map[string]error{snapperCmd: errors.New("no permissions"), "/var/lib/rancher/k3s/data/current/bin/containerd --version": errors.New("permission denied")}
	fsys := slMicroFS(t)
	report := &Privileged{
		Version:      PrivilegedVersion,
		Snapshots:    []Snapshot{{Number: 12, Active: true}, {Number: 13, Default: true}},
		Configs:      map[string]DistConfig{"k3s": {Config: map[string]any{"token": "[redacted hmac:0011223344556677]"}}},
		ManagedFiles: []ManagedFile{{Path: "/etc/rancher/k3s/config.yaml", SHA256: "abc", Mode: "0600"}},
		Runtimes:     []Runtime{{Name: "containerd", Binary: "/var/lib/rancher/k3s/data/current/bin/containerd", Version: "v1.7.23-k3s2"}},
		Unavailable:  map[string]string{"rke2 config": "x"},
	}
	inv := New(Sources{Root: fsys, Run: run, Privileged: fakePriv{p: report}}).Inventory(t.Context())
	if run.count("snapper") != 0 || run.count("/var/lib/rancher") != 0 {
		t.Errorf("the agent repeated the helper's work: %v", run.calls)
	}
	if !inv.PendingReboot || len(inv.Snapshots) != 2 || inv.Kubernetes[0].Config["token"] != "[redacted hmac:0011223344556677]" ||
		len(inv.ManagedFiles) != 1 || len(inv.Runtimes) != 1 || inv.Unavailable["rke2 config"] != "x" || inv.Unavailable["snapshots"] != "" {
		t.Errorf("merged inventory = %+v", inv)
	}

	// No helper installed: the agent reads what it may, silently.
	inv = New(Sources{Root: fsys, Run: run, Privileged: fakePriv{err: ErrNoHelper}}).Inventory(t.Context())
	if inv.Unavailable["privileged helper"] != "" || inv.Unavailable["snapshots"] == "" {
		t.Errorf("without a helper: %v", inv.Unavailable)
	}
	// A broken helper is reported, and the agent still reads what it may.
	inv = New(Sources{Root: fsys, Run: suseRunner(t), Privileged: fakePriv{err: errors.New("helper crashed")}}).Inventory(t.Context())
	if inv.Unavailable["privileged helper"] != "helper crashed" || len(inv.Snapshots) != 3 {
		t.Errorf("broken helper: %v, %d snapshots", inv.Unavailable, len(inv.Snapshots))
	}
	// A clean merge leaves no empty unavailable map behind.
	inv = &Inventory{Unavailable: map[string]string{"snapshots": "denied"}}
	mergePrivileged(inv, &Privileged{Snapshots: []Snapshot{}})
	if inv.Unavailable != nil {
		t.Errorf("unavailable = %v", inv.Unavailable)
	}
}

func TestCollectPrivileged(t *testing.T) {
	t.Parallel()
	fsys := slMicroFS(t)
	fsys["etc/snapper/configs/root"] = file("SUBVOLUME=/\n")
	fsys["etc/rancher/rke2/config.yaml.d/50-x.yaml"] = file("token: rke2secret\n") // drop-in only, no config.yaml
	fp := func(string) string { return "[fp]" }
	fsys["etc/rancher/k3s/config.yaml"].Mode = 0o600
	p := CollectPrivileged(t.Context(), Sources{Root: fsys, Run: suseRunner(t)}, Redaction{Fingerprint: fp, NewMAC: func() hash.Hash { return hmac.New(sha256.New, []byte("salt")) }})
	if p.Version != PrivilegedVersion || len(p.Snapshots) != 3 || p.Configs["k3s"].Config["token"] != "[fp]" ||
		p.Configs["rke2"].Config["token"] != "[fp]" || len(p.Runtimes) != 1 || len(p.ManagedFiles) != 5 {
		t.Errorf("privileged = %+v", p)
	}
	for _, f := range p.ManagedFiles {
		private := f.Path == "/etc/rancher/k3s/config.yaml"
		if private && (f.SHA256 != "" || f.Size != 0 || len(f.HMAC) != 32) || !private && (f.HMAC != "" || f.SHA256 == "") {
			t.Errorf("managed file %+v: a root-only file needs a keyed digest and no size; others a plain hash", f)
		}
	}
	none := CollectPrivileged(t.Context(), Sources{Root: fstest.MapFS{}}, Redaction{})
	if none.Snapshots != nil || none.Configs != nil || len(none.ManagedFiles) != 0 {
		t.Errorf("empty host = %+v", none)
	}
}
