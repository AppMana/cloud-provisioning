package tuple

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github.com/appmana/cloud-provisioning/controller/pkg/cni/site"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// DefaultWindowsNodeImage is the default immutable Calico Windows HostProcess image
// used when bootstrapping kube-system/calico-node-windows on a k0s Calico BGP cluster.
const DefaultWindowsNodeImage = "ghcr.io/appmana/node@sha256:3dfa8314de5ebd2a4826c43f26ff22fdcd53d82a0a17a1d98d59646618f25e9e"

// ReconcileReport summarizes changes applied (or planned) by ReconcileCalicoSite.
type ReconcileReport = site.ReconcileReport

// AlignLinuxCalicoMTU inspects a Linux calico-node DaemonSet and ensures its
// install-cni CNI_NETWORK_CONFIG "mtu" and FELIX_*MTU agree.
func AlignLinuxCalicoMTU(ds *appsv1.DaemonSet, targetMTU int) (bool, int, []string, error) {
	return site.AlignLinuxCalicoMTU(ds, targetMTU)
}

// AlignWindowsBGPConfigMap reconciles kube-system/calico-windows-config-actual
// so Windows BGP nodes have explicit IP="autodetect", IP6="autodetect" (when
// dual-stack), CALICO_DSR_DISABLE="true", and CNI_MTU / FELIX_MTU aligned with
// the cluster's effective Calico MTU.
func AlignWindowsBGPConfigMap(cm *corev1.ConfigMap, effectiveMTU int) (bool, []string) {
	return site.AlignWindowsBGPConfigMap(cm, effectiveMTU)
}

// AlignWindowsCalicoDaemonSetMTU aligns literal CNI_MTU and FELIX_*MTU env vars
// on kube-system/calico-node-windows when present.
func AlignWindowsCalicoDaemonSetMTU(ds *appsv1.DaemonSet, effectiveMTU int) (bool, []string) {
	return site.AlignWindowsCalicoDaemonSetMTU(ds, effectiveMTU)
}

// ReconcileCalicoSite ensures that the cluster's Linux calico-node DaemonSet,
// Windows BGP ConfigMap (calico-windows-config-actual), and Windows Calico
// DaemonSet (calico-node-windows) have aligned MTU and Windows BGP settings.
//
// It is shared between cloud-provisioning's runtime site.Excluder.Ensure and
// the standalone platform-tuple CLI (--mode=fix).
func ReconcileCalicoSite(ctx context.Context, c client.Client, r client.Reader, targetMTU int) (*ReconcileReport, error) {
	return site.ReconcileCalicoSite(ctx, c, r, targetMTU)
}

