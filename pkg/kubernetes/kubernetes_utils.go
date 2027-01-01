package kubernetes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/tools/cache"
	watchtools "k8s.io/client-go/tools/watch"
)

//go:fix inline
func Ptr[T any](v T) *T {
	return new(v)
}

func Deref[T any](ptr *T, def T) T {
	if ptr != nil {
		return *ptr
	}

	return def
}

// ServicePods returns the running pods behind a service.
func (c *client) ServicePods(ctx context.Context, namespace, name string) ([]corev1.Pod, error) {
	service, err := c.CoreV1().Services(c.namespaceOr(namespace)).Get(ctx, name, metav1.GetOptions{})

	if err != nil {
		return nil, err
	}

	return c.servicePods(ctx, service)
}

func (c *client) servicePods(ctx context.Context, service *corev1.Service) ([]corev1.Pod, error) {
	// An empty selector would match every pod of the namespace.
	if len(service.Spec.Selector) == 0 {
		return nil, fmt.Errorf("service %s/%s does not select any pods", service.Namespace, service.Name)
	}

	pods, err := c.CoreV1().Pods(service.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector: "status.phase=Running",
		LabelSelector: labels.SelectorFromSet(service.Spec.Selector).String(),
	})

	if err != nil {
		return nil, err
	}

	return pods.Items, nil
}

// ServicePod returns the best pod behind a service, as picked by SelectPod.
func (c *client) ServicePod(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	service, err := c.CoreV1().Services(c.namespaceOr(namespace)).Get(ctx, name, metav1.GetOptions{})

	if err != nil {
		return nil, err
	}

	pods, err := c.servicePods(ctx, service)

	if err != nil {
		return nil, err
	}

	pod, ok := SelectPod(pods)

	if !ok {
		return nil, noPodError(service)
	}

	return &pod, nil
}

func noPodError(service *corev1.Service) error {
	return fmt.Errorf("no running pod found for service %s/%s", service.Namespace, service.Name)
}

// ServiceAddress returns the IP or hostname a service is reachable at. That is
// the one of its load balancer if it has any, and else the one in the cluster.
func (c *client) ServiceAddress(ctx context.Context, namespace, name string) (string, error) {
	service, err := c.CoreV1().Services(c.namespaceOr(namespace)).Get(ctx, name, metav1.GetOptions{})

	if err != nil {
		return "", err
	}

	return serviceAddress(service)
}

func serviceAddress(service *corev1.Service) (string, error) {
	switch service.Spec.Type {
	case corev1.ServiceTypeLoadBalancer:
		for _, ingress := range service.Status.LoadBalancer.Ingress {
			if address := cmp.Or(ingress.IP, ingress.Hostname); address != "" {
				return address, nil
			}
		}

	case corev1.ServiceTypeExternalName:
		return service.Spec.ExternalName, nil
	}

	if ip := service.Spec.ClusterIP; ip != "" && ip != corev1.ClusterIPNone {
		return ip, nil
	}

	return "", fmt.Errorf("service %s/%s does not have an address", service.Namespace, service.Name)
}

// DefaultContainer returns the name of the container that commands are meant
// for if they do not name one, following kubectl.
func DefaultContainer(pod corev1.Pod) string {
	name := pod.Annotations["kubectl.kubernetes.io/default-container"]

	for _, c := range PodContainers(pod) {
		if c.Name == name {
			return name
		}
	}

	if len(pod.Spec.Containers) == 0 {
		return ""
	}

	return pod.Spec.Containers[0].Name
}

// PodContainers returns the containers that run side by side, which includes
// sidecars declared as init containers.
func PodContainers(pod corev1.Pod) []corev1.Container {
	result := slices.Clone(pod.Spec.Containers)

	for _, c := range pod.Spec.InitContainers {
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			result = append(result, c)
		}
	}

	return result
}

// IsPodReady reports whether a pod is a usable forward target rather than one
// that merely reports Running: a pod that is still starting up, failing its
// readiness probe, or draining during its termination grace period accepts
// connections it cannot serve.
func IsPodReady(pod corev1.Pod) bool {
	if pod.DeletionTimestamp != nil {
		return false
	}

	if pod.Status.Phase != corev1.PodRunning {
		return false
	}

	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue
		}
	}

	return false
}

