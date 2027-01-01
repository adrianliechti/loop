package docker

import (
	"context"
	"time"

	"github.com/adrianliechti/loop/pkg/kubernetes"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type Daemon struct {
	Name      string
	Namespace string

	Ready   bool
	Created time.Time
}

type ListOptions struct {
	Namespace string
}

func List(ctx context.Context, client kubernetes.Client, options *ListOptions) ([]Daemon, error) {
	if options == nil {
		options = new(ListOptions)
	}

	// Default like Connect/Delete do, so List never shows daemons in other
	// namespaces that those commands would then fail to find.
	if options.Namespace == "" {
		options.Namespace = client.Namespace()
	}

	// Not the pods, since a daemon whose pod cannot start must still be found.
	statefulsets, err := client.AppsV1().StatefulSets(options.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: resourceLabelSelector,
	})

	if err != nil {
		return nil, err
	}

	var result []Daemon

	for _, s := range statefulsets.Items {
		name := s.Labels[resourceLabelSelector]

		if name == "" {
			continue
		}

		result = append(result, Daemon{
			Name:      name,
			Namespace: s.Namespace,

			Ready:   s.Status.ReadyReplicas > 0,
			Created: s.CreationTimestamp.Time,
		})
	}

	return result, nil
}
