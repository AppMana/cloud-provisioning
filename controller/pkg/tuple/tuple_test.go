package tuple

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/appmana/cloud-provisioning/controller/pkg/cni"
	"github.com/appmana/cloud-provisioning/controller/pkg/cni/site"
	"github.com/appmana/cloud-provisioning/controller/pkg/platform"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func sampleWindowsOptions() WindowsBGPOptions {
	return WindowsBGPOptions{
		NodeImage:               "ghcr.io/appmana/node@sha256:" + strings.Repeat("a", 64),
		APIHost:                 "192.168.10.10",
		APIPort:                 "6443",
		ServiceCIDR:             "10.96.0.0/12",
		DNSAddress:              "10.96.0.10",
		AutodetectionMethod:     "cidr=192.168.10.0/24",
		IPv6AutodetectionMethod: "cidr=fd5a:8000:1::/64",
		MTU:                     1500,
		ExcludeCloudWorkers:     true,
		ExcludeNativeCNIs:       []string{"aws-vpc"},
	}
}

func TestParseAndValidatePlatformTuples(t *testing.T) {
	valid := []struct {
		raw       string
		wantCanon string
		wantCNI   string
		wantOS    string
		wantCloud string
	}{
		{"k0s + calico,bgp + aws", "k0s + calico,bgp + aws", "calico", "mixed", "aws-vpc"},
		{"k0s+calico,bird,windows+aws,aws-vpc", "k0s + calico,bgp,windows + aws", "calico", "windows", "aws-vpc"},
		{"k0s + calico,bgp + aws,site", "k0s + calico,bgp + aws,site", "calico", "mixed", "site"},
		{"k0s + cilium,linux + aws", "k0s + cilium,linux + aws", "cilium", "linux", "aws-vpc"},
	}
	for _, tc := range valid {
		got, err := Parse(tc.raw)
		if err != nil {
			t.Fatalf("Parse(%q) unexpected error: %v", tc.raw, err)
		}
		if got.String() != tc.wantCanon || got.CNI != tc.wantCNI || got.GuestOS != tc.wantOS || got.CloudCNI != tc.wantCloud {
			t.Fatalf("Parse(%q) = %+v (%q), want canon=%q cni=%q os=%q cloud=%q", tc.raw, got, got.String(), tc.wantCanon, tc.wantCNI, tc.wantOS, tc.wantCloud)
		}
	}

	invalid := []string{
		"k0s + calico",
		"k0s + calico,vxlan + aws",
		"k0s + cilium + aws",                  // mixed includes windows, cilium does not support windows
		"kubeadm + calico,bgp,windows + aws",  // windows requires k0s
		"k0s + flannel,windows + aws,site",    // flannel does not support windows
		"k0s + calico,bgp + docker,aws-vpc",   // aws-vpc requires aws provider
		"unknown + calico,bgp + aws",
	}
	for _, raw := range invalid {
		if got, err := Parse(raw); err == nil {
			t.Fatalf("Parse(%q) succeeded with %+v, want error", raw, got)
		}
	}
}

func TestRenderWindowsBGPAndK0sNetwork(t *testing.T) {
	opts := sampleWindowsOptions()
	plan, err := NewPlan(opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Objects()) != 3 {
		t.Fatalf("expected 3 objects, got %d", len(plan.Objects()))
	}
	manifestStr := string(plan.Manifest())
	for _, want := range []string{
		`"name":"calico-windows-config-actual"`,
		`"CALICO_NETWORKING_BACKEND":"windows-bgp"`,
		`"CALICO_DSR_DISABLE":"true"`,
		`"CNI_MTU":"1500"`,
		`"FELIX_IPINIPMTU":"1500"`,
		`"strictAffinity":true`,
		`"autoAllocateBlocks":true`,
		`Test-CalicoBGPNodeReady`,
		`"cloud-provisioning.appmana.com/role"`,
		`"cloud-provisioning.appmana.com/cni"`,
	} {
		if !strings.Contains(manifestStr, want) {
			t.Fatalf("rendered manifest missing %s", want)
		}
	}

	netSpec, err := K0sCalicoNetwork(K0sNetworkOptions{
		MTU:                     1500,
		AutodetectionMethod:     "cidr=192.168.10.0/24",
		IPv6AutodetectionMethod: "cidr=fd5a:8000:1::/64",
		PodCIDR:                 "10.244.0.0/16",
		ServiceCIDR:             "10.96.0.0/12",
		IPv6PodCIDR:             "fd00:10:244::/56",
		IPv6ServiceCIDR:         "fd00:10:96::/108",
	})
	if err != nil {
		t.Fatal(err)
	}
	rawCfg, err := json.Marshal(map[string]interface{}{"spec": netSpec})
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateK0sCalicoConfig(rawCfg); err != nil {
		t.Fatalf("ValidateK0sCalicoConfig failed on rendered spec: %v", err)
	}
}