// SelectPod picks the pod a service's tunnel targets. Terminating pods are
// skipped and ready ones preferred, but a running-but-unready pod is still
// returned as a last resort: callers drop the tunnel when this returns false,
// and for a single-replica workload that would pull the service's hosts entry
// out and put it back on every restart.
func SelectPod(pods []corev1.Pod) (corev1.Pod, bool) {
	var fallback *corev1.Pod

	for i := range pods {
		pod := &pods[i]

		if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning {
			continue
		}

		if IsPodReady(*pod) {
			return *pod, true
		}

		if fallback == nil {
			fallback = pod
		}
	}

	if fallback != nil {
		return *fallback, true
	}

	return corev1.Pod{}, false
}

// ServicePortMap maps each of the service's TCP ports to the container port it
// targets, resolving named targetPorts against the given containers. Non-TCP
// ports are skipped: everything consuming this mapping tunnels over a
// port-forward, which cannot carry UDP or SCTP.
func ServicePortMap(service corev1.Service, containers ...corev1.Container) map[int]int {
	ports := make(map[int]int)

	for _, port := range service.Spec.Ports {
		if port.Protocol != "" && port.Protocol != corev1.ProtocolTCP {
			continue
		}

		servicePort := int(port.Port)
		containerPort := 0

		for _, c := range containers {
			for _, p := range c.Ports {
				if p.Name != "" && p.Name == port.TargetPort.String() {
					containerPort = int(p.ContainerPort)
				}
			}
		}

		if port.TargetPort.IntVal > 0 {
			containerPort = int(port.TargetPort.IntVal)
		}

		if servicePort > 0 && containerPort > 0 {
			ports[servicePort] = containerPort
		}
	}

	return ports
}

// WaitForPod waits until the pod is ready. It fails if the pod completes or is
// deleted first, or if it cannot start.
func (c *client) WaitForPod(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	return c.waitForPod(ctx, namespace, name, podReady)
}

// WaitForContainer waits until a container runs, whether it is ready or not. A
// short-lived one may have finished by then, which is not an error.
func (c *client) WaitForContainer(ctx context.Context, namespace, name, container string) (*corev1.Pod, error) {
	return c.waitForPod(ctx, namespace, name, func(pod *corev1.Pod) (bool, error) {
		return containerStarted(pod, container)
	})
}

func (c *client) waitForPod(ctx context.Context, namespace, name string, condition func(*corev1.Pod) (bool, error)) (*corev1.Pod, error) {
	namespace = c.namespaceOr(namespace)

	var unscheduled string

	return waitFor(ctx, c.CoreV1().Pods(namespace), name, func(pod *corev1.Pod) (bool, error) {
		// Not an error, since a node may still be added, but the reason this
		// takes so long.
		if message := unschedulable(pod); message != unscheduled {
			unscheduled = message

			if message != "" {
				slog.WarnContext(ctx, "pod cannot be scheduled yet", "namespace", namespace, "pod", name, "reason", message)
			}
		}

		return condition(pod)
	})
}

// listWatcher is what the generated clients of all resources have in common.
type listWatcher[L runtime.Object] interface {
	List(ctx context.Context, options metav1.ListOptions) (L, error)
	Watch(ctx context.Context, options metav1.ListOptions) (watch.Interface, error)
}

// waitFor waits for a resource to meet a condition. It may not exist yet, but
// must not be deleted.
func waitFor[T, L runtime.Object](ctx context.Context, client listWatcher[L], name string, condition func(T) (bool, error)) (T, error) {
	var result T

	selector := fields.OneTermEqualSelector("metadata.name", name).String()

	lw := &cache.ListWatch{
		ListWithContextFunc: func(ctx context.Context, options metav1.ListOptions) (runtime.Object, error) {
			options.FieldSelector = selector
			return client.List(ctx, options)
		},

		WatchFuncWithContext: func(ctx context.Context, options metav1.ListOptions) (watch.Interface, error) {
			options.FieldSelector = selector
			return client.Watch(ctx, options)
		},
	}

	kind := reflect.New(reflect.TypeFor[T]().Elem()).Interface().(T)

	_, err := watchtools.UntilWithSync(ctx, lw, kind, nil, func(event watch.Event) (bool, error) {
		if event.Type == watch.Deleted {
			return false, fmt.Errorf("%s was deleted", name)
		}

		obj, ok := event.Object.(T)

		if !ok {
			return false, nil
		}

		result = obj

		return condition(obj)
	})

	if err != nil {
		var zero T
		return zero, contextError(ctx, err)
	}

	return result, nil
}

