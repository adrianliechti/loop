package kubernetes

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func fakeClient(objects ...runtime.Object) (*client, *fake.Clientset) {
	c := fake.NewClientset(objects...)

	return &client{namespace: "mine", Interface: c}, c
}

type podOption func(*corev1.Pod)

func newPod(name string, options ...podOption) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "mine", Labels: map[string]string{"app": "web"}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "main"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}

	for _, option := range options {
		option(pod)
	}

	return pod
}

func phase(phase corev1.PodPhase) podOption {
	return func(pod *corev1.Pod) { pod.Status.Phase = phase }
}

func ready(pod *corev1.Pod) {
	pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue})
}

func terminating(pod *corev1.Pod) {
	now := metav1.Now()
	pod.DeletionTimestamp = &now
}

func state(name string, state corev1.ContainerState) podOption {
	return func(pod *corev1.Pod) {
		pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{Name: name, State: state})
	}
}

func initState(name string, state corev1.ContainerState) podOption {
	return func(pod *corev1.Pod) {
		pod.Status.InitContainerStatuses = append(pod.Status.InitContainerStatuses, corev1.ContainerStatus{Name: name, State: state})
	}
}

func waiting(reason string) corev1.ContainerState {
	return corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: "because"}}
}

func terminated(code int32) corev1.ContainerState {
	return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Reason: "Error"}}
}

var running = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}

func TestPodConditions(t *testing.T) {
	pending := phase(corev1.PodPending)
	failed := phase(corev1.PodFailed)

	for _, tt := range []struct {
		name string
		pod  *corev1.Pod

		// What WaitForPod and WaitForContainer make of it: "done", "wait" or
		// a part of the error.
		ready, started string
	}{
		{"new", newPod("a", pending), "wait", "wait"},
		{"creating", newPod("a", pending, state("main", waiting("ContainerCreating"))), "wait", "wait"},
		{"running but not ready", newPod("a", state("main", running)), "wait", "done"},
		{"ready", newPod("a", ready, state("main", running)), "done", "done"},
		{"terminating", newPod("a", ready, terminating, state("main", running)), "wait", "done"},

		{"wrong image", newPod("a", pending, state("main", waiting("ErrImagePull"))), "ErrImagePull: because", "ErrImagePull: because"},
		{"wrong image of an init container", newPod("a", pending, initState("init", waiting("ImagePullBackOff")), state("main", waiting("PodInitializing"))), "container init: ImagePullBackOff", "container init: ImagePullBackOff"},
		{"crashing", newPod("a", state("main", waiting("CrashLoopBackOff"))), "CrashLoopBackOff", "CrashLoopBackOff"},
		{"other container crashing", newPod("a", state("main", running), state("other", waiting("CrashLoopBackOff"))), "container other", "done"},

		{"short-lived", newPod("a", phase(corev1.PodSucceeded), state("main", terminated(0))), "pod completed", "done"},
		{"failed", newPod("a", failed, state("main", terminated(3))), "container main exited with code 3", "done"},
		{"failed init container", newPod("a", failed, initState("init", terminated(1)), state("main", waiting("PodInitializing"))), "container init exited with code 1", "container init exited with code 1"},
		{"evicted", newPod("a", failed, func(pod *corev1.Pod) { pod.Status.Message = "low on memory" }), "low on memory", "low on memory"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			check := func(name, want string, done bool, err error) {
				t.Helper()

				got := "wait"

				if err != nil {
					got = err.Error()
				} else if done {
					got = "done"
				}

				if got != want && (err == nil || !strings.Contains(got, want)) {
					t.Errorf("%s: got %q, want %q", name, got, want)
				}
			}

			done, err := podReady(tt.pod)
			check("ready", tt.ready, done, err)

			done, err = containerStarted(tt.pod, "main")
			check("started", tt.started, done, err)
		})
	}
}

