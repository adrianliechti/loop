package kubernetes

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/restmapper"
)

// fieldManager identifies the fields set by Apply. The cluster remembers it, so
// another name would leave existing resources with two owners.
const fieldManager = "platform"

// Apply creates or updates the resources of a YAML or JSON stream, in order.
// The namespace is for resources that do not name one.
func (c *client) Apply(ctx context.Context, namespace string, reader io.Reader) error {
	return newApplier(c, c.Discovery(), c.namespaceOr(namespace)).apply(ctx, reader)
}

func (c *client) ApplyFile(ctx context.Context, namespace, path string) error {
	f, err := os.Open(path)

	if err != nil {
		return err
	}

	defer f.Close()

	return c.Apply(ctx, namespace, f)
}

func (c *client) ApplyURL(ctx context.Context, namespace, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)

	if err != nil {
		return err
	}

	resp, err := http.DefaultClient.Do(req)

	if err != nil {
		return err
	}

	defer resp.Body.Close()

	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("unexpected status %s fetching %s", resp.Status, url)
	}

	return c.Apply(ctx, namespace, resp.Body)
}

type applier struct {
	client dynamic.Interface
	mapper *restmapper.DeferredDiscoveryRESTMapper

	namespace string

	// definitions is set once there may be kinds the cluster does not serve yet.
	definitions bool
}

func newApplier(client dynamic.Interface, discovery discovery.DiscoveryInterface, namespace string) *applier {
	return &applier{
		client: client,
		mapper: restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(discovery)),

		namespace: namespace,
	}
}

func (a *applier) apply(ctx context.Context, reader io.Reader) error {
	decoder := yaml.NewYAMLOrJSONDecoder(reader, 4096)

	for {
		var doc runtime.RawExtension

		if err := decoder.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}

			return err
		}

		raw := bytes.TrimSpace(doc.Raw)

		// Nothing but comments between two separators
		if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
			continue
		}

		obj := &unstructured.Unstructured{}

		if err := obj.UnmarshalJSON(raw); err != nil {
			return err
		}

		if !obj.IsList() {
			if err := a.applyObject(ctx, obj); err != nil {
				return err
			}

			continue
		}

		if err := obj.EachListItem(func(item runtime.Object) error {
			return a.applyObject(ctx, item.(*unstructured.Unstructured))
		}); err != nil {
			return err
		}
	}
}

func (a *applier) applyObject(ctx context.Context, obj *unstructured.Unstructured) error {
	gvk := obj.GroupVersionKind()

	mapping, err := a.mapping(ctx, gvk)

	if err != nil {
		return fmt.Errorf("could not apply %s %q: %w", gvk.Kind, obj.GetName(), err)
	}

	var resource dynamic.ResourceInterface = a.client.Resource(mapping.Resource)

	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		if obj.GetNamespace() == "" {
			obj.SetNamespace(a.namespace)
		}

		resource = a.client.Resource(mapping.Resource).Namespace(obj.GetNamespace())
	}

	if _, err := resource.Apply(ctx, obj.GetName(), obj, metav1.ApplyOptions{
		Force:        true,
		FieldManager: fieldManager,
	}); err != nil {
		return fmt.Errorf("could not apply %s %q: %w", gvk.Kind, obj.GetName(), err)
	}

	if gvk.Group == "apiextensions.k8s.io" {
		a.definitions = true
	}

	return nil
}

// mapping finds the resource of a kind. If a definition was applied before, it
// gives the cluster a moment to serve it.
func (a *applier) mapping(ctx context.Context, gvk schema.GroupVersionKind) (*meta.RESTMapping, error) {
	mapping, err := a.mapper.RESTMapping(gvk.GroupKind(), gvk.Version)

	if !a.definitions || !meta.IsNoMatchError(err) {
		return mapping, err
	}

	if pollErr := wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 30*time.Second, false, func(ctx context.Context) (bool, error) {
		a.mapper.Reset()
		mapping, err = a.mapper.RESTMapping(gvk.GroupKind(), gvk.Version)

		return !meta.IsNoMatchError(err), nil
	}); pollErr != nil && ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}

	return mapping, err
}
