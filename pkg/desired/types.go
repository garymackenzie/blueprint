package desired

// APIVersion is the apiVersion of every desired-state document (ADR-0021).
const APIVersion = "desired.blueprint.dev/v1alpha1"

// Kind is a document's scope level.
type Kind string

// The four scope levels, most general first (ADR-0020).
const (
	KindGlobal  Kind = "Global"
	KindGroup   Kind = "Group"
	KindSite    Kind = "Site"
	KindCluster Kind = "Cluster"
)

// Doc is one desired-state document: a scope and the sections it sets.
type Doc struct {
	APIVersion string            `json:"apiVersion"`
	Kind       Kind              `json:"kind"`
	Metadata   Metadata          `json:"metadata"`
	Labels     map[string]string `json:"labels,omitempty"`
	// Selector picks a Group's sites by their inventory labels.
	Selector *Selector `json:"selector,omitempty"`
	// Priority orders the Groups that match a site: higher wins.
	Priority int `json:"priority,omitempty"`
	// Locks are paths lower scopes may not change, e.g.
	// "os.sysctls[net.ipv4.ip_forward]".
	Locks []string `json:"locks,omitempty"`
	Spec

	// Source is where the document was parsed from; nil when it wasn't.
	Source *Source `json:"-"`
}

// Metadata names a document's scope (CLAUDE.md invariant 8).
type Metadata struct {
	Fleet string `json:"fleet"`
	// Name is the group, site or cluster name; empty for Global.
	Name string `json:"name,omitempty"`
	// Site is the cluster's site; Cluster documents only.
	Site string `json:"site,omitempty"`
}

// Selector is a label selector on site labels.
type Selector struct {
	MatchLabels      map[string]string `json:"matchLabels,omitempty"`
	MatchExpressions []Requirement     `json:"matchExpressions,omitempty"`
}

// Requirement is one selector expression.
type Requirement struct {
	Key      string   `json:"key"`
	Operator Operator `json:"operator"`
	Values   []string `json:"values,omitempty"`
}

// Operator is a selector expression's operator.
type Operator string

// Selector operators.
const (
	OpIn           Operator = "In"
	OpNotIn        Operator = "NotIn"
	OpExists       Operator = "Exists"
	OpDoesNotExist Operator = "DoesNotExist"
)

// Spec holds the sections, one per layer, plus invariants. Every
// collection is a map keyed by a natural key so scopes merge by key.
type Spec struct {
	// Firmware baselines keyed by "vendor/model" as the node reports it.
	Firmware   map[string]*FirmwareBaseline `json:"firmware,omitempty"`
	OS         *OS                          `json:"os,omitempty"`
	Kubernetes *Kubernetes                  `json:"kubernetes,omitempty"`
	CNI        *CNI                         `json:"cni,omitempty"`
	// CSI drivers keyed by name, e.g. "longhorn".
	CSI        map[string]*CSIDriver `json:"csi,omitempty"`
	Operators  *Apps                 `json:"operators,omitempty"`
	Workloads  *Apps                 `json:"workloads,omitempty"`
	Invariants map[string]*Invariant `json:"invariants,omitempty"`
}

// FirmwareBaseline is the firmware and BIOS baseline for one hardware model.
type FirmwareBaseline struct {
	Remove     bool                          `json:"remove,omitempty"`
	Components map[string]*FirmwareComponent `json:"components,omitempty"`
	BIOS       *BIOS                         `json:"bios,omitempty"`
}

// FirmwareComponent is a firmware version baseline for the components of
// one class (bios, bmc, nic, ...), optionally narrowed by name.
type FirmwareComponent struct {
	Remove bool   `json:"remove,omitempty"`
	Class  string `json:"class,omitempty"`
	// Match is a glob on the reported component name; empty matches all.
	Match string `json:"match,omitempty"`
	// Version is the exact version; Versions a list of accepted ones.
	Version  string   `json:"version,omitempty"`
	Versions []string `json:"versions,omitempty"`
}

// BIOS is the BIOS settings baseline.
type BIOS struct {
	SecureBoot     *bool           `json:"secureBoot,omitempty"`
	BootMode       string          `json:"bootMode,omitempty"`
	Virtualization *Virtualization `json:"virtualization,omitempty"`
	// PowerProfile is the normalized profile the agent reports.
	PowerProfile string `json:"powerProfile,omitempty"`
	// Attributes are raw vendor attributes (allowlisted by the agent).
	Attributes map[string]any `json:"attributes,omitempty"`
}

// Virtualization is CPU virtualisation, IOMMU and SR-IOV.
type Virtualization struct {
	CPU   *bool `json:"cpu,omitempty"`
	IOMMU *bool `json:"iommu,omitempty"`
	SRIOV *bool `json:"sriov,omitempty"`
}

