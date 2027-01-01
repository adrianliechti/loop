package remotemount

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/adrianliechti/go-cli/shlex"
	"github.com/adrianliechti/loop/pkg/sftp"
	"github.com/adrianliechti/loop/pkg/ssh"
)

const (
	mountTimeout   = 30 * time.Second
	unmountTimeout = 5 * time.Second
)

// mountScript mounts what it is served on stdin and stdout at $1, and reports
// on stderr when it is ready. It ends, and unmounts, when stdin does.
//
// Options of sshfs:
//   - passive speaks SFTP on stdin and stdout, without another SSH connection.
//   - no_contain_symlinks allows links to contain ".." (as all of those in
//     node_modules/.bin) or to be absolute. They are resolved by the container
//     and not by us, so there is no harm. Only some versions know the option.
const mountScript = `
dir=$1
options=passive,allow_other,max_read=65536

if sshfs --help 2>&1 | grep -q no_contain_symlinks; then
  options=$options,no_contain_symlinks
fi

# A session that crashed may have left a dead mount. Others are not ours: the
# directory itself may be a volume of the pod.
while grep -q " $dir fuse.sshfs " /proc/mounts; do
  umount -l "$dir" || exit 1
done

mkdir -p "$dir" || exit 1

# Commands in the background do not get stdin unless told to. Nobody else may
# keep it open, or sshfs would not notice its end.
exec 3<&0 </dev/null
sshfs -f -o "$options" :/ "$dir" <&3 3<&- &
pid=$!
exec 3<&- >&2

until mountpoint -q "$dir"; do
  kill -0 $pid 2>/dev/null || { wait $pid; exit; }
  sleep 0.05
done

# Reading ahead makes up for the distance. The default is 128 KiB.
echo 4096 >"/sys/class/bdi/$(mountpoint -d "$dir")/read_ahead_kb" 2>/dev/null

echo mounted
wait $pid
`

// UnmountCommand unmounts everything. It is meant to run before the container
// stops: the mounts are visible on the node too, and would remain there without
// anyone to serve them.
var UnmountCommand = []string{"sh", "-c", `grep " fuse.sshfs " /proc/mounts | cut -d " " -f 2 | xargs -r umount -l`}

// Mount is a local directory that is available in the tunnel container.
type Mount struct {
	close func() error
	done  chan struct{}
	err   error
}

// NewMount mounts the local directory source at target in the container that
// client is connected to. The mount lasts until it or the client is closed.
func NewMount(ctx context.Context, client *ssh.Client, source, target string) (*Mount, error) {
	root, err := os.OpenRoot(source)

	if err != nil {
		return nil, err
	}

	session, err := client.NewSession()

	if err != nil {
		root.Close()
		return nil, err
	}

	stdin, _ := session.StdinPipe()
	stdout, _ := session.StdoutPipe()
	stderr, _ := session.StderrPipe()

	if err := session.Start(shlex.Join([]string{"sh", "-c", mountScript, "sh", target})); err != nil {
		session.Close()
		root.Close()

		return nil, err
	}

	m := &Mount{
		close: stdin.Close,
		done:  make(chan struct{}),
	}

	served := make(chan error, 1)

	go func() {
		served <- sftp.Serve(struct {
			io.Reader
			io.Writer
		}{stdout, stdin}, root)

		// Without a server the mount would hang.
		stdin.Close()
		root.Close()
	}()

	ready := make(chan struct{})

	go func() {
		defer close(m.done)
		defer session.Close()

		message := readMessages(stderr, ready)

		// Unmounted on request, which is the end of its input for sshfs.
		if err := cmp.Or(session.Wait(), <-served); err != nil && message != "" {
			m.err = fmt.Errorf("%w: %s", err, message)
		} else {
			m.err = err
		}
	}()

	ctx, cancel := context.WithTimeoutCause(ctx, mountTimeout, errors.New("timed out"))
	defer cancel()

	select {
	case <-ready:
		return m, nil

	case <-m.done:
		err = cmp.Or(m.err, errors.New("sshfs ended unexpectedly"))

	case <-ctx.Done():
		err = context.Cause(ctx)
		session.Close()

		// The directory may be deleted on return, which Windows does not allow
		// while it is still open.
		select {
		case <-m.done:
		case <-time.After(unmountTimeout):
		}
	}

	return nil, fmt.Errorf("could not mount %s: %w", source, err)
}

// readMessages closes ready once the script says so. It returns what else it
// has to say when it ends.
func readMessages(r io.Reader, ready chan<- struct{}) string {
	var messages []string

	scanner := bufio.NewScanner(r)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())

		if line == "mounted" && ready != nil {
			close(ready)
			ready = nil

			continue
		}

		if line != "" && len(messages) < 10 {
			messages = append(messages, line)
		}
	}

	// Whatever follows a line of excessive length
	io.Copy(io.Discard, r)

	return strings.Join(messages, "; ")
}

// Done is closed when the mount has ended, for whatever reason.
func (m *Mount) Done() <-chan struct{} {
	return m.done
}

// Close unmounts the directory. If that did not happen before the container is
// killed, the node would keep a dead mount.
func (m *Mount) Close() error {
	m.close()

	select {
	case <-m.done:
		return nil
	case <-time.After(unmountTimeout):
		return errors.New("timed out unmounting")
	}
}