// contextError returns the reason ctx ended in place of the generic "timed out
// waiting for the condition" that the watch tools report for it.
func contextError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}

	return err
}

func unschedulable(pod *corev1.Pod) string {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse {
			return cond.Message
		}
	}

	return ""
}

// terminalContainerWaitReasons are container Waiting reasons that won't
// resolve on their own — surfacing them as errors avoids hanging WaitForPod
// indefinitely on a pod that will never become ready.
var terminalContainerWaitReasons = map[string]struct{}{
	"ImagePullBackOff":           {},
	"ErrImagePull":               {},
	"InvalidImageName":           {},
	"CreateContainerConfigError": {},
	"CreateContainerError":       {},
	"RunContainerError":          {},
	"CrashLoopBackOff":           {},
}

func containerFailed(pod *corev1.Pod) error {
	for _, cs := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
		if cs.State.Waiting == nil {
			continue
		}

		reason := cs.State.Waiting.Reason

		if _, terminal := terminalContainerWaitReasons[reason]; terminal {
			return fmt.Errorf("container %s: %s: %s", cs.Name, reason, cs.State.Waiting.Message)
		}
	}

	return nil
}

// podCompleted describes why a pod ended that was supposed to keep running.
func podCompleted(pod *corev1.Pod) error {
	for _, cs := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
		if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
			return fmt.Errorf("pod completed: container %s exited with code %d (%s)", cs.Name, t.ExitCode, t.Reason)
		}
	}

	if message := cmp.Or(pod.Status.Message, pod.Status.Reason); message != "" {
		return fmt.Errorf("pod completed: %s", message)
	}

	return errors.New("pod completed")
}

func podReady(pod *corev1.Pod) (bool, error) {
	switch pod.Status.Phase {
	case corev1.PodFailed, corev1.PodSucceeded:
		return false, podCompleted(pod)

	case corev1.PodRunning:
		if IsPodReady(*pod) {
			return true, nil
		}
	}

	return false, containerFailed(pod)
}

func containerStarted(pod *corev1.Pod, name string) (bool, error) {
	if state := ContainerState(*pod, name); state.Running != nil || state.Terminated != nil {
		return true, nil
	}

	// Evicted or rejected by the node, or another container was in the way
	if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
		return false, podCompleted(pod)
	}

	return false, containerFailed(pod)
}

// ContainerState returns the state of a container, which is empty if the
// cluster has not reported any yet.
func ContainerState(pod corev1.Pod, name string) corev1.ContainerState {
	for _, cs := range slices.Concat(pod.Status.ContainerStatuses, pod.Status.InitContainerStatuses) {
		if cs.Name == name {
			return cs.State
		}
	}

	return corev1.ContainerState{}
}

// WaitForService waits until the service exists and, if it is of the type
// LoadBalancer, has an address.
func (c *client) WaitForService(ctx context.Context, namespace, name string) (*corev1.Service, error) {
	return waitFor(ctx, c.CoreV1().Services(c.namespaceOr(namespace)), name, serviceReady)
}

func serviceReady(service *corev1.Service) (bool, error) {
	if service.Spec.Type != corev1.ServiceTypeLoadBalancer {
		return true, nil
	}

	// Managed load balancers may publish only a Hostname (e.g. AWS NLB/ELB)
	// instead of an IP, so accept either.
	return slices.ContainsFunc(service.Status.LoadBalancer.Ingress, func(ingress corev1.LoadBalancerIngress) bool {
		return ingress.IP != "" || ingress.Hostname != ""
	}), nil
}