func TestWaitForPod(t *testing.T) {
	c, set := fakeClient()

	// It does not exist yet, and takes some steps to become ready.
	go func() {
		pods := set.CoreV1().Pods("mine")

		time.Sleep(50 * time.Millisecond)
		pods.Create(context.Background(), newPod("a", phase(corev1.PodPending)), metav1.CreateOptions{})
		time.Sleep(50 * time.Millisecond)
		pods.Update(context.Background(), newPod("a"), metav1.UpdateOptions{})
		time.Sleep(50 * time.Millisecond)
		pods.Update(context.Background(), newPod("a", ready), metav1.UpdateOptions{})
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	pod, err := c.WaitForPod(ctx, "", "a")

	if err != nil {
		t.Fatal(err)
	}

	if !IsPodReady(*pod) {
		t.Errorf("got %+v", pod.Status)
	}
}

func TestWaitForPodDeleted(t *testing.T) {
	c, set := fakeClient(newPod("a", phase(corev1.PodPending)))

	time.AfterFunc(100*time.Millisecond, func() {
		set.CoreV1().Pods("mine").Delete(context.Background(), "a", metav1.DeleteOptions{})
	})

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	if _, err := c.WaitForPod(ctx, "", "a"); err == nil || !strings.Contains(err.Error(), "deleted") {
		t.Errorf("got %v", err)
	}
}

func TestWaitForPodCancelled(t *testing.T) {
	c, _ := fakeClient(newPod("a", phase(corev1.PodPending)))

	cause := errors.New("connection lost")

	ctx, cancel := context.WithCancelCause(t.Context())
	time.AfterFunc(100*time.Millisecond, func() { cancel(cause) })

	// The reason is what helps, and not that waiting has ended.
	if pod, err := c.WaitForPod(ctx, "", "a"); pod != nil || !errors.Is(err, cause) {
		t.Errorf("got %v, %v", pod, err)
	}
}

func TestServiceReady(t *testing.T) {
	for name, tt := range map[string]struct {
		service corev1.Service
		want    bool
	}{
		"internal":        {corev1.Service{}, true},
		"pending":         {corev1.Service{Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer}}, false},
		"with IP":         {loadBalancer(corev1.LoadBalancerIngress{IP: "1.2.3.4"}), true},
		"with hostname":   {loadBalancer(corev1.LoadBalancerIngress{Hostname: "lb.example.com"}), true},
		"without address": {loadBalancer(corev1.LoadBalancerIngress{}), false},
	} {
		if got, err := serviceReady(&tt.service); got != tt.want || err != nil {
			t.Errorf("%s: got %v, %v", name, got, err)
		}
	}
}

func loadBalancer(ingress ...corev1.LoadBalancerIngress) corev1.Service {
	return corev1.Service{
		Spec:   corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, ClusterIP: "10.0.0.1"},
		Status: corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: ingress}},
	}
}

func TestServiceAddress(t *testing.T) {
	for name, tt := range map[string]struct {
		service corev1.Service
		want    string
	}{
		"internal":      {corev1.Service{Spec: corev1.ServiceSpec{ClusterIP: "10.0.0.1"}}, "10.0.0.1"},
		"load balancer": {loadBalancer(corev1.LoadBalancerIngress{IP: "1.2.3.4"}), "1.2.3.4"},
		"hostname":      {loadBalancer(corev1.LoadBalancerIngress{Hostname: "lb.example.com"}), "lb.example.com"},
		"pending":       {loadBalancer(), "10.0.0.1"},
		"external":      {corev1.Service{Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeExternalName, ExternalName: "example.com"}}, "example.com"},
		"headless":      {corev1.Service{Spec: corev1.ServiceSpec{ClusterIP: "None"}}, ""},
	} {
		if got, err := serviceAddress(&tt.service); got != tt.want || (err != nil) != (tt.want == "") {
			t.Errorf("%s: got %q, %v; want %q", name, got, err, tt.want)
		}
	}
}

