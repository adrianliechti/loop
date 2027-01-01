package docker

import (
	"context"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/loop/internal/kubetest"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

// Whoever can reach the API of a privileged daemon is root on the node. So it
// must not be available to other pods.
func TestTemplateIsNotExposed(t *testing.T) {
	s := templateStatefulSet(&CreateOptions{Name: "a"})
	c := s.Spec.Template.Spec.Containers[0]

	// Otherwise the entrypoint of the image adds addresses of its own.
	if len(c.Args) == 0 || c.Args[0] != "dockerd" {
		t.Fatalf("got %v", c.Args)
	}

	for _, arg := range c.Args {
		host, ok := strings.CutPrefix(arg, "--host=")

		if ok && !strings.HasPrefix(host, "unix://") && !strings.HasPrefix(host, "tcp://127.0.0.1:") {
			t.Errorf("daemon listens on %s", host)
		}
	}

	if s.Spec.Template.Spec.HostNetwork || slices.ContainsFunc(s.Spec.Template.Spec.Containers, func(c corev1.Container) bool { return len(c.Ports) > 0 }) {
		t.Error("ports are published")
	}
}

func TestListAndDelete(t *testing.T) {
	daemon := func(namespace, name string, ready int32) []runtime.Object {
		meta := metav1.ObjectMeta{Name: resourceName(name), Namespace: namespace, Labels: resourceLabels(name)}

		return []runtime.Object{
			&appsv1.StatefulSet{ObjectMeta: meta, Status: appsv1.StatefulSetStatus{ReadyReplicas: ready}},
			&corev1.PersistentVolumeClaim{ObjectMeta: meta},
		}
	}

	objects := slices.Concat(daemon("mine", "one", 1), daemon("mine", "two", 0), daemon("other", "three", 1))
	objects = append(objects, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "mine"}})

	// Just deleted, but its pod has not ended yet
	now := metav1.Now()

	objects = append(objects, &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
		Name: "old", Namespace: "mine", Labels: resourceLabels("old"), DeletionTimestamp: &now, Finalizers: []string{"kubernetes.io/pvc-protection"},
	}})

	client := kubetest.New(objects...)

	names := func(namespace string) string {
		t.Helper()

		daemons, err := List(t.Context(), client, &ListOptions{Namespace: namespace})

		if err != nil {
			t.Fatal(err)
		}

		var result []string

		for _, d := range daemons {
			if d.Ready != (d.Name != "two") {
				t.Errorf("got %+v", d)
			}

			result = append(result, d.Namespace+"/"+d.Name)
		}

		slices.Sort(result)

		return strings.Join(result, " ")
	}

	// One that is not ready has to be found as well, or nobody could delete it.
	if got := names(""); got != "mine/one mine/two" {
		t.Errorf("got %q", got)
	}

	if got := names("other"); got != "other/three" {
		t.Errorf("got %q", got)
	}

	if err := Delete(t.Context(), client, "", "three"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("got %v for one of another namespace", err)
	}

	if err := Delete(t.Context(), client, "", "old"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("got %v for one that is already deleted", err)
	}

	client.Set.ClearActions()

	if err := Delete(t.Context(), client, "", "ONE"); err != nil {
		t.Error(err)
	}

	// Volumes would stay forever, as the cluster does not delete them along.
	deleted := make(map[string]string)

	for _, action := range client.Set.Actions() {
		if d, ok := action.(k8stesting.DeleteCollectionAction); ok {
			deleted[d.GetResource().Resource] = d.GetNamespace() + " " + d.GetListRestrictions().Labels.String()
		}
	}

	want := map[string]string{"statefulsets": "mine loop.cluster.local/docker=one", "persistentvolumeclaims": "mine loop.cluster.local/docker=one"}

	if !maps.Equal(deleted, want) {
		t.Errorf("deleted %v, want %v", deleted, want)
	}
}

func TestWaitForDocker(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")

	if err != nil {
		t.Fatal(err)
	}

	defer l.Close()

	attempts := 0

	go http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts++; r.URL.Path != "/_ping" || attempts < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}

		io.WriteString(w, "OK")
	}))

	refused := true

	dial := func(ctx context.Context) (net.Conn, error) {
		if refused {
			refused = false
			return nil, errors.New("connection refused")
		}

		return net.Dial("tcp", l.Addr().String())
	}

	if err := waitForDocker(t.Context(), dial); err != nil {
		t.Error(err)
	}

	enough := errors.New("enough")

	ctx, cancel := context.WithCancelCause(t.Context())
	time.AfterFunc(50*time.Millisecond, func() { cancel(enough) })

	if err := waitForDocker(ctx, func(context.Context) (net.Conn, error) { return nil, errors.New("connection refused") }); !errors.Is(err, enough) {
		t.Errorf("got %v", err)
	}
}
