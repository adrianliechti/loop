package kubernetes

import (
	"context"
	"io"

	corev1 "k8s.io/api/core/v1"
)

func (c *client) PodLogs(ctx context.Context, namespace, name, container string, follow bool, stdout io.Writer) error {
	namespace = c.namespaceOr(namespace)

	container, err := c.containerOr(ctx, namespace, name, container)

	if err != nil {
		return err
	}

	reader, err := c.CoreV1().Pods(namespace).GetLogs(name, &corev1.PodLogOptions{
		Container: container,
		Follow:    follow,
	}).Stream(ctx)

	if err != nil {
		return err
	}

	defer reader.Close()

	_, err = io.Copy(stdout, reader)

	return err
}
