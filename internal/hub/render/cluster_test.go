package render

import (
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestClusterItems(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		yaml    string
		want    []string
		skipped []string
	}{
		{
			name: "cilium: DaemonSet image tag and ConfigMap data, in the cni/csi layer",
			yaml: `kind: Global
metadata: {fleet: f}
cni: {type: cilium, version: 1.18.2, config: {enable-ipv6: false, mtu: 1450, routing-mode: native, bpf: {masquerade: true}}}
`,
			want: []string{
				`/ConfigMap/kube-system/cilium-config layer=4 present | data.bpf equal "{\"masquerade\":true}" | data.enable-ipv6 equal "false" | data.mtu equal "1450" | data.routing-mode equal "native"`,
				`apps/DaemonSet/kube-system/cilium layer=4 present | spec.template.spec.containers[name=cilium-agent].image imageTag "1.18.2"`,
			},
		},
		{
			name: "flannel on rke2",
			yaml: "kind: Global\nmetadata: {fleet: f}\nkubernetes: {distribution: rke2}\ncni: {type: flannel}\n",
			want: []string{
				`apps/DaemonSet/kube-flannel/kube-flannel-ds layer=4 present`,
				`node.blueprint.dev/KubernetesDistribution//rke2 nodes=each layer=3 present`,
			},
		},
		{
			name: "flannel inside k3s",
			yaml: "kind: Global\nmetadata: {fleet: f}\nkubernetes: {distribution: k3s}\ncni: {type: flannel, version: 0.26.0}\n",
			want: []string{
				`node.blueprint.dev/KubernetesDistribution//k3s nodes=each layer=3 present`,
			},
			skipped: []string{"cni"},
		},
		{
			name: "longhorn, and a driver Blueprint doesn't know",
			yaml: `kind: Global
metadata: {fleet: f}
csi:
  longhorn: {version: 1.12.0, settings: {default-replica-count: 3}}
  nfs: {version: 4.9.0}
`,
			want: []string{
				`apps/DaemonSet/longhorn-system/longhorn-manager layer=4 present` +
					` | spec.template.spec.containers[name=longhorn-manager].image imageTag "1.12.0" | unchecked csi.longhorn.settings.default-replica-count`,
				`storage.k8s.io/CSIDriver//driver.longhorn.io layer=4 present`,
			},
			skipped: []string{"csi.nfs"},
		},
		{
			name: "charts at release level, and namespaces",
			yaml: `kind: Global
metadata: {fleet: f}
operators:
  charts:
    cert-manager: {repo: https://charts.jetstack.io, chart: cert-manager, version: v1.19.1, namespace: cert-manager, values: {crds: {enabled: true}}}
workloads:
  namespaces: {shop: {}}
  charts:
    shop: {repo: "oci://registry.example/charts/", chart: shop, version: 2.0.0}
`,
			want: []string{
				`/Namespace//shop layer=6 present`,
				`helm.cattle.io/HelmChart/kube-system/cert-manager layer=5 present | spec.chart equal "cert-manager"` +
					` | spec.repo equal "https://charts.jetstack.io" | spec.version equal "v1.19.1" | spec.targetNamespace equal "cert-manager"` +
					` | unchecked operators.charts.cert-manager.values`,
				`helm.cattle.io/HelmChart/kube-system/shop layer=6 present | spec.chart equal "oci://registry.example/charts/shop" | spec.version equal "2.0.0"`,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, skipped := Items(resolve(t, tt.yaml, site))
			if diff := cmp.Diff(tt.want, summaries(got)); diff != "" {
				t.Errorf("items (-want +got):\n%s", diff)
			}
			var froms []string
			for _, s := range skipped {
				froms = append(froms, s.From)
				if s.Reason == "" {
					t.Errorf("%s skipped with no reason", s.From)
				}
			}
			if diff := cmp.Diff(tt.skipped, froms); diff != "" {
				t.Errorf("skipped (-want +got):\n%s", diff)
			}
		})
	}
}
