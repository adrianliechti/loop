package kubernetes

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path"
)

func (c *client) ReadFileInPod(ctx context.Context, namespace, name, container, path string, w io.Writer) error {
	return c.podCommand(ctx, namespace, name, container, []string{"cat", "--", path}, nil, w)
}

// CreateFileInPod creates or replaces a file, along with missing directories.
func (c *client) CreateFileInPod(ctx context.Context, namespace, name, container, containerPath string, r io.Reader) error {
	// The paths are arguments and not part of the script, which needs no quoting
	// that way. A redirection also works where /dev/stdin cannot be opened again.
	//
	// The exit matters: the shell of busybox would otherwise replace itself by
	// cat, leaving nobody with the output of the container open. To containerd,
	// that is the end of the input as well, so the file would be cut off without
	// any error.
	script := `mkdir -p -- "$1" && cat > "$2"; exit $?`

	return c.podCommand(ctx, namespace, name, container, []string{"sh", "-c", script, "sh", path.Dir(containerPath), containerPath}, r, nil)
}

// podCommand runs a command and includes what it complains about in the error.
func (c *client) podCommand(ctx context.Context, namespace, name, container string, command []string, stdin io.Reader, stdout io.Writer) error {
	var stderr bytes.Buffer

	err := c.PodExec(ctx, namespace, name, container, command, false, stdin, stdout, &stderr)

	if message := bytes.TrimSpace(stderr.Bytes()); err != nil && len(message) > 0 {
		return fmt.Errorf("%w: %s", err, message)
	}

	return err
}
