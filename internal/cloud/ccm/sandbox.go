package ccm

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/ezgamehost/ezgh-csi/internal/kit/ids"
)

const (
	SandboxLabel             = "ezghcloud.com.node-restriction.kubernetes.io/sandbox"
	SandboxScheduler         = "ezgh-sandbox"
	SandboxNodePrefix        = "sbx-"
	sandboxTaint             = "kubernetes.ezghcloud.com/sandbox"
	sandboxAnnotation        = sandboxTaint + "-"
	SandboxProfileAnnotation = sandboxAnnotation + "profile"
	NodeGroupLabel           = "kubernetes.ezghcloud.com/node-group"
)

// HasSandboxMarker excludes even incomplete or contradictory reservations from
// Compute. A marker alone is never sufficient to use the Node as a Sandbox.
func HasSandboxMarker(n *corev1.Node) bool {
	_, marked := n.Labels[SandboxLabel]
	if marked || strings.HasPrefix(n.Name, SandboxNodePrefix) || strings.HasPrefix(n.Spec.ProviderID, "ezgh-sandbox:") {
		return true
	}
	for k := range n.Annotations {
		if strings.HasPrefix(k, sandboxAnnotation) {
			return true
		}
	}
	// A taint alone is a scheduling choice also available on a Compute group.
	return false
}

// SandboxBinding is the single workload and routed address lease reserved by
// k8sagent. It contains no Compute instance or group.
type SandboxBinding struct {
	SandboxID, Profile, Namespace, PodName string
	PodUID                                 types.UID
	Attempt                                int64
	NodeIPv4, NodeIPv6, PodIPv4, PodIPv6   string
}

// SandboxReservation validates a Node from this cluster's API. The provider's
// admission guard reserves these names and fields for k8sagent, including on
// status updates. Never use a kubelet's reported addresses as the reservation.
// Ordinary Nodes return nil, nil. Even during bootstrap, partial reservations
// return an error so they cannot initialize a Node or decide its deletion.
func SandboxReservation(n *corev1.Node, region string) (*SandboxBinding, error) {
	if !HasSandboxMarker(n) {
		return nil, nil
	}
	suffix, named := strings.CutPrefix(n.Name, SandboxNodePrefix)
	id := "sbx_" + suffix
	_, grouped := n.Labels[NodeGroupLabel]
	if !named || !ids.IsSlug(id) || !ids.IsUUID(string(n.UID)) || region == "" ||
		n.Spec.ProviderID != "ezgh-sandbox://"+region+"/"+id ||
		n.Labels[SandboxLabel] != "true" || grouped || !n.Spec.Unschedulable ||
		!slices.ContainsFunc(n.Spec.Taints, func(t corev1.Taint) bool {
			return t.Key == sandboxTaint && t.Value == "true" && t.Effect == corev1.TaintEffectNoSchedule
		}) {
		return nil, fmt.Errorf("node %s: invalid Sandbox identity", n.Name)
	}
	a := n.Annotations
	attempt := a[sandboxAnnotation+"attempt"]
	number, err := strconv.ParseInt(attempt, 10, 64)
	b := &SandboxBinding{
		SandboxID: id, Attempt: number, Profile: a[SandboxProfileAnnotation],
		Namespace: a[sandboxAnnotation+"namespace"], PodName: a[sandboxAnnotation+"pod-name"],
		PodUID:   types.UID(a[sandboxAnnotation+"pod-uid"]),
		NodeIPv4: a[sandboxAnnotation+"node-ipv4"], NodeIPv6: a[sandboxAnnotation+"node-ipv6"],
		PodIPv4: a[sandboxAnnotation+"pod-ipv4"], PodIPv6: a[sandboxAnnotation+"pod-ipv6"],
	}
	if err != nil || number < 1 || strconv.FormatInt(number, 10) != attempt ||
		!strings.HasPrefix(b.Profile, "ksp_") || !ids.IsSlug(b.Profile) ||
		!ids.IsUUID(string(b.PodUID)) || len(validation.IsDNS1123Label(b.Namespace)) != 0 ||
		len(validation.IsDNS1123Subdomain(b.PodName)) != 0 {
		return nil, fmt.Errorf("node %s: invalid Sandbox Pod reservation", n.Name)
	}
	if !vpcIP(b.NodeIPv4, true) || !vpcIP(b.PodIPv4, true) || b.NodeIPv4 == b.PodIPv4 ||
		!vpcIP(b.NodeIPv6, false) || !vpcIP(b.PodIPv6, false) || b.NodeIPv6 == b.PodIPv6 {
		return nil, fmt.Errorf("node %s: missing or invalid Sandbox address lease", n.Name)
	}
	return b, nil
}

// Network's VPC pools include shared and benchmarking IPv4 space alongside
// RFC 1918. The metadata and platform ranges are never assigned to a VPC.
var (
	sharedIPv4    = netip.MustParsePrefix("100.64.0.0/10")
	benchmarkIPv4 = netip.MustParsePrefix("198.18.0.0/15")
	vpcIPv6       = netip.MustParsePrefix("fd00::/8")
	metadataV6    = netip.MustParsePrefix("fd65:7a67:6800::/48")
	platformV6    = netip.MustParsePrefix("fd42:4020::/32")
)

func vpcIP(s string, ipv4 bool) bool {
	ip, err := netip.ParseAddr(s)
	if err != nil || ip.Is4() != ipv4 || ip.Is4In6() || ip.Zone() != "" || ip.String() != s {
		return false
	}
	if ipv4 {
		return ip.IsPrivate() || sharedIPv4.Contains(ip) || benchmarkIPv4.Contains(ip)
	}
	return vpcIPv6.Contains(ip) && !metadataV6.Contains(ip) && !platformV6.Contains(ip)
}
