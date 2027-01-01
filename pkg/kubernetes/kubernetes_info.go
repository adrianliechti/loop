package kubernetes

import (
	"context"
	"errors"
	"net/netip"
	"regexp"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/discovery"
)

func (c *client) Version(ctx context.Context) (*version.Version, error) {
	info, err := discovery.ToServerVersionInterfaceWithContext(c.Discovery()).ServerVersionWithContext(ctx)

	if err != nil {
		return nil, err
	}

	return version.ParseGeneric(info.GitVersion)
}

// PodCIDR returns the smallest IPv4 range that covers the pods of all nodes.
func (c *client) PodCIDR(ctx context.Context) (string, error) {
	nodes, err := c.CoreV1().Nodes().List(ctx, metav1.ListOptions{})

	if err != nil {
		return "", err
	}

	var cidrs []string

	for _, node := range nodes.Items {
		cidrs = append(cidrs, node.Spec.PodCIDRs...)
	}

	prefixes := parsePrefixes(cidrs)

	if len(prefixes) == 0 {
		// Many network plugins manage addresses on their own.
		return "", errors.New("unable to determine Pod CIDR: nodes do not have an IPv4 range")
	}

	return coveringPrefix(prefixes).String(), nil
}

// serviceCIDRPattern extracts the range from the API server's rejection of an
// out-of-range ClusterIP, which is the only place older versions report it.
var serviceCIDRPattern = regexp.MustCompile(`valid IPs is ([./0-9]+)`)

// ServiceCIDR returns the smallest IPv4 range that covers all cluster IPs.
func (c *client) ServiceCIDR(ctx context.Context) (string, error) {
	// Kubernetes 1.33 and later
	if list, err := c.NetworkingV1().ServiceCIDRs().List(ctx, metav1.ListOptions{}); err == nil {
		var cidrs []string

		for _, item := range list.Items {
			cidrs = append(cidrs, item.Spec.CIDRs...)
		}

		if prefixes := parsePrefixes(cidrs); len(prefixes) > 0 {
			return coveringPrefix(prefixes).String(), nil
		}
	}

	_, err := c.CoreV1().Services(metav1.NamespaceDefault).Create(ctx, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "loop-",
		},

		Spec: corev1.ServiceSpec{
			ClusterIP: "1.1.1.1",

			Ports: []corev1.ServicePort{
				{
					Port: 80,
				},
			},
		},
	}, metav1.CreateOptions{
		DryRun: []string{metav1.DryRunAll},
	})

	if err == nil {
		return "", errors.New("unable to determine Service CIDR")
	}

	if IsForbidden(err) || ctx.Err() != nil {
		return "", err
	}

	matches := serviceCIDRPattern.FindStringSubmatch(err.Error())

	if len(matches) != 2 || len(parsePrefixes(matches[1:])) == 0 {
		return "", errors.New("unable to determine Service CIDR")
	}

	return matches[1], nil
}

// parsePrefixes returns the IPv4 ranges among cidrs.
func parsePrefixes(cidrs []string) []netip.Prefix {
	var result []netip.Prefix

	for _, cidr := range cidrs {
		if prefix, err := netip.ParsePrefix(cidr); err == nil && prefix.Addr().Is4() {
			result = append(result, prefix.Masked())
		}
	}

	return result
}

// coveringPrefix widens the first range until it contains all the others.
func coveringPrefix(prefixes []netip.Prefix) netip.Prefix {
	result := slices.MinFunc(prefixes, func(a, b netip.Prefix) int { return a.Bits() - b.Bits() })

	for _, p := range prefixes {
		for !result.Contains(p.Addr()) {
			result = netip.PrefixFrom(result.Addr(), result.Bits()-1).Masked()
		}
	}

	return result
}
