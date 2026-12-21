package ccm

import (
	"context"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

func reservedNode() *corev1.Node {
	n := node("sbx-3k9d0a1m2x7q", "ezgh-sandbox://us-west-1/sbx_3k9d0a1m2x7q")
	n.UID = types.UID("f8e1112e-b4d3-4bc7-a620-a7d91a7b77fa")
	n.Spec.Unschedulable = true
	n.Labels = map[string]string{"ezghcloud.com.node-restriction.kubernetes.io/sandbox": "true"}
	n.Spec.Taints = []corev1.Taint{
		{Key: corev1.TaintNodeNotReady, Effect: corev1.TaintEffectNoSchedule},
		{Key: "kubernetes.ezghcloud.com/sandbox", Value: "true", Effect: corev1.TaintEffectNoSchedule},
	}
	n.Annotations = map[string]string{
		"kubernetes.ezghcloud.com/sandbox-namespace": "shop",
		"kubernetes.ezghcloud.com/sandbox-pod-name":  "web-0",
		"kubernetes.ezghcloud.com/sandbox-pod-uid":   "98732772-f756-43c5-bef9-85b65a272197",
		"kubernetes.ezghcloud.com/sandbox-profile":   "ksp_123456789abc",
		"kubernetes.ezghcloud.com/sandbox-attempt":   "2",
		"kubernetes.ezghcloud.com/sandbox-node-ipv4": "10.0.1.6",
		"kubernetes.ezghcloud.com/sandbox-node-ipv6": "fd12:3456:789a:1::6",
		"kubernetes.ezghcloud.com/sandbox-pod-ipv4":  "10.0.1.7",
		"kubernetes.ezghcloud.com/sandbox-pod-ipv6":  "fd12:3456:789a:1::7",
	}
	return n
}

func TestSandboxLifecycleBelongsToAgent(t *testing.T) {
	ctx := context.Background()
	c, _ := cloud(t, &fake{})
	c.Clients = nil // any Compute or Network call is a bug, including the 404 list check
	n := reservedNode()
	// An unhealthy or unready kubelet does not own the addresses or the decision to retire.
	n.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeExternalIP, Address: "203.0.113.1"}}
	if _, err := InstanceID(n); err == nil {
		t.Fatal("a Sandbox was given a Compute identity")
	}
	if ok, err := c.InstanceExists(ctx, n); err != nil || !ok {
		t.Fatalf("exists: %v, %v", ok, err)
	}
	if down, err := c.InstanceShutdown(ctx, n); err != nil || down {
		t.Fatalf("shutdown: %v, %v", down, err)
	}
	got, err := c.InstanceMetadata(ctx, n)
	if err != nil {
		t.Fatal(err)
	}
	want := []corev1.NodeAddress{
		{Type: corev1.NodeInternalIP, Address: "10.0.1.6"},
		{Type: corev1.NodeInternalIP, Address: "fd12:3456:789a:1::6"},
		{Type: corev1.NodeHostName, Address: n.Name},
	}
	if got.ProviderID != n.Spec.ProviderID || got.InstanceType != "" || got.Region != "us-west-1" ||
		!reflect.DeepEqual(got.NodeAddresses, want) || !reflect.DeepEqual(got.AdditionalLabels, map[string]string{MaxVolumesLabel: "1"}) {
		t.Fatalf("metadata = %+v", got)
	}
}

func TestSandboxReservation(t *testing.T) {
	ordinary := theNode.DeepCopy()
	ordinary.Spec.Taints = reservedNode().Spec.Taints
	if b, err := SandboxReservation(ordinary, "us-west-1"); err != nil || b != nil {
		t.Fatalf("ordinary taints confused with a reservation: %v, %v", b, err)
	}
	for _, prefix := range []string{"10.0.1.", "172.16.0.", "192.168.0.", "100.64.0.", "198.19.1."} {
		n := reservedNode()
		n.Annotations["kubernetes.ezghcloud.com/sandbox-node-ipv4"] = prefix + "1"
		n.Annotations["kubernetes.ezghcloud.com/sandbox-pod-ipv4"] = prefix + "2"
		b, err := SandboxReservation(n, "us-west-1")
		if err != nil || b == nil || b.SandboxID != "sbx_3k9d0a1m2x7q" || b.Profile != "ksp_123456789abc" ||
			b.Namespace != "shop" || b.PodName != "web-0" || b.Attempt != 2 || b.PodUID != "98732772-f756-43c5-bef9-85b65a272197" ||
			b.NodeIPv4 != prefix+"1" || b.PodIPv4 != prefix+"2" {
			t.Fatalf("reservation %s: %+v, %v", prefix, b, err)
		}
	}
}

