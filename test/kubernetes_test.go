//go:build integration

package test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/loop/pkg/kubernetes"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/exec"
)

func TestClientInfo(t *testing.T) {
	v, err := client.Version(t.Context())

	if err != nil || v.Major() != 1 {
		t.Errorf("got %v, %v", v, err)
	}

	service, err := client.CoreV1().Services(namespace).Get(t.Context(), "web", metav1.GetOptions{})

	if err != nil {
		t.Fatal(err)
	}

	pod, err := client.ServicePod(t.Context(), namespace, "web")

	if err != nil {
		t.Fatal(err)
	}

	check := func(name, cidr, ip string, err error) {
		t.Helper()

		if err != nil {
			t.Errorf("%s: %v", name, err)
			return
		}

		if prefix, err := netip.ParsePrefix(cidr); err != nil || !prefix.Contains(netip.MustParseAddr(ip)) {
			t.Errorf("%s: %s does not contain %s", name, cidr, ip)
		}
	}

	cidr, err := client.ServiceCIDR(t.Context())
	check("services", cidr, service.Spec.ClusterIP, err)

	cidr, err = client.PodCIDR(t.Context())
	check("pods", cidr, pod.Status.PodIP, err)

	if got, err := client.ServiceAddress(t.Context(), namespace, "web"); err != nil || got != service.Spec.ClusterIP {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestClientExec(t *testing.T) {
	var stdout, stderr bytes.Buffer

	err := client.PodExec(t.Context(), namespace, "web-1", "", []string{"sh", "-c", "cat; echo err >&2; exit 3"}, false, strings.NewReader("hello"), &stdout, &stderr)

	if exit, ok := errors.AsType[exec.ExitError](err); !ok || exit.ExitStatus() != 3 || stdout.String() != "hello" || stderr.String() != "err\n" {
		t.Errorf("got %q, %q, %v", &stdout, &stderr, err)
	}
}

func TestClientFiles(t *testing.T) {
	// Needs neither quoting nor an existing directory. The size matters as well,
	// as a shell that ends too early cuts off all but the first few blocks.
	path := "/tmp/a b/$(c)/it's"
	content := strings.Repeat("0123456789abcdef", 1<<16)

	if err := client.CreateFileInPod(t.Context(), namespace, "web-1", "", path, strings.NewReader(content)); err != nil {
		t.Fatal(err)
	}

	var got bytes.Buffer

	if err := client.ReadFileInPod(t.Context(), namespace, "web-1", "", path, &got); err != nil || got.String() != content {
		t.Errorf("got %d bytes, %v", got.Len(), err)
	}

	if err := client.ReadFileInPod(t.Context(), namespace, "web-1", "", "/missing", io.Discard); err == nil || !strings.Contains(err.Error(), "/missing") {
		t.Errorf("got %v", err)
	}
}

func TestClientLogs(t *testing.T) {
	var got bytes.Buffer

	if err := client.PodLogs(t.Context(), namespace, "registry-0", "", false, &got); err != nil || got.Len() == 0 {
		t.Errorf("got %d bytes, %v", got.Len(), err)
	}
}

func TestClientPortForward(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())

	port := freePort(t)
	ready := make(chan struct{})
	done := make(chan error, 1)

	go func() {
		done <- client.ServicePortForward(ctx, namespace, "web", "", map[int]int{port: 8080}, ready)
	}()

	select {
	case <-ready:
		checkWeb(t, fmt.Sprintf("127.0.0.1:%d", port))
	case err := <-done:
		t.Fatal(err)
	}

	cancel()

	if err := <-done; err != nil {
		t.Errorf("got %v after it was cancelled", err)
	}
}

func TestClientDial(t *testing.T) {
	conn, err := client.PodDial(t.Context(), namespace, "web-1", 80)

	if err != nil {
		t.Fatal(err)
	}

	defer conn.Close()

	io.WriteString(conn, "GET / HTTP/1.0\r\n\r\n")

	if got, err := io.ReadAll(conn); err != nil || !strings.Contains(string(got), "Welcome to nginx") {
		t.Errorf("got %q, %v", got, err)
	}

	// Nobody listens there, which has to be reported.
	refused, err := client.PodDial(t.Context(), namespace, "web-1", 81)

	if err != nil {
		return
	}

	defer refused.Close()

	if _, err := refused.Read(make([]byte, 1)); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("got %v", err)
	}
}

func TestClientWait(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	if err := client.Apply(ctx, namespace, strings.NewReader(`{"apiVersion": "v1", "kind": "Pod", "metadata": {"name": "broken"}, "spec": {"containers": [{"name": "main", "image": "registry.invalid/nope"}]}}`)); err != nil {
		t.Fatal(err)
	}

	if _, err := client.WaitForPod(ctx, namespace, "broken"); err == nil || !strings.Contains(err.Error(), "registry.invalid/nope") {
		t.Errorf("got %v", err)
	}

	if _, err := client.WaitForService(ctx, namespace, "web"); err != nil {
		t.Error(err)
	}
}

// The objects come right after the definition of their kind.
func TestClientApplyDefinition(t *testing.T) {
	group := namespace + ".example.com"

	manifest := strings.ReplaceAll(`
apiVersion: v1
kind: List
items:
- apiVersion: apiextensions.k8s.io/v1
  kind: CustomResourceDefinition
  metadata: {name: widgets.GROUP}
  spec:
    group: GROUP
    scope: Namespaced
    names: {kind: Widget, plural: widgets}
    versions:
    - name: v1
      served: true
      storage: true
      schema: {openAPIV3Schema: {type: object, x-kubernetes-preserve-unknown-fields: true}}
- apiVersion: GROUP/v1
  kind: Widget
  metadata: {name: a}
  spec: {size: 1}
`, "GROUP", group)

	definitions := client.Resource(schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"})

	t.Cleanup(func() {
		if err := definitions.Delete(context.Background(), "widgets."+group, metav1.DeleteOptions{}); err != nil && !kubernetes.IsNotFound(err) {
			t.Error(err)
		}
	})

	// Once more, to update what exists
	for range 2 {
		if err := client.Apply(t.Context(), namespace, strings.NewReader(manifest)); err != nil {
			t.Fatal(err)
		}
	}

	widgets := client.Resource(schema.GroupVersionResource{Group: group, Version: "v1", Resource: "widgets"}).Namespace(namespace)

	if _, err := widgets.Get(t.Context(), "a", metav1.GetOptions{}); err != nil {
		t.Error(err)
	}
}
