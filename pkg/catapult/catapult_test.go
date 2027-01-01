package catapult

import (
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

func TestHosts(t *testing.T) {
	c := &Catapult{options: CatapultOptions{Scope: "mine"}}

	for _, tt := range []struct {
		name, namespace string
		want            []string
	}{
		{"web", "mine", []string{"web", "web.mine", "web.mine.svc", "web.mine.svc.cluster.local"}},

		// A short name would be ambiguous.
		{"web", "other", []string{"web.other", "web.other.svc", "web.other.svc.cluster.local"}},
		{"db-0.db", "mine", []string{"db-0.db", "db-0.db.mine", "db-0.db.mine.svc", "db-0.db.mine.svc.cluster.local"}},
	} {
		if got := c.hosts(tt.name, tt.namespace); !slices.Equal(got, tt.want) {
			t.Errorf("got %v for %s in %s, want %v", got, tt.name, tt.namespace, tt.want)
		}
	}
}

func TestSelectPods(t *testing.T) {
	pod := func(name string, change func(*corev1.Pod)) corev1.Pod {
		p := corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "mine", Labels: map[string]string{"app": "web", "pod": name}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}

		if change != nil {
			change(&p)
		}

		return p
	}

	pods := []corev1.Pod{
		pod("a", nil),
		pod("pending", func(p *corev1.Pod) { p.Status.Phase = corev1.PodPending }),
		pod("terminating", func(p *corev1.Pod) { p.DeletionTimestamp = &metav1.Time{Time: time.Now()} }),
		pod("other-namespace", func(p *corev1.Pod) { p.Namespace = "other" }),
		pod("other-app", func(p *corev1.Pod) { p.Labels["app"] = "db" }),
		pod("b", nil),
	}

	var names []string

	for _, p := range selectPods(pods, "mine", labels.SelectorFromSet(labels.Set{"app": "web"})) {
		names = append(names, p.Name)
	}

	if want := []string{"a", "b"}; !slices.Equal(names, want) {
		t.Errorf("got %v, want %v", names, want)
	}
}