func TestInvalidSandboxNeverUsesCompute(t *testing.T) {
	ctx := context.Background()
	c, _ := cloud(t, &fake{})
	c.Clients = nil
	check := func(t *testing.T, n *corev1.Node) {
		t.Helper()
		if _, err := InstanceID(n); err == nil {
			t.Error("mixed identity resolved to Compute")
		}
		if _, err := c.InstanceExists(ctx, n); err == nil {
			t.Error("invalid reservation made an existence decision")
		}
		if down, err := c.InstanceShutdown(ctx, n); err == nil || down {
			t.Error("invalid reservation made a shutdown decision")
		}
		if md, err := c.InstanceMetadata(ctx, n); err == nil || md != nil {
			t.Errorf("accepted metadata %+v", md)
		}
	}
	for key := range reservedNode().Annotations {
		t.Run("without "+key, func(t *testing.T) {
			n := reservedNode()
			delete(n.Annotations, key)
			check(t, n)
		})
	}
	for name, mutate := range map[string]func(*corev1.Node){
		"no UID":          func(n *corev1.Node) { n.UID = "" },
		"no label":        func(n *corev1.Node) { n.Labels = nil },
		"no taint":        func(n *corev1.Node) { n.Spec.Taints = n.Spec.Taints[:1] },
		"wrong taint":     func(n *corev1.Node) { n.Spec.Taints[1].Effect = corev1.TaintEffectPreferNoSchedule },
		"uncordoned":      func(n *corev1.Node) { n.Spec.Unschedulable = false },
		"another region":  func(n *corev1.Node) { n.Spec.ProviderID = "ezgh-sandbox://us-east-1/sbx_3k9d0a1m2x7q" },
		"other name":      func(n *corev1.Node) { n.Name = "sbx-112233445566" },
		"unallocated":     func(n *corev1.Node) { n.Spec.ProviderID = "" },
		"foreign group":   func(n *corev1.Node) { n.Labels["kubernetes.ezghcloud.com/node-group"] = "kng_a" },
		"forged Compute":  func(n *corev1.Node) { n.Spec.ProviderID = "ezgh://us-west-1/ins_3k9d0a1m2x7q" },
		"Compute name":    func(n *corev1.Node) { n.Name, n.Spec.ProviderID = theNode.Name, "" },
		"only name":       func(n *corev1.Node) { *n = *node(n.Name, "ezgh://us-west-1/ins_3k9d0a1m2x7q") },
		"only label":      func(n *corev1.Node) { *n = *theNode.DeepCopy(); n.Labels = reservedNode().Labels },
		"only annotation": func(n *corev1.Node) { *n = *theNode.DeepCopy(); n.Annotations = reservedNode().Annotations },
		"short slug": func(n *corev1.Node) {
			n.Name, n.Spec.ProviderID = "sbx-a", "ezgh-sandbox://us-west-1/sbx_a"
		},
	} {
		t.Run(name, func(t *testing.T) {
			n := reservedNode()
			mutate(n)
			check(t, n)
		})
	}
	for key, bad := range map[string][]string{
		"namespace": {"", "space/name"}, "pod-name": {"", "not a name"}, "pod-uid": {"foo"},
		"profile": {"ksp_short", "kng_123456789abc"}, "attempt": {"0", "01", "-1", "+2", "9223372036854775808"},
		"node-ipv4": {"10.0.1.7", "203.0.113.4", "169.254.169.254", "::ffff:10.0.1.6"},
		"node-ipv6": {"fd12:3456:789a:1::7", "10.0.1.6", "fd12:3456:789a:1::6%zone", "fd65:7a67:6800::254"},
		"pod-ipv4":  {"0.0.0.0", "abc"}, "pod-ipv6": {"::1", "fe80::a", "2001:db8::5", "fd42:4020::5", "fc00::1"},
	} {
		for _, value := range bad {
			t.Run(key+"="+value, func(t *testing.T) {
				n := reservedNode()
				n.Annotations["kubernetes.ezghcloud.com/sandbox-"+key] = value
				check(t, n)
			})
		}
	}
}