// OS is the host OS section.
type OS struct {
	Release  *Release            `json:"release,omitempty"`
	Kernel   *Kernel             `json:"kernel,omitempty"`
	Packages map[string]*Package `json:"packages,omitempty"`
	Sysctls  map[string]*Sysctl  `json:"sysctls,omitempty"`
	Units    map[string]*Unit    `json:"units,omitempty"`
	// Files are managed files keyed by absolute path (world-readable only,
	// ADR-0020).
	Files map[string]*File `json:"files,omitempty"`
}

// Release is the OS release from /etc/os-release.
type Release struct {
	ID        string `json:"id,omitempty"`
	VersionID string `json:"versionId,omitempty"`
}

// Kernel holds boot command-line arguments that must be present.
type Kernel struct {
	Args []string `json:"args,omitempty"`
}

// Ensure says whether an item must exist.
type Ensure string

// Ensure values; empty means present.
const (
	EnsurePresent Ensure = "present"
	EnsureAbsent  Ensure = "absent"
)

// Package is an OS package.
type Package struct {
	Remove bool   `json:"remove,omitempty"`
	Ensure Ensure `json:"ensure,omitempty"`
	// Version is an exact version or ">= version"; empty is any version.
	Version string `json:"version,omitempty"`
}

// Sysctl is a kernel parameter's value.
type Sysctl struct {
	Remove bool   `json:"remove,omitempty"`
	Value  string `json:"value,omitempty"`
}

// Unit is a systemd unit's state.
type Unit struct {
	Remove  bool  `json:"remove,omitempty"`
	Enabled *bool `json:"enabled,omitempty"`
	Active  *bool `json:"active,omitempty"`
}

// File is a managed file, compared by hash.
type File struct {
	Remove bool   `json:"remove,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

// Kubernetes is the Kubernetes distribution section.
type Kubernetes struct {
	Distribution string `json:"distribution,omitempty"`
	Version      string `json:"version,omitempty"`
	// Config is the distribution's config.yaml settings.
	Config map[string]any `json:"config,omitempty"`
}

// CNI is the network plugin section.
type CNI struct {
	Type    string `json:"type,omitempty"`
	Version string `json:"version,omitempty"`
	// Config is the plugin's ConfigMap data.
	Config map[string]any `json:"config,omitempty"`
}

// CSIDriver is a storage driver.
type CSIDriver struct {
	Remove   bool           `json:"remove,omitempty"`
	Version  string         `json:"version,omitempty"`
	Settings map[string]any `json:"settings,omitempty"`
}

// Apps is the operators or workloads section: Helm charts and manifests.
type Apps struct {
	// Charts are keyed by release name.
	Charts map[string]*Chart `json:"charts,omitempty"`
	// Manifests are keyed by an ID chosen by the author.
	Manifests map[string]*Manifest `json:"manifests,omitempty"`
	// Namespaces keyed by name.
	Namespaces map[string]*Namespace `json:"namespaces,omitempty"`
}

// Chart is a Helm release.
type Chart struct {
	Remove    bool           `json:"remove,omitempty"`
	Repo      string         `json:"repo,omitempty"`
	Chart     string         `json:"chart,omitempty"`
	Version   string         `json:"version,omitempty"`
	Namespace string         `json:"namespace,omitempty"`
	Values    map[string]any `json:"values,omitempty"`
}

// Manifest is one Kubernetes object.
type Manifest struct {
	Remove   bool           `json:"remove,omitempty"`
	Manifest map[string]any `json:"manifest,omitempty"`
	// Ignore lists field paths (e.g. "spec.replicas") not compared.
	Ignore []string `json:"ignore,omitempty"`
}

// Namespace marks a namespace; Exclusive makes any object in it that no
// entry describes drift (ADR-0020).
type Namespace struct {
	Remove    bool  `json:"remove,omitempty"`
	Exclusive *bool `json:"exclusive,omitempty"`
}

// Invariant enables a named rule from the invariant library (#32,
// ADR-0025).
type Invariant struct {
	Remove bool `json:"remove,omitempty"`
	// Severity overrides the rule's default severity (Severities).
	Severity string         `json:"severity,omitempty"`
	Params   map[string]any `json:"params,omitempty"`
}

// Layer is a drift layer. Values equal the agent protocol's Layer enum.
type Layer int32

// Layers, bottom-up (PLAN §3.5).
const (
	LayerUnspecified Layer = 0
	LayerFirmware    Layer = 1
	LayerOS          Layer = 2
	LayerKubernetes  Layer = 3
	LayerCNICSI      Layer = 4
	LayerOperators   Layer = 5
	LayerWorkloads   Layer = 6
)

// SectionLayer is the drift layer of a top-level section ("firmware",
// "os", ...): drift is attributed to the section that set the value, not
// to the layer the agent reported it under (ADR-0020). Invariants and
// unknown names are LayerUnspecified.
func SectionLayer(section string) Layer {
	switch section {
	case "firmware":
		return LayerFirmware
	case "os":
		return LayerOS
	case "kubernetes":
		return LayerKubernetes
	case "cni", "csi":
		return LayerCNICSI
	case "operators":
		return LayerOperators
	case "workloads":
		return LayerWorkloads
	}
	return LayerUnspecified
}