func newService(name string, selector map[string]string, ports ...corev1.ServicePort) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "mine"},
		Spec:       corev1.ServiceSpec{Selector: selector, Ports: ports},
	}
}

func TestServicePod(t *testing.T) {
	web := map[string]string{"app": "web"}

	c, _ := fakeClient(
		newService("web", web),
		newService("none", map[string]string{"app": "none"}),
		newService("external", nil),

		newPod("a"),
		newPod("b", ready, terminating),
		newPod("c", ready),
		newPod("d", phase(corev1.PodPending)),
		newPod("e", ready, func(pod *corev1.Pod) { pod.Labels = nil }),
	)

	pod, err := c.ServicePod(t.Context(), "", "web")

	if err != nil || pod.Name != "c" {
		t.Errorf("got %v, %v", pod, err)
	}

	if _, err := c.ServicePod(t.Context(), "", "none"); err == nil {
		t.Error("no error for a service without pods")
	}

	// It must not lead to just any pod of the namespace.
	for _, f := range []func() error{
		func() error { _, err := c.ServicePod(t.Context(), "", "external"); return err },
		func() error { _, err := c.ServicePods(t.Context(), "", "external"); return err },
		func() error { return c.ServicePortForward(t.Context(), "", "external", "", nil, nil) },
	} {
		if err := f(); err == nil || !strings.Contains(err.Error(), "mine/external") {
			t.Errorf("got %v for a service without a selector", err)
		}
	}

	if _, err := c.ServicePod(t.Context(), "", "missing"); !IsNotFound(err) {
		t.Errorf("got %v for a missing service", err)
	}
}

func TestSelectPod(t *testing.T) {
	for name, tt := range map[string]struct {
		pods []corev1.Pod
		want string
	}{
		"none":               {nil, ""},
		"ready one":          {[]corev1.Pod{*newPod("a"), *newPod("b", ready)}, "b"},
		"fallback":           {[]corev1.Pod{*newPod("a", phase(corev1.PodPending)), *newPod("b"), *newPod("c")}, "b"},
		"only terminating":   {[]corev1.Pod{*newPod("a", ready, terminating)}, ""},
		"only completed one": {[]corev1.Pod{*newPod("a", phase(corev1.PodSucceeded))}, ""},
	} {
		if got, ok := SelectPod(tt.pods); got.Name != tt.want || ok != (tt.want != "") {
			t.Errorf("%s: got %q, %v; want %q", name, got.Name, ok, tt.want)
		}
	}
}

func TestContainers(t *testing.T) {
	pod := newPod("a", func(pod *corev1.Pod) {
		pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "other"})
		pod.Spec.InitContainers = []corev1.Container{{Name: "setup"}, {Name: "proxy", RestartPolicy: new(corev1.ContainerRestartPolicyAlways)}}
	}, state("main", running), initState("proxy", running))

	var names []string

	for _, c := range PodContainers(*pod) {
		names = append(names, c.Name)
	}

	if got := strings.Join(names, " "); got != "main other proxy" {
		t.Errorf("got %q", got)
	}

	for annotation, want := range map[string]string{"": "main", "other": "other", "missing": "main", "setup": "main"} {
		pod.Annotations = map[string]string{"kubectl.kubernetes.io/default-container": annotation}

		if got := DefaultContainer(*pod); got != want {
			t.Errorf("got %q for %q, want %q", got, annotation, want)
		}
	}

	if got := DefaultContainer(corev1.Pod{}); got != "" {
		t.Errorf("got %q without containers", got)
	}

	if ContainerState(*pod, "proxy").Running == nil || ContainerState(*pod, "other") != (corev1.ContainerState{}) {
		t.Error("wrong container state")
	}
}

