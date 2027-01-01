package kubernetes

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

// apiServer accepts every object of the kinds it knows.
type apiServer struct {
	*httptest.Server

	mu sync.Mutex

	resources map[string][]metav1.APIResource

	// discovered is called before each time the kinds are listed.
	discovered func()

	// applied has the path of each object, and bodies what was sent.
	applied []string
	bodies  []string
}

func newAPIServer(t *testing.T) (*apiServer, Client) {
	t.Helper()

	verbs := metav1.Verbs{"patch"}

	s := &apiServer{
		resources: map[string][]metav1.APIResource{
			"v1": {
				{Name: "configmaps", Kind: "ConfigMap", Namespaced: true, Verbs: verbs},
				{Name: "namespaces", Kind: "Namespace", Verbs: verbs},
			},

			"apiextensions.k8s.io/v1": {
				{Name: "customresourcedefinitions", Kind: "CustomResourceDefinition", Verbs: verbs},
			},
		},
	}

	s.Server = httptest.NewServer(s)
	t.Cleanup(s.Close)

	c, err := NewFromConfig(&rest.Config{Host: s.URL}, "mine")

	if err != nil {
		t.Fatal(err)
	}

	return s, c
}

func (s *apiServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")

	if r.Method == http.MethodPatch {
		body, _ := io.ReadAll(r.Body)

		if strings.Contains(string(body), "reject") {
			w.WriteHeader(http.StatusUnprocessableEntity)
			json.NewEncoder(w).Encode(metav1.Status{Status: metav1.StatusFailure, Code: 422, Message: "rejected"})

			return
		}

		s.applied = append(s.applied, r.URL.Path+"?"+r.URL.Query().Get("fieldManager"))
		s.bodies = append(s.bodies, string(body))

		w.Write(body)

		return
	}

	switch path := strings.Trim(r.URL.Path, "/"); path {
	case "api":
		if s.discovered != nil {
			s.discovered()
		}

		json.NewEncoder(w).Encode(metav1.APIVersions{Versions: []string{"v1"}})

	case "apis":
		var list metav1.APIGroupList

		for gv := range s.resources {
			if group, version, ok := strings.Cut(gv, "/"); ok {
				v := metav1.GroupVersionForDiscovery{GroupVersion: gv, Version: version}
				list.Groups = append(list.Groups, metav1.APIGroup{Name: group, Versions: []metav1.GroupVersionForDiscovery{v}, PreferredVersion: v})
			}
		}

		json.NewEncoder(w).Encode(list)

	default:
		gv := strings.TrimPrefix(strings.TrimPrefix(path, "apis/"), "api/")
		resources, ok := s.resources[gv]

		if !ok {
			http.NotFound(w, r)
			return
		}

		json.NewEncoder(w).Encode(metav1.APIResourceList{GroupVersion: gv, APIResources: resources})
	}
}

const configMap = `{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "json"}}`

func TestApply(t *testing.T) {
	const path = "/api/v1/namespaces/"

	for _, tt := range []struct {
		name string

		namespace string
		manifest  string

		want []string
	}{
		{"empty", "", "", nil},
		{"comments", "", "# a\n---\n# b\n---\n", nil},
		{"json", "", configMap, []string{path + "mine/configmaps/json"}},
		{"default namespace", "", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n", []string{path + "mine/configmaps/a"}},
		{"namespace", "other", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n", []string{path + "other/configmaps/a"}},
		{"namespace of the object", "other", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n  namespace: its-own\n", []string{path + "its-own/configmaps/a"}},
		{
			"several in order", "",
			"# header\n---\napiVersion: v1\nkind: Namespace\nmetadata:\n  name: new\n---\n\n---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\n  namespace: new\n",
			[]string{path + "new", path + "new/configmaps/a"},
		},
		{
			// "kubectl get -o yaml" adds one where there is none.
			"cluster-wide object with a namespace", "",
			"apiVersion: v1\nkind: Namespace\nmetadata:\n  name: new\n  namespace: x\n",
			[]string{path + "new"},
		},
		{
			"list", "",
			"apiVersion: v1\nkind: List\nitems:\n- " + configMap + "\n- apiVersion: v1\n  kind: Namespace\n  metadata: {name: new}\n",
			[]string{path + "mine/configmaps/json", path + "new"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, c := newAPIServer(t)

			if err := c.Apply(t.Context(), tt.namespace, strings.NewReader(tt.manifest)); err != nil {
				t.Fatal(err)
			}

			for i := range tt.want {
				tt.want[i] += "?" + fieldManager
			}

			if !slices.Equal(s.applied, tt.want) {
				t.Errorf("got %v, want %v", s.applied, tt.want)
			}
		})
	}
}

func TestApplyErrors(t *testing.T) {
	for name, tt := range map[string]struct {
		manifest string
		want     []string
	}{
		"unknown kind": {"apiVersion: example.com/v1\nkind: Widget\nmetadata:\n  name: w", []string{"Widget", `"w"`}},
		"rejected":     {"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: a\ndata:\n  x: reject", []string{"ConfigMap", `"a"`, "rejected"}},
		"no kind":      {"apiVersion: v1\nmetadata:\n  name: a", []string{"Kind"}},
		"not yaml":     {"a: b: c", nil},
	} {
		t.Run(name, func(t *testing.T) {
			_, c := newAPIServer(t)

			err := c.Apply(t.Context(), "", strings.NewReader(tt.manifest))

			if err == nil {
				t.Fatal("no error")
			}

			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%q does not mention %s", err, want)
				}
			}
		})
	}
}

// Manifests like the ones of the Gateway API or cert-manager contain
// definitions along with objects of them, which the cluster takes a moment to
// get to know.
func TestApplyDefinition(t *testing.T) {
	s, c := newAPIServer(t)

	attempts := 0

	s.discovered = func() {
		if attempts++; attempts == 3 {
			s.resources["example.com/v1"] = []metav1.APIResource{{Name: "widgets", Kind: "Widget", Namespaced: true, Verbs: metav1.Verbs{"patch"}}}
		}
	}

	manifest := "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: widgets.example.com\n---\napiVersion: example.com/v1\nkind: Widget\nmetadata:\n  name: w\n"

	if err := c.Apply(t.Context(), "", strings.NewReader(manifest)); err != nil {
		t.Fatal(err)
	}

	if len(s.applied) != 2 || !strings.HasPrefix(s.applied[1], "/apis/example.com/v1/namespaces/mine/widgets/w") {
		t.Errorf("got %v", s.applied)
	}
}

func TestApplyFileAndURL(t *testing.T) {
	s, c := newAPIServer(t)

	if err := c.ApplyFile(t.Context(), "", write(t, filepath.Join(t.TempDir(), "a.json"), configMap)); err != nil {
		t.Error(err)
	}

	if err := c.ApplyFile(t.Context(), "", filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("no error for a missing file")
	}

	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/a.json" {
			http.NotFound(w, r)
			return
		}

		io.WriteString(w, configMap)
	}))

	defer web.Close()

	if err := c.ApplyURL(t.Context(), "", web.URL+"/a.json"); err != nil {
		t.Error(err)
	}

	// The error page must not be taken for a manifest.
	if err := c.ApplyURL(t.Context(), "", web.URL+"/b.json"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("got %v for a missing page", err)
	}

	if len(s.applied) != 2 {
		t.Errorf("got %v", s.applied)
	}
}
