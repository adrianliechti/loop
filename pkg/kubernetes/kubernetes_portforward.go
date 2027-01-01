package kubernetes

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
	"k8s.io/streaming/pkg/httpstream"
)

// ServicePortForward forwards local ports to ports of a service, or rather to
// the matching ones of a pod behind it. A port that the service does not have
// is taken for one of the pod.
func (c *client) ServicePortForward(ctx context.Context, namespace, name, address string, ports map[int]int, readyChan chan struct{}) error {
	service, err := c.CoreV1().Services(c.namespaceOr(namespace)).Get(ctx, name, metav1.GetOptions{})

	if err != nil {
		return err
	}

	pods, err := c.servicePods(ctx, service)

	if err != nil {
		return err
	}

	pod, ok := SelectPod(pods)

	if !ok {
		return noPodError(service)
	}

	mappings, err := servicePortMappings(*service, pod, ports)

	if err != nil {
		return err
	}

	return c.PodPortForward(ctx, pod.Namespace, pod.Name, address, mappings, readyChan)
}

func servicePortMappings(service corev1.Service, pod corev1.Pod, ports map[int]int) (map[int]int, error) {
	servicePorts := ServicePortMap(service, PodContainers(pod)...)
	mappings := make(map[int]int, len(ports))

	for localPort, port := range ports {
		target, ok := servicePorts[port]

		if !ok {
			if slices.ContainsFunc(service.Spec.Ports, func(p corev1.ServicePort) bool { return int(p.Port) == port }) {
				return nil, fmt.Errorf("port %d of service %s/%s does not lead to a TCP port of pod %s", port, service.Namespace, service.Name, pod.Name)
			}

			target = port
		}

		mappings[localPort] = target
	}

	return mappings, nil
}

func (c *client) PodPortForward(ctx context.Context, namespace, name, address string, ports map[int]int, readyChan chan struct{}) error {
	if address == "" {
		address = "localhost"
	}

	mappings := make([]string, 0, len(ports))

	for s, t := range ports {
		mappings = append(mappings, fmt.Sprintf("%d:%d", s, t))
	}

	dialer, err := c.PodDialer(namespace, name)

	if err != nil {
		return err
	}

	forwarder, err := portforward.NewOnAddressesForStreaming(dialer, []string{address}, mappings, ctx.Done(), readyChan, io.Discard, io.Discard)

	if err != nil {
		return err
	}

	return forwarder.ForwardPorts()
}

// PodDialer returns a dialer for the pod's port-forward endpoint, for callers
// that manage the multiplexed connection and its streams themselves instead
// of going through PodPortForward.
func (c *client) PodDialer(namespace, name string) (httpstream.Dialer, error) {
	// Built by the REST client rather than by hand: the API server may be served
	// under a path prefix (Rancher and other proxies) or over plain HTTP.
	u := c.CoreV1().RESTClient().Post().Resource("pods").Namespace(c.namespaceOr(namespace)).Name(name).SubResource("portforward").URL()

	primary, err := portforward.NewSPDYOverWebsocketDialerForStreaming(u, c.Config())

	if err != nil {
		return nil, err
	}

	transport, upgrader, err := spdy.RoundTripperFor(c.Config())

	if err != nil {
		return nil, err
	}

	secondary := spdy.NewDialerForStreaming(upgrader, &http.Client{Transport: transport}, http.MethodPost, u)

	return portforward.NewFallbackDialerForStreaming(primary, secondary, shouldFallbackToSPDY), nil
}

func shouldFallbackToSPDY(err error) bool {
	return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
}