// EnsureWindowsBGPResources creates kube-system/calico-windows-config-actual
// and kube-system/calico-node-windows when missing on a Calico BGP cluster,
// inferring cluster parameters (API host/port, service CIDR, DNS ClusterIP,
// IPv4/IPv6 autodetection, and MTU) from the live cluster when not explicitly
// set in opts.
func EnsureWindowsBGPResources(ctx context.Context, c client.Client, r client.Reader, opts WindowsBGPOptions, effectiveMTU int) (cmCreated, dsCreated bool, changes []string, err error) {
	if r == nil {
		r = c
	}
	if r == nil {
		return false, false, nil, nil
	}
	var existingCM corev1.ConfigMap
	cmMissing := apierrors.IsNotFound(r.Get(ctx, types.NamespacedName{Namespace: "kube-system", Name: WindowsConfigMapName}, &existingCM))
	var existingDS appsv1.DaemonSet
	dsMissing := apierrors.IsNotFound(r.Get(ctx, types.NamespacedName{Namespace: "kube-system", Name: WindowsDaemonSetName}, &existingDS))
	if !cmMissing && !dsMissing {
		return false, false, nil, nil
	}

	var linuxDS appsv1.DaemonSet
	if err := r.Get(ctx, types.NamespacedName{Namespace: "kube-system", Name: LinuxDaemonSetName}, &linuxDS); err != nil {
		return false, false, nil, nil
	}
	for _, container := range linuxDS.Spec.Template.Spec.Containers {
		if container.Name != LinuxDaemonSetName {
			continue
		}
		for _, env := range container.Env {
			if env.Name == "IP_AUTODETECTION_METHOD" && strings.TrimSpace(opts.AutodetectionMethod) == "" {
				opts.AutodetectionMethod = strings.TrimSpace(env.Value)
			}
			if env.Name == "IP6_AUTODETECTION_METHOD" && strings.TrimSpace(opts.IPv6AutodetectionMethod) == "" {
				opts.IPv6AutodetectionMethod = strings.TrimSpace(env.Value)
			}
		}
	}
	if strings.TrimSpace(opts.NodeImage) == "" {
		opts.NodeImage = DefaultWindowsNodeImage
	}
	if opts.MTU == 0 && effectiveMTU >= 1280 {
		opts.MTU = effectiveMTU
	}
	if strings.TrimSpace(opts.DNSAddress) == "" {
		var dnsSvc corev1.Service
		if err := r.Get(ctx, types.NamespacedName{Namespace: "kube-system", Name: "kube-dns"}, &dnsSvc); err == nil && strings.TrimSpace(dnsSvc.Spec.ClusterIP) != "" {
			opts.DNSAddress = strings.TrimSpace(dnsSvc.Spec.ClusterIP)
		}
	}
	if strings.TrimSpace(opts.ServiceCIDR) == "" && opts.DNSAddress != "" {
		if dnsIP, parseErr := netip.ParseAddr(opts.DNSAddress); parseErr == nil && dnsIP.Is4() {
			b := dnsIP.As4()
			b[2] &= 0xfc
			b[3] = 0
			opts.ServiceCIDR = netip.PrefixFrom(netip.AddrFrom4(b), 22).String()
		}
	}
	if strings.TrimSpace(opts.APIHost) == "" {
		var ep corev1.Endpoints
		if err := r.Get(ctx, types.NamespacedName{Namespace: "default", Name: "kubernetes"}, &ep); err == nil {
			for _, sub := range ep.Subsets {
				for _, addr := range sub.Addresses {
					if ip, parseErr := netip.ParseAddr(strings.TrimSpace(addr.IP)); parseErr == nil && ip.Is4() {
						opts.APIHost = ip.String()
						break
					}
				}
				for _, p := range sub.Ports {
					if p.Port == 443 || p.Port == 6443 {
						opts.APIPort = strconv.Itoa(int(p.Port))
						break
					}
				}
				if opts.APIHost != "" {
					break
				}
			}
		}
	}
	if strings.TrimSpace(opts.APIPort) == "" {
		opts.APIPort = "6443"
	}
	opts.ExcludeCloudWorkers = true
	hasAWSVPC := false
	for _, n := range opts.ExcludeNativeCNIs {
		if n == "aws-vpc" {
			hasAWSVPC = true
			break
		}
	}
	if !hasAWSVPC {
		opts.ExcludeNativeCNIs = append(opts.ExcludeNativeCNIs, "aws-vpc")
	}

	objs, renderErr := WindowsBGP(opts)
	if renderErr != nil {
		return false, false, nil, nil
	}
	for _, obj := range objs {
		switch typed := obj.(type) {
		case *corev1.ConfigMap:
			if cmMissing {
				if c != nil {
					if err := c.Create(ctx, typed); err != nil && !apierrors.IsAlreadyExists(err) {
						return cmCreated, dsCreated, changes, fmt.Errorf("creating kube-system/%s: %w", typed.Name, err)
					}
				}
				cmCreated = true
				changes = append(changes, fmt.Sprintf("created ConfigMap kube-system/%s (MTU=%d, IP=%s, IP6=%s)", typed.Name, opts.MTU, opts.AutodetectionMethod, opts.IPv6AutodetectionMethod))
			}
		case *appsv1.DaemonSet:
			if dsMissing {
				if c != nil {
					if err := c.Create(ctx, typed); err != nil && !apierrors.IsAlreadyExists(err) {
						return cmCreated, dsCreated, changes, fmt.Errorf("creating kube-system/%s: %w", typed.Name, err)
					}
				}
				dsCreated = true
				changes = append(changes, fmt.Sprintf("created DaemonSet kube-system/%s (image=%s)", typed.Name, opts.NodeImage))
			}
		}
	}
	return cmCreated, dsCreated, changes, nil
}