func loadCapturedCluster(t *testing.T) client.Client {
	t.Helper()
	dir := filepath.Join("..", "cni", "testdata", "k0s-v1.36.4-calico-v3.32.1-bird-dualstack")
	sc := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(sc)
	for _, kind := range []string{"IPPool", "BlockAffinity", "IPAMBlock", "BGPPeer", "BGPConfiguration", "IPAMConfig"} {
		gvk := schema.GroupVersionKind{Group: "crd.projectcalico.org", Version: "v1", Kind: kind}
		sc.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		sc.AddKnownTypeWithName(gvk.GroupVersion().WithKind(kind+"List"), &unstructured.UnstructuredList{})
	}
	var objs []client.Object

	var ds appsv1.DaemonSet
	mustUnmarshalFile(t, filepath.Join(dir, "calico-node.json"), &ds)
	objs = append(objs, &ds)

	var nodes corev1.NodeList
	mustUnmarshalFile(t, filepath.Join(dir, "nodes.json"), &nodes)
	for i := range nodes.Items {
		objs = append(objs, &nodes.Items[i])
	}

	for _, file := range []string{"ippools.json", "blocks.json"} {
		list := &unstructured.UnstructuredList{}
		mustUnmarshalFile(t, filepath.Join(dir, file), list)
		for i := range list.Items {
			objs = append(objs, &list.Items[i])
		}
	}
	return fake.NewClientBuilder().WithScheme(sc).WithObjects(objs...).Build()
}

