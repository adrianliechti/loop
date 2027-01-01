package docker

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/adrianliechti/go-cli"
	"github.com/adrianliechti/loop/pkg/kubernetes"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func Delete(ctx context.Context, client kubernetes.Client, namespace, name string) error {
	if namespace == "" {
		namespace = client.Namespace()
	}

	labelSelector := metav1.FormatLabelSelector(&metav1.LabelSelector{
		MatchLabels: resourceLabels(name),
	})

	listOptions := metav1.ListOptions{
		LabelSelector: labelSelector,
	}

	deleteOptions := metav1.DeleteOptions{}

	var result error

	// Deleting a collection succeeds even if it is empty, so tell a mistyped
	// name apart. Volumes may be left over from an earlier, incomplete deletion,
	// but those that only wait for their pod to end are as good as gone.
	statefulsets, err := client.AppsV1().StatefulSets(namespace).List(ctx, listOptions)

	if err != nil {
		return err
	}

	volumes, err := client.CoreV1().PersistentVolumeClaims(namespace).List(ctx, listOptions)

	if err != nil {
		return err
	}

	volumes.Items = slices.DeleteFunc(volumes.Items, func(v corev1.PersistentVolumeClaim) bool {
		return v.DeletionTimestamp != nil
	})

	if len(statefulsets.Items) == 0 && len(volumes.Items) == 0 {
		return fmt.Errorf("docker instance %q not found in namespace %q", name, namespace)
	}

	cli.Infof("★ Deleting daemon (%s/%s)...", namespace, name)

	// Pods are owned by the StatefulSet and deleted via cascade. PVCs are
	// created from VolumeClaimTemplates but are *not* garbage-collected when
	// the StatefulSet is deleted, so they need an explicit cleanup pass.
	if err := client.AppsV1().StatefulSets(namespace).DeleteCollection(ctx, deleteOptions, listOptions); err != nil {
		result = errors.Join(result, err)
	}

	if err := client.CoreV1().PersistentVolumeClaims(namespace).DeleteCollection(ctx, deleteOptions, listOptions); err != nil {
		result = errors.Join(result, err)
	}

	return result
}
