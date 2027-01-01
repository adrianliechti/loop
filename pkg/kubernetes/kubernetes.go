package kubernetes

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/streaming/pkg/httpstream"

	gateway "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned"
	gatewayv1 "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned/typed/apis/v1"
)

// Client extends the generated clients with what the commands have in common.
//
// An empty namespace stands for the one of the client, and an empty container
// for the default container of the pod.
type Client interface {
	kubernetes.Interface
	dynamic.Interface

	GatewayV1() gatewayv1.GatewayV1Interface

	Config() *rest.Config

	Namespace() string
	Credentials() (*Credentials, error)

	Version(ctx context.Context) (*version.Version, error)

	Apply(ctx context.Context, namespace string, reader io.Reader) error
	ApplyFile(ctx context.Context, namespace, path string) error
	ApplyURL(ctx context.Context, namespace, url string) error

	PodCIDR(ctx context.Context) (string, error)
	ServiceCIDR(ctx context.Context) (string, error)

	ServicePods(ctx context.Context, namespace, name string) ([]corev1.Pod, error)
	ServicePod(ctx context.Context, namespace, name string) (*corev1.Pod, error)
	ServiceAddress(ctx context.Context, namespace, name string) (string, error)
	ServicePortForward(ctx context.Context, namespace, name, address string, ports map[int]int, readyChan chan struct{}) error

	// PodExec and PodAttach use the terminal of this machine if tty is set. The
	// streams have to be files for that, or have a method "File() *os.File".
	PodExec(ctx context.Context, namespace, name, container string, command []string, tty bool, stdin io.Reader, stdout, stderr io.Writer) error
	PodAttach(ctx context.Context, namespace, name, container string, tty bool, stdin io.Reader, stdout, stderr io.Writer) error
	PodLogs(ctx context.Context, namespace, name, container string, follow bool, stdout io.Writer) error
	PodPortForward(ctx context.Context, namespace, name, address string, ports map[int]int, readyChan chan struct{}) error
	PodDial(ctx context.Context, namespace, name string, port int) (net.Conn, error)
	PodDialer(namespace, name string) (httpstream.Dialer, error)

	WaitForPod(ctx context.Context, namespace, name string) (*corev1.Pod, error)
	WaitForContainer(ctx context.Context, namespace, name, container string) (*corev1.Pod, error)
	WaitForService(ctx context.Context, namespace, name string) (*corev1.Service, error)

	ReadFileInPod(ctx context.Context, namespace, name, container, path string, w io.Writer) error
	CreateFileInPod(ctx context.Context, namespace, name, container, path string, r io.Reader) error
}

type Context struct {
	Name string

	Cluster   string
	Namespace string
}

func New() (Client, error) {
	return NewFromFile("", "")
}

// NewFromFile loads the given kubeconfig, or the files named by $KUBECONFIG or
// ~/.kube/config if it is empty. An empty context selects the current one.
func NewFromFile(kubeconfig, context string) (Client, error) {
	return newFromClientConfig(loadConfig(kubeconfig, context))
}

func NewFromBytes(kubeconfig []byte, context string) (Client, error) {
	raw, err := clientcmd.Load(kubeconfig)

	if err != nil {
		return nil, err
	}

	return newFromClientConfig(clientcmd.NewDefaultClientConfig(*raw, &clientcmd.ConfigOverrides{
		CurrentContext: context,
	}))
}

// loadConfig follows kubectl's loading rules: $KUBECONFIG may list several
// files to merge, and paths inside a kubeconfig are relative to that file.
func loadConfig(kubeconfig, context string) clientcmd.ClientConfig {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = kubeconfig

	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{
		CurrentContext: context,
	})
}

func newFromClientConfig(config clientcmd.ClientConfig) (Client, error) {
	restConfig, err := config.ClientConfig()

	if err != nil {
		if clientcmd.IsEmptyConfig(err) {
			return nil, errors.New("no kubeconfig found: pass --kubeconfig or set KUBECONFIG")
		}

		return nil, err
	}

	namespace, _, err := config.Namespace()

	if err != nil {
		return nil, err
	}

	return NewFromConfig(restConfig, namespace)
}

func NewFromConfig(config *rest.Config, namespace string) (Client, error) {
	config = rest.CopyConfig(config)

	// The defaults of 5 and 10 are meant for controllers. Use kubectl's, or
	// applying a large manifest takes minutes.
	if config.QPS == 0 && config.RateLimiter == nil {
		config.QPS = 50
		config.Burst = 300
	}

	if namespace == "" {
		namespace = metav1.NamespaceDefault
	}

	c, err := kubernetes.NewForConfig(config)

	if err != nil {
		return nil, err
	}

	dc, err := dynamic.NewForConfig(config)

	if err != nil {
		return nil, err
	}

	gc, err := gateway.NewForConfig(config)

	if err != nil {
		return nil, err
	}

	client := &client{
		config:    config,
		namespace: namespace,

		Interface: c,
		dynamic:   dc,

		gateway: gc,
	}

	return client, nil
}

func ContextsFromFile(kubeconfig string) ([]Context, error) {
	raw, err := loadConfig(kubeconfig, "").RawConfig()

	if err != nil {
		return nil, err
	}

	return contexts(raw), nil
}

func ContextsFromBytes(kubeconfig []byte) ([]Context, error) {
	raw, err := clientcmd.Load(kubeconfig)

	if err != nil {
		return nil, err
	}

	return contexts(*raw), nil
}

func contexts(config clientcmdapi.Config) []Context {
	contexts := make([]Context, 0, len(config.Contexts))

	for name, c := range config.Contexts {
		contexts = append(contexts, Context{
			Name: name,

			Cluster:   c.Cluster,
			Namespace: c.Namespace,
		})
	}

	slices.SortFunc(contexts, func(a, b Context) int {
		return cmp.Compare(a.Name, b.Name)
	})

	return contexts
}

type client struct {
	config    *rest.Config
	namespace string

	kubernetes.Interface
	dynamic dynamic.Interface

	gateway gateway.Interface
}

// ConfigPath returns the kubeconfig file to write changes to. $KUBECONFIG may
// list several: the first one that exists is used, or else the last.
func ConfigPath() string {
	return clientcmd.NewDefaultPathOptions().GetDefaultFilename()
}

func (c *client) Config() *rest.Config {
	return c.config
}

func (c *client) Namespace() string {
	return c.namespace
}

func (c *client) namespaceOr(namespace string) string {
	return cmp.Or(namespace, c.namespace)
}

func (c *client) Resource(resource schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return c.dynamic.Resource(resource)
}

func (c *client) GatewayV1() gatewayv1.GatewayV1Interface {
	return c.gateway.GatewayV1()
}