func TestServicePorts(t *testing.T) {
	pod := newPod("a", func(pod *corev1.Pod) {
		pod.Spec.Containers[0].Ports = []corev1.ContainerPort{{Name: "http", ContainerPort: 8080}}
		pod.Spec.InitContainers = []corev1.Container{{
			Name:          "proxy",
			RestartPolicy: new(corev1.ContainerRestartPolicyAlways),
			Ports:         []corev1.ContainerPort{{Name: "metrics", ContainerPort: 9090}},
		}}
	})

	service := newService("web", nil,
		corev1.ServicePort{Port: 80, TargetPort: intstr.FromString("http")},
		corev1.ServicePort{Port: 81, TargetPort: intstr.FromInt32(8081), Protocol: corev1.ProtocolTCP},
		corev1.ServicePort{Port: 90, TargetPort: intstr.FromString("metrics")},
		corev1.ServicePort{Port: 53, TargetPort: intstr.FromInt32(53), Protocol: corev1.ProtocolUDP},
		corev1.ServicePort{Port: 99, TargetPort: intstr.FromString("gone")},
	)

	if got, want := ServicePortMap(*service, PodContainers(*pod)...), map[int]int{80: 8080, 81: 8081, 90: 9090}; !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}

	// 3000 is a port of the pod that the service does not publish.
	got, err := servicePortMappings(*service, *pod, map[int]int{1000: 80, 1001: 90, 1002: 3000})

	if want := map[int]int{1000: 8080, 1001: 9090, 1002: 3000}; err != nil || !maps.Equal(got, want) {
		t.Errorf("got %v, %v; want %v", got, err, want)
	}

	for _, port := range []int{53, 99} {
		if got, err := servicePortMappings(*service, *pod, map[int]int{1000: port}); err == nil {
			t.Errorf("got %v for port %d, which leads nowhere", got, port)
		}
	}
}

func TestPodCIDR(t *testing.T) {
	node := func(name string, cidrs ...string) runtime.Object {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.NodeSpec{PodCIDRs: cidrs}}
	}

	for name, tt := range map[string]struct {
		nodes []runtime.Object
		want  string
	}{
		"one node":      {[]runtime.Object{node("a", "10.244.0.0/24")}, "10.244.0.0/24"},
		"several nodes": {[]runtime.Object{node("a", "10.244.0.0/24"), node("b", "10.244.1.0/24"), node("c", "10.244.5.0/24")}, "10.244.0.0/21"},
		"dual stack":    {[]runtime.Object{node("a", "fd00::/64", "10.244.3.0/24")}, "10.244.3.0/24"},
		"far apart":     {[]runtime.Object{node("a", "10.0.0.0/24"), node("b", "192.168.0.0/24")}, "0.0.0.0/0"},
		"none":          {[]runtime.Object{node("a")}, ""},
	} {
		c, _ := fakeClient(tt.nodes...)

		if got, err := c.PodCIDR(t.Context()); got != tt.want || (err != nil) != (tt.want == "") {
			t.Errorf("%s: got %q, %v; want %q", name, got, err, tt.want)
		}
	}
}

func TestServiceCIDR(t *testing.T) {
	c, _ := fakeClient(&networkingv1.ServiceCIDR{
		ObjectMeta: metav1.ObjectMeta{Name: "kubernetes"},
		Spec:       networkingv1.ServiceCIDRSpec{CIDRs: []string{"fd00::/112", "10.96.0.0/16"}},
	})

	if got, err := c.ServiceCIDR(t.Context()); err != nil || got != "10.96.0.0/16" {
		t.Errorf("got %q, %v", got, err)
	}

	// Older versions only tell in an error message.
	for message, want := range map[string]string{
		"failed to allocate IP 1.1.1.1: the provided IP (1.1.1.1) is not in the valid range. The range of valid IPs is 10.43.0.0/16": "10.43.0.0/16",
		"the range of valid IPs is unknown": "",
	} {
		c, set := fakeClient()

		set.PrependReactor("create", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewBadRequest(message)
		})

		if got, err := c.ServiceCIDR(t.Context()); got != want || (err != nil) != (want == "") {
			t.Errorf("got %q, %v; want %q", got, err, want)
		}
	}
}
