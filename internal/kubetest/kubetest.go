// Package kubetest provides a Kubernetes client for tests. Resources are kept in
// memory, and functions stand in for what containers would do.
package kubetest

import (
	"context"
	"io"
	"net"
	"time"

	"github.com/adrianliechti/loop/pkg/kubernetes"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/kubernetes/fake"
	appsv1 "k8s.io/client-go/kubernetes/typed/apps/v1"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
)

// Client implements what the commands need. Anything else panics.
type Client struct {
	kubernetes.Client

	Set *fake.Clientset

	// ServerVersion is the one of the cluster.
	ServerVersion string

	// Start is called for a pod that somebody waits for, to change its status.
	Start func(pod *corev1.Pod) error

	Exec   func(container string, command []string, stdin io.Reader, stdout, stderr io.Writer) error
	Attach func(container string, tty bool, stdin io.Reader, stdout, stderr io.Writer) error
	Logs   func(container string, stdout io.Writer) error
	Dial   func(name string, port int) (net.Conn, error)
}

// New returns a client for the namespace "mine".
func New(objects ...runtime.Object) *Client {
	return &Client{Set: fake.NewClientset(objects...), ServerVersion: "v1.37.0"}
}

func (c *Client) Namespace() string { return "mine" }

func (c *Client) CoreV1() typedcorev1.CoreV1Interface { return c.Set.CoreV1() }
func (c *Client) AppsV1() appsv1.AppsV1Interface      { return c.Set.AppsV1() }

func (c *Client) Version(context.Context) (*version.Version, error) {
	return version.ParseGeneric(c.ServerVersion)
}

func (c *Client) WaitForPod(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	return c.start(ctx, namespace, name)
}

func (c *Client) WaitForContainer(ctx context.Context, namespace, name, container string) (*corev1.Pod, error) {
	return c.start(ctx, namespace, name)
}

func (c *Client) start(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	pod, err := c.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})

	if err != nil || c.Start == nil {
		return pod, err
	}

	if err := c.Start(pod); err != nil {
		return nil, err
	}

	return c.CoreV1().Pods(namespace).Update(ctx, pod, metav1.UpdateOptions{})
}

func (c *Client) PodExec(_ context.Context, _, _, container string, command []string, _ bool, stdin io.Reader, stdout, stderr io.Writer) error {
	return c.Exec(container, command, stdin, stdout, stderr)
}

func (c *Client) PodAttach(_ context.Context, _, _, container string, tty bool, stdin io.Reader, stdout, stderr io.Writer) error {
	return c.Attach(container, tty, stdin, stdout, stderr)
}

func (c *Client) PodLogs(_ context.Context, _, _, container string, _ bool, stdout io.Writer) error {
	return c.Logs(container, stdout)
}

func (c *Client) PodDial(_ context.Context, _, name string, port int) (net.Conn, error) {
	return c.Dial(name, port)
}

// PodNames returns the pods that exist.
func (c *Client) PodNames() []string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var names []string

	if pods, err := c.CoreV1().Pods("").List(ctx, metav1.ListOptions{}); err == nil {
		for _, p := range pods.Items {
			names = append(names, p.Name)
		}
	}

	return names
}
