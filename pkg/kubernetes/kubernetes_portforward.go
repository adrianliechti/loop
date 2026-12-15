package kubernetes

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"
	"k8s.io/streaming/pkg/httpstream"
)

func (c *client) ServicePortForward(ctx context.Context, namespace, name, address string, ports map[int]int, readyChan chan struct{}) error {
	service, err := c.CoreV1().Services(namespace).Get(ctx, name, metav1.GetOptions{})

	if err != nil {
		return err
	}

	pod, err := c.ServicePod(ctx, namespace, name)

	if err != nil {
		return err
	}

	servicePorts := ServicePortMap(*service, pod.Spec.Containers...)

	mappings := make(map[int]int, len(ports))

	for localPort, targetPort := range ports {
		if val, ok := servicePorts[targetPort]; ok {
			targetPort = val
		}

		mappings[localPort] = targetPort
	}

	return c.PodPortForward(ctx, pod.Namespace, pod.Name, address, mappings, readyChan)
}

func (c *client) PodPortForward(ctx context.Context, namespace, name, address string, ports map[int]int, readyChan chan struct{}) error {
	if address == "" {
		address = "localhost"
	}

	mappings := make([]string, 0)

	for s, t := range ports {
		mappings = append(mappings, fmt.Sprintf("%d:%d", s, t))
	}

	dialer, err := c.createDialer(namespace, name)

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
	return c.createDialer(namespace, name)
}

func (c *client) createDialer(namespace, name string) (httpstream.Dialer, error) {
	path := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s/portforward", namespace, name)

	host := c.Config().Host
	host = strings.TrimPrefix(host, "http://")
	host = strings.TrimPrefix(host, "https://")

	u := &url.URL{Scheme: "https", Path: path, Host: host}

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