func mustUnmarshalFile(t *testing.T, path string, into any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func setLinuxCalicoMTU(t *testing.T, ctx context.Context, c client.Client, cniMTU, felixMTU int) {
	t.Helper()
	var ds appsv1.DaemonSet
	if err := c.Get(ctx, types.NamespacedName{Namespace: "kube-system", Name: "calico-node"}, &ds); err != nil {
		t.Fatal(err)
	}
	for i := range ds.Spec.Template.Spec.InitContainers {
		for j := range ds.Spec.Template.Spec.InitContainers[i].Env {
			env := &ds.Spec.Template.Spec.InitContainers[i].Env[j]
			if env.Name == "CNI_NETWORK_CONFIG" {
				env.Value = strings.ReplaceAll(env.Value, `"mtu": 1450`, `"mtu": `+itoa(cniMTU))
				env.Value = strings.ReplaceAll(env.Value, `"mtu": 1500`, `"mtu": `+itoa(cniMTU))
				env.Value = strings.ReplaceAll(env.Value, `"mtu": 1420`, `"mtu": `+itoa(cniMTU))
			}
		}
	}
	for i := range ds.Spec.Template.Spec.Containers {
		if ds.Spec.Template.Spec.Containers[i].Name != "calico-node" {
			continue
		}
		for j := range ds.Spec.Template.Spec.Containers[i].Env {
			env := &ds.Spec.Template.Spec.Containers[i].Env[j]
			switch env.Name {
			case "FELIX_IPINIPMTU", "FELIX_VXLANMTU", "FELIX_WIREGUARDMTU":
				env.Value = itoa(felixMTU)
			}
		}
	}
	if err := c.Update(ctx, &ds); err != nil {
		t.Fatal(err)
	}
}

func itoa(v int) string {
	return json.Number(strings.TrimSpace(string(mustJSON(v)))).String()
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func byName(results []CheckResult) map[string]CheckResult {
	m := map[string]CheckResult{}
	for _, r := range results {
		m[r.Name] = r
	}
	return m
}

func TestEvaluateCatchesMTUDriftMissingWindowsBGPAndKonnectivityEgress(t *testing.T) {
	ctx := context.Background()
	c := loadCapturedCluster(t)

	// 1. Captured cluster has CNI_NETWORK_CONFIG mtu=1450 and FELIX_IPINIPMTU=1500.
	// Evaluate with RequireWindowsBGP=true must catch both calico-mtu drift and missing windows-bgp.
	results, err := Evaluate(ctx, c, CheckOptions{
		Tuple:             "k0s + calico,bgp + aws",
		RequireDualStack:  true,
		RequireWindowsBGP: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := byName(results)
	if !got["tuple"].Pass || !got["network"].Pass || !got["dual-stack"].Pass {
		t.Fatalf("expected tuple/network/dual-stack to pass: %+v", got)
	}
	if got["calico-mtu"].Pass || !strings.Contains(got["calico-mtu"].Detail, "disagrees with FELIX_IPINIPMTU=1500") {
		t.Fatalf("expected calico-mtu to catch 1450 vs 1500 drift, got: %+v", got["calico-mtu"])
	}
	if got["windows-bgp"].Pass {
		t.Fatalf("expected windows-bgp to fail before WindowsBGP resources are installed: %+v", got["windows-bgp"])
	}

	// 2. Add konnectivity-agent without konnectivity-agent-default-route-linux:
	// k0s-windows-egress must fail.
	if err := c.Create(ctx, &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "konnectivity-agent"},
	}); err != nil {
		t.Fatal(err)
	}
	results, err = Evaluate(ctx, c, CheckOptions{
		Tuple:             "k0s + calico,bgp + aws",
		RequireDualStack:  true,
		RequireWindowsBGP: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	got = byName(results)
	if got["k0s-windows-egress"].Pass {
		t.Fatalf("expected k0s-windows-egress to fail when konnectivity-agent-default-route-linux is missing: %+v", got["k0s-windows-egress"])
	}

	// 3. Fix Linux Calico MTU to 1500, install rendered WindowsBGP objects, and
	// create konnectivity-agent-default-route-linux: all checks pass for k0s + calico,bgp + aws!
	setLinuxCalicoMTU(t, ctx, c, 1500, 1500)
	objs, err := WindowsBGP(sampleWindowsOptions())
	if err != nil {
		t.Fatal(err)
	}
	for _, obj := range objs {
		if err := c.Create(ctx, obj.(client.Object)); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Create(ctx, &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "konnectivity-agent-default-route-linux"},
	}); err != nil {
		t.Fatal(err)
	}

	results, err = Evaluate(ctx, c, CheckOptions{
		Tuple:             "k0s + calico,bgp + aws",
		RequireDualStack:  true,
		RequireWindowsBGP: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !Passed(results) {
		t.Fatalf("expected all tuple checks to pass after remediation, got: %+v", results)
	}

	// 4. Verify VerifyClaimEnvironment succeeds for both Linux and Windows AWS VPC claims.
	detected, err := cni.Detect(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	ex := &site.Excluder{Client: c, Reader: c, Native: []string{"aws-vpc"}, Now: time.Now}
	targets, err := ex.Targets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := range targets {
		if err := ex.Ensure(ctx, &targets[i]); err != nil {
			t.Fatal(err)
		}
	}
	for _, osName := range []string{"linux", "windows"} {
		class := platform.Class{OS: osName, CNI: "aws-vpc"}
		if err := VerifyClaimEnvironment(ctx, c, "k0s", detected, class, ex); err != nil {
			t.Fatalf("VerifyClaimEnvironment(%s) failed: %v", osName, err)
		}
	}
}

func TestEvaluateCatchesAutodetectionWindowsBGPAndPeerPitfalls(t *testing.T) {
	ctx := context.Background()
	c := loadCapturedCluster(t)
	setLinuxCalicoMTU(t, ctx, c, 1420, 1420)

	// 1. Overwrite IP_AUTODETECTION_METHOD on calico-node to overlap TunnelIPv4 (10.100.0.0/24).
	var linuxDS appsv1.DaemonSet
	if err := c.Get(ctx, types.NamespacedName{Namespace: "kube-system", Name: "calico-node"}, &linuxDS); err != nil {
		t.Fatal(err)
	}
	for i := range linuxDS.Spec.Template.Spec.Containers {
		if linuxDS.Spec.Template.Spec.Containers[i].Name != "calico-node" {
			continue
		}
		for j := range linuxDS.Spec.Template.Spec.Containers[i].Env {
			if linuxDS.Spec.Template.Spec.Containers[i].Env[j].Name == "IP_AUTODETECTION_METHOD" {
				linuxDS.Spec.Template.Spec.Containers[i].Env[j].Value = "cidr=10.100.0.0/16"
			}
		}
	}
	if err := c.Update(ctx, &linuxDS); err != nil {
		t.Fatal(err)
	}
	results, err := Evaluate(ctx, c, CheckOptions{Tuple: "k0s + calico,bgp + aws"})
	if err != nil {
		t.Fatal(err)
	}
	got := byName(results)
	if got["calico-autodetection"].Pass || !strings.Contains(got["calico-autodetection"].Detail, "overlaps tunnel subnet") {
		t.Fatalf("expected calico-autodetection overlap failure, got: %+v", got["calico-autodetection"])
	}

	// 2. Restore IP_AUTODETECTION_METHOD, add a BGPPeer without !has(cloud-provisioning.appmana.com/role),
	// and check that cloudCNI=site rejects it while cloudCNI=aws-vpc allows it (unless StrictBGPPeerScope=true).
	for i := range linuxDS.Spec.Template.Spec.Containers {
		if linuxDS.Spec.Template.Spec.Containers[i].Name != "calico-node" {
			continue
		}
		for j := range linuxDS.Spec.Template.Spec.Containers[i].Env {
			if linuxDS.Spec.Template.Spec.Containers[i].Env[j].Name == "IP_AUTODETECTION_METHOD" {
				linuxDS.Spec.Template.Spec.Containers[i].Env[j].Value = "cidr=192.168.10.0/24"
			}
		}
	}
	if err := c.Update(ctx, &linuxDS); err != nil {
		t.Fatal(err)
	}
	peer := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "crd.projectcalico.org/v1",
		"kind":       "BGPPeer",
		"metadata":   map[string]interface{}{"name": "vyos-ipv4"},
		"spec":       map[string]interface{}{"peerIP": "192.168.10.1", "asNumber": int64(65000)},
	}}
	if err := c.Create(ctx, peer); err != nil {
		t.Fatal(err)
	}
	siteRes, err := Evaluate(ctx, c, CheckOptions{Tuple: "k0s + calico,bgp + aws,site"})
	if err != nil {
		t.Fatal(err)
	}
	if byName(siteRes)["bgp-peers"].Pass {
		t.Fatalf("expected bgp-peers to fail for cloudCNI=site with unscoped BGPPeer: %+v", byName(siteRes)["bgp-peers"])
	}
	awsVPCRes, err := Evaluate(ctx, c, CheckOptions{Tuple: "k0s + calico,bgp + aws"})
	if err != nil {
		t.Fatal(err)
	}
	if !byName(awsVPCRes)["bgp-peers"].Pass {
		t.Fatalf("expected bgp-peers to pass for cloudCNI=aws-vpc when StrictBGPPeerScope=false: %+v", byName(awsVPCRes)["bgp-peers"])
	}

	// 3. Install WindowsBGP objects and corrupt calico-windows-config-actual (missing IP=autodetect)
	// and verify windows-bgp catches it.
	winOpts := sampleWindowsOptions()
	winOpts.MTU = 1420
	objs, err := WindowsBGP(winOpts)
	if err != nil {
		t.Fatal(err)
	}
	cm := objs[0].(*corev1.ConfigMap)
	delete(cm.Data, "IP")
	for _, obj := range objs {
		if err := c.Create(ctx, obj.(client.Object)); err != nil {
			t.Fatal(err)
		}
	}
	winRes, err := Evaluate(ctx, c, CheckOptions{Tuple: "k0s + calico,bgp + aws", RequireWindowsBGP: true})
	if err != nil {
		t.Fatal(err)
	}
	if byName(winRes)["windows-bgp"].Pass || !strings.Contains(byName(winRes)["windows-bgp"].Detail, "IP=") {
		t.Fatalf("expected windows-bgp to catch missing IP=autodetect, got: %+v", byName(winRes)["windows-bgp"])
	}

	// 4. Reintroduce the 1450 vs 1500 MTU mismatch on calico-node, then run
	// ReconcileCalicoSite (shared by cmd/platform-tuple --mode=fix and site.Excluder.Ensure)
	// and verify both Linux Calico MTU and Windows BGP ConfigMap are healed automatically.
	setLinuxCalicoMTU(t, ctx, c, 1450, 1500)
	report, err := ReconcileCalicoSite(ctx, c, c, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !report.LinuxDaemonSetPatched || !report.WindowsConfigPatched || report.EffectiveMTU != 1500 {
		t.Fatalf("expected ReconcileCalicoSite to heal MTU to 1500, got: %+v", report)
	}
	healedRes, err := Evaluate(ctx, c, CheckOptions{Tuple: "k0s + calico,bgp + aws", RequireWindowsBGP: true})
	if err != nil {
		t.Fatal(err)
	}
	if !byName(healedRes)["calico-mtu"].Pass || !byName(healedRes)["windows-bgp"].Pass {
		t.Fatalf("expected calico-mtu and windows-bgp to pass after ReconcileCalicoSite, got: calico-mtu=%+v windows-bgp=%+v",
			byName(healedRes)["calico-mtu"], byName(healedRes)["windows-bgp"])
	}
}

func TestEvaluateConfigurationAndEnvironmentWarnings(t *testing.T) {
	ctx := context.Background()

	k0sCfg := []byte(`
apiVersion: k0sctl.k0sproject.io/v1beta1
kind: Cluster
spec:
  hosts:
  - role: controller+worker
    hooks:
      apply:
        before:
        - ip link add vip0 type dummy && ip addr add 192.168.10.254/32 dev vip0
        - ip link set dev roce0 mtu 4200
  k0s:
    config:
      spec:
        controllerManager:
          extraArgs:
            allocate-node-cidrs: "false"
        network:
          provider: calico
          calico:
            mode: bird
            overlay: Never
            mtu: 1500
            envVars:
              IP_AUTODETECTION_METHOD: cidr=192.168.10.0/24
              FELIX_IPINIPMTU: "1500"
              FELIX_VXLANMTU: "1500"
              FELIX_WIREGUARDMTU: "1500"
`)
	valuesYAML := []byte(`
dialerBinary:
  version: "latest"
  arm64:
    url: "https://example.com/wg-dialer-linux-arm64"
    sha256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
windowsBootstrap:
  tunnelSHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
`)
	manifestsYAML := []byte(`
apiVersion: cloud-provisioning.appmana.com/v1alpha1
kind: ProvisionedNodeClass
metadata:
  name: ap-east-1-edge
spec:
  os: linux
  cni: aws-vpc
  region: ap-east-1
  instanceType: t4g.small
  rootVolumeGiB: 12
---
apiVersion: crd.projectcalico.org/v1
kind: BGPPeer
metadata:
  name: vyos-peer
spec:
  peerIP: 192.168.10.1
  asNumber: 65000
  nodeSelector: kubernetes.io/os == 'linux'
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: edge-proxy
  namespace: default
spec:
  strategy:
    type: RollingUpdate
  template:
    spec:
      nodeSelector:
        cloud-provisioning.appmana.com/role: cloud-worker
      containers:
      - name: proxy
        image: envoyproxy/envoy:v1.31.0
        ports:
        - containerPort: 443
          hostPort: 443
`)

	results, err := Evaluate(ctx, nil, CheckOptions{
		Tuple:         "k0s + calico,bgp + aws",
		K0sConfig:     k0sCfg,
		ValuesYAML:    valuesYAML,
		ManifestsYAML: [][]byte{manifestsYAML},
		TunnelMTU:     1420,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !Passed(results) {
		t.Fatalf("expected configuration checks with warnings to pass, got: %+v", results)
	}
	got := byName(results)
	for _, checkName := range []string{"k0s-config", "helm-values", "manifests"} {
		if got[checkName].EffectiveStatus() != "WARN" || len(got[checkName].Warnings) == 0 {
			t.Fatalf("expected %s to emit WARN with warnings, got: %+v", checkName, got[checkName])
		}
	}
	allWarnings := strings.Join(Warnings(results), "\n")
	for _, wantSubstr := range []string{
		"vip0",
		"RoCE jumbo MTU",
		"exceeds WireGuard tunnel MTU=1420",
		"hardcoded dialer binary overrides",
		"AWS opt-in region ap-east-1",
		"rootVolumeGiB=12",
		"BGPPeer vyos-peer",
		"Deployment default/edge-proxy targets cloud-worker with hostPort [443]",
	} {
		if !strings.Contains(allWarnings, wantSubstr) {
			t.Fatalf("expected warning containing %q in:\n%s", wantSubstr, allWarnings)
		}
	}
	report := FormatReport(results)
	if !strings.Contains(report, "WARN") || !strings.Contains(report, "warning:") {
		t.Fatalf("expected FormatReport to include WARN and warning lines, got:\n%s", report)
	}

	// Verify Windows on ARM64 instance fails manifests check.
	badManifest := []byte(`
apiVersion: cloud-provisioning.appmana.com/v1alpha1
kind: ProvisionedNodeClass
metadata:
  name: bad-win
spec:
  os: windows
  instanceType: t4g.medium
`)
	badRes, err := Evaluate(ctx, nil, CheckOptions{
		Tuple:         "k0s + calico,bgp + aws",
		ManifestsYAML: [][]byte{badManifest},
	})
	if err != nil {
		t.Fatal(err)
	}
	if Passed(badRes) || byName(badRes)["manifests"].Pass {
		t.Fatalf("expected Windows on ARM64 ProvisionedNodeClass to fail manifests check: %+v", badRes)
	}
}

func TestEvaluate_TailscaleAndRemoteManagementSafeguards(t *testing.T) {
	ctx := context.Background()

	links := "1: lo: <LOOPBACK,UP,LOWER_UP> mtu 65536\n11: tailscale0: <POINTOPOINT,MULTICAST,NOARP,UP,LOWER_UP> mtu 1280\n"
	rulesWithCalicoOnlyV4 := "0:\tfrom all lookup local\n5210:\tfrom all fwmark 0x80000/0xff0000 lookup main\n5270:\tfrom all lookup 52\n9999:\tfrom all fwmark 0x20000/0xff0000 lookup 51\n"
	rulesWithBypassV4 := "0:\tfrom all lookup local\n5200:\tfrom all to 100.64.0.0/10 lookup 52\n5210:\tfrom all fwmark 0x80000/0xff0000 lookup main\n5270:\tfrom all lookup 52\n9999:\tfrom all fwmark 0x20000/0xff0000 lookup 51\n"
	rulesWithBypassV6 := "0:\tfrom all lookup local\n5200:\tfrom all to fd7a:115c:a1e0::/48 lookup 52\n5210:\tfrom all fwmark 0x80000/0xff0000 lookup main\n5270:\tfrom all lookup 52\n9999:\tfrom all fwmark 0x20000/0xff0000 lookup 51\n"

	stMissing := ParseTailscaleRuleStatus(links, rulesWithCalicoOnlyV4, rulesWithCalicoOnlyV4)
	if !stMissing.MissingV4() || !stMissing.MissingV6() {
		t.Fatalf("expected MissingV4 and MissingV6 to be true, got: %+v", stMissing)
	}
	stOK := ParseTailscaleRuleStatus(links, rulesWithBypassV4, rulesWithBypassV6)
	if stOK.MissingV4() || stOK.MissingV6() {
		t.Fatalf("expected MissingV4 and MissingV6 to be false when priority 5200 rules are present, got: %+v", stOK)
	}

	cpNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "cp-1",
			Labels: map[string]string{
				"node-role.kubernetes.io/control-plane": "true",
			},
			Annotations: map[string]string{
				"projectcalico.org/IPv4Address": "10.19.3.10/24",
				"projectcalico.org/IPv6Address": "fd8f:cf26:522a:0:e2fa:1dff:fe00:1234/64",
			},
		},
		Spec: corev1.NodeSpec{
			PodCIDR:  "10.244.0.0/24",
			PodCIDRs: []string{"10.244.0.0/24", "fd00:10:244::/112"},
		},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
			},
			Addresses: []corev1.NodeAddress{
				{Type: corev1.NodeInternalIP, Address: "10.19.3.10"},
				{Type: corev1.NodeInternalIP, Address: "fd8f:cf26:522a::10"},
			},
		},
	}
	calicoDS := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: "calico-node", Namespace: "kube-system"},
		Spec: appsv1.DaemonSetSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name: "calico-node",
							Env: []corev1.EnvVar{
								{Name: "IP_AUTODETECTION_METHOD", Value: "can-reach=10.19.3.1"},
								{Name: "IP6_AUTODETECTION_METHOD", Value: "cidr=fd8f:cf26:522a::/64"},
							},
						},
					},
				},
			},
		},
		Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: 1, NumberReady: 1},
	}
	sc := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(sc)
	cl := fake.NewClientBuilder().WithScheme(sc).WithObjects(cpNode, calicoDS).Build()

	results, err := Evaluate(ctx, cl, CheckOptions{
		Tuple:      "k0s + calico,bgp + aws,site",
		ValuesYAML: []byte("tunnel:\n  endpoints: workers\n"),
		TunnelIPv4: "100.64.10.0/24",
		NodeTailscaleRules: map[string]TailscaleRuleStatus{
			"cp-1": stMissing,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := byName(results)
	if got["tailscale-routing"].EffectiveStatus() != "WARN" {
		t.Fatalf("expected tailscale-routing to emit WARN when priority 5200 rules are missing, got: %+v", got["tailscale-routing"])
	}
	if got["calico-autodetection"].EffectiveStatus() != "WARN" {
		t.Fatalf("expected calico-autodetection to emit WARN when projectcalico.org/IPv6Address differs from NodeInternalIP, got: %+v", got["calico-autodetection"])
	}
	if got["tunnel-ranges"].Pass {
		t.Fatalf("expected tunnel-ranges to fail when TunnelIPv4 overlaps Tailscale 100.64.0.0/10, got: %+v", got["tunnel-ranges"])
	}
	if got["endpoint-candidates"].Pass {
		t.Fatalf("expected endpoint-candidates to fail on control-plane-only cluster when tunnel.endpoints=workers, got: %+v", got["endpoint-candidates"])
	}

	// Verify that when ValuesYAML is omitted on a control-plane-only cluster, endpoint-candidates warns.
	resultsWarn, err := Evaluate(ctx, cl, CheckOptions{
		Tuple:      "k0s + calico,bgp + aws,site",
		TunnelIPv4: "10.100.0.0/24",
		NodeTailscaleRules: map[string]TailscaleRuleStatus{
			"cp-1": stOK,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	gotWarn := byName(resultsWarn)
	if !gotWarn["endpoint-candidates"].Pass || gotWarn["endpoint-candidates"].EffectiveStatus() != "WARN" {
		t.Fatalf("expected endpoint-candidates to pass with warning on control-plane-only cluster when ValuesYAML is omitted, got: %+v", gotWarn["endpoint-candidates"])
	}

	// Now verify that with tunnel.endpoints=all, non-overlapping tunnel CIDR, and restored Tailscale rules, all checks pass.
	resultsOK, err := Evaluate(ctx, cl, CheckOptions{
		Tuple:      "k0s + calico,bgp + aws,site",
		ValuesYAML: []byte("tunnel:\n  endpoints: all\n"),
		TunnelIPv4: "10.100.0.0/24",
		NodeTailscaleRules: map[string]TailscaleRuleStatus{
			"cp-1": stOK,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	gotOK := byName(resultsOK)
	if !gotOK["tailscale-routing"].Pass || len(gotOK["tailscale-routing"].Warnings) != 0 {
		t.Fatalf("expected tailscale-routing to pass cleanly, got: %+v", gotOK["tailscale-routing"])
	}
	if !gotOK["tunnel-ranges"].Pass {
		t.Fatalf("expected tunnel-ranges to pass, got: %+v", gotOK["tunnel-ranges"])
	}
	if !gotOK["endpoint-candidates"].Pass || gotOK["endpoint-candidates"].EffectiveStatus() != "PASS" {
		t.Fatalf("expected endpoint-candidates to pass cleanly when tunnel.endpoints=all is explicitly set, got: %+v", gotOK["endpoint-candidates"])
	}
}

func TestReconcileCalicoIPv6AutodetectionAndEnsureWindowsBGPResources(t *testing.T) {
	ctx := context.Background()
	node1 := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "site-1",
			Annotations: map[string]string{
				"projectcalico.org/IPv4Address": "10.10.0.10/24",
				"projectcalico.org/IPv6Address": "fd00:10:10:0:aaaa:bbbb:cccc:dddd/64",
			},
		},
		Status: corev1.NodeStatus{
			Addresses: []corev1.NodeAddress{
				{Type: corev1.NodeInternalIP, Address: "10.10.0.10"},
				{Type: corev1.NodeInternalIP, Address: "fd00:10:10::1"},
			},
		},
	}
	calicoDS := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: "calico-node", Namespace: "kube-system"},
		Spec: appsv1.DaemonSetSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{
						{
							Name: "install-cni",
							Env: []corev1.EnvVar{
								{Name: "CNI_NETWORK_CONFIG", Value: `{"plugins":[{"type":"calico","mtu": 1450}]}`},
							},
						},
					},
					Containers: []corev1.Container{
						{
							Name: "calico-node",
							Env: []corev1.EnvVar{
								{Name: "IP_AUTODETECTION_METHOD", Value: "cidr=10.10.0.0/24"},
								{Name: "IP6_AUTODETECTION_METHOD", Value: "cidr=fd00:10:10::/64"},
								{Name: "FELIX_IPINIPMTU", Value: "1450"},
							},
						},
					},
				},
			},
		},
	}
	dnsSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "kube-dns", Namespace: "kube-system"},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.10"},
	}
	kubeEP := &corev1.Endpoints{
		ObjectMeta: metav1.ObjectMeta{Name: "kubernetes", Namespace: "default"},
		Subsets: []corev1.EndpointSubset{
			{
				Addresses: []corev1.EndpointAddress{{IP: "10.10.0.10"}},
				Ports:     []corev1.EndpointPort{{Port: 6443}},
			},
		},
	}

	sc := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(sc)
	for _, kind := range []string{"IPPool", "BlockAffinity", "IPAMBlock", "BGPPeer", "BGPConfiguration", "IPAMConfig"} {
		gvk := schema.GroupVersionKind{Group: "crd.projectcalico.org", Version: "v1", Kind: kind}
		sc.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		sc.AddKnownTypeWithName(gvk.GroupVersion().WithKind(kind+"List"), &unstructured.UnstructuredList{})
	}
	cl := fake.NewClientBuilder().WithScheme(sc).WithObjects(node1, calicoDS, dnsSvc, kubeEP).Build()

	report, err := ReconcileCalicoSite(ctx, cl, cl, 1420)
	if err != nil {
		t.Fatal(err)
	}
	var updatedNode corev1.Node
	if err := cl.Get(ctx, types.NamespacedName{Name: "site-1"}, &updatedNode); err != nil {
		t.Fatal(err)
	}
	if got := updatedNode.Annotations["projectcalico.org/IPv6Address"]; got != "fd00:10:10::1/128" {
		t.Fatalf("expected repaired projectcalico.org/IPv6Address fd00:10:10::1/128, got %q", got)
	}
	var updatedDS appsv1.DaemonSet
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "kube-system", Name: "calico-node"}, &updatedDS); err != nil {
		t.Fatal(err)
	}
	var gotIP6Method string
	for _, env := range updatedDS.Spec.Template.Spec.Containers[0].Env {
		if env.Name == "IP6_AUTODETECTION_METHOD" {
			gotIP6Method = env.Value
		}
	}
	if gotIP6Method != "cidr=fd00:10:10::/120" {
		t.Fatalf("expected narrowed IP6_AUTODETECTION_METHOD cidr=fd00:10:10::/120, got %q", gotIP6Method)
	}

	cmCreated, dsCreated, changes, err := EnsureWindowsBGPResources(ctx, cl, cl, WindowsBGPOptions{}, report.EffectiveMTU)
	if err != nil {
		t.Fatal(err)
	}
	if !cmCreated || !dsCreated || len(changes) != 2 {
		t.Fatalf("expected both Windows BGP ConfigMap and DaemonSet created, got cm=%v ds=%v changes=%v", cmCreated, dsCreated, changes)
	}
	var winCM corev1.ConfigMap
	if err := cl.Get(ctx, types.NamespacedName{Namespace: "kube-system", Name: WindowsConfigMapName}, &winCM); err != nil {
		t.Fatal(err)
	}
	if winCM.Data["CNI_MTU"] != "1420" || winCM.Data["IP6_AUTODETECTION_METHOD"] != "cidr=fd00:10:10::/120" {
		t.Fatalf("unexpected Windows ConfigMap data: %+v", winCM.Data)
	}
}

