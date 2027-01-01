package run

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/adrianliechti/loop/pkg/kubernetes"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// attachDelay is how long it may take from the cluster accepting to attach
	// until the output of the container arrives.
	attachDelay = 300 * time.Millisecond

	// inputDelay is used instead of the former without an input, as there is no
	// sign of being attached then.
	inputDelay = 2 * time.Second

	// endDelay is how long it may take from the tunnel being stopped until the
	// cluster knows that this is due to the end of the container.
	endDelay = 5 * time.Second

	// logDelay is how much earlier output may be in the log than it gets here.
	logDelay = 100 * time.Millisecond
)

// attach connects the local streams to the main container and returns its exit
// status.
//
// Attaching only provides what is printed from then on, and the rest is in the
// log. Reading it first would miss whatever is printed in between, so this is
// done while attached already, with the output held back until it is known where
// it continues the log.
func attach(ctx context.Context, client kubernetes.Client, p *corev1.Pod, container *Container) error {
	out := &output{stdout: container.Stdout, stderr: container.Stderr, started: make(chan struct{})}

	printLog := func(ctx context.Context) {
		if container.Stdout == nil {
			out.release(nil)
			return
		}

		var log bytes.Buffer

		// Best effort: there is none yet if the container has only just started.
		client.PodLogs(ctx, p.Namespace, p.Name, mainContainer, false, &log)

		select {
		case <-time.After(logDelay):
			out.release(log.Bytes())
		case <-ctx.Done():
		}
	}

	if terminated(p) != nil {
		printLog(ctx)
		return exitStatus(ctx, client, p)
	}

	stdin := &input{Reader: container.Stdin, attached: make(chan struct{})}

	logCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var wg sync.WaitGroup

	wg.Go(func() {
		select {
		case <-out.started:
		case <-stdin.attached:
			select {
			case <-out.started:
			case <-time.After(attachDelay):
			case <-logCtx.Done():
				return
			}
		case <-logCtx.Done():
			return
		}

		printLog(logCtx)
	})

	err := client.PodAttach(ctx, p.Namespace, p.Name, mainContainer, container.TTY, stdin.reader(), out.writer(&out.stdout), out.writer(&out.stderr))

	cancel()
	wg.Wait()

	if ctx.Err() != nil {
		out.release(nil)
		return context.Cause(ctx)
	}

	status := exitStatus(ctx, client, p)

	// It has ended before the log was needed, or even before we could attach.
	// By now, the log is complete.
	if !out.released() {
		printLog(ctx)
	}

	// Attaching fails if there is nothing to attach to anymore.
	if _, exited := errors.AsType[*ExitError](status); (status == nil || exited) && !out.attached() {
		return status
	}

	return cmp.Or(err, status)
}

// ended returns whether the main container has, which is why the cluster stops
// the tunnel next. This may become known before anything else about it does, such
// as its last output, and is no reason to give up.
func ended(ctx context.Context, client kubernetes.Client, p *corev1.Pod) bool {
	// Without a network, there is no answer either.
	ctx, cancel := context.WithTimeout(ctx, endDelay)
	defer cancel()

	current, err := client.CoreV1().Pods(p.Namespace).Get(ctx, p.Name, metav1.GetOptions{})

	if err != nil {
		return false
	}

	if state := kubernetes.ContainerState(*current, mainContainer); state.Running == nil && state.Terminated == nil {
		return false
	}

	err = exitStatus(ctx, client, current)
	_, failed := errors.AsType[*ExitError](err)

	return err == nil || failed
}

// exitStatus returns an error if the main container has failed, waiting a
// moment for the cluster to take note of its end.
func exitStatus(ctx context.Context, client kubernetes.Client, p *corev1.Pod) error {
	ctx, cancel := context.WithTimeoutCause(ctx, 10*time.Second, errors.New("container did not report an exit code"))
	defer cancel()

	for {
		if state := terminated(p); state != nil {
			if state.ExitCode != 0 {
				return &ExitError{Code: int(state.ExitCode)}
			}

			return nil
		}

		select {
		case <-time.After(200 * time.Millisecond):
		case <-ctx.Done():
			return context.Cause(ctx)
		}

		current, err := client.CoreV1().Pods(p.Namespace).Get(ctx, p.Name, metav1.GetOptions{})

		if err != nil {
			return err
		}

		p = current
	}
}

func terminated(p *corev1.Pod) *corev1.ContainerStateTerminated {
	return kubernetes.ContainerState(*p, mainContainer).Terminated
}

// input tells when it is used for the first time, which is once attached.
type input struct {
	io.Reader

	once     sync.Once
	attached chan struct{}
}

func (i *input) ready() {
	i.once.Do(func() { close(i.attached) })
}

func (i *input) Read(p []byte) (int, error) {
	i.ready()

	return i.Reader.Read(p)
}

// File provides the terminal behind it.
func (i *input) File() *os.File {
	f, _ := i.Reader.(*os.File)
	return f
}

// reader keeps a missing one nil, which tells the server not to expect any.
func (i *input) reader() io.Reader {
	if i.Reader == nil {
		time.AfterFunc(inputDelay, i.ready)
		return nil
	}

	return i
}

// output holds back what it gets until released.
type output struct {
	stdout io.Writer
	stderr io.Writer

	mu   sync.Mutex
	open bool
	used bool
	held []chunk

	started chan struct{}
}

type chunk struct {
	w    *io.Writer
	data []byte
}

// writer returns one for a field of o, and nil if that has none.
func (o *output) writer(w *io.Writer) io.Writer {
	if *w == nil {
		return nil
	}

	return &outputWriter{o, w}
}

type outputWriter struct {
	o *output
	w *io.Writer
}

func (w *outputWriter) Write(p []byte) (int, error) {
	if w.o.hold(w.w, p) {
		return len(p), nil
	}

	return (*w.w).Write(p)
}

// File provides the terminal behind it.
func (w *outputWriter) File() *os.File {
	f, _ := (*w.w).(*os.File)
	return f
}

func (o *output) hold(w *io.Writer, p []byte) bool {
	o.mu.Lock()
	defer o.mu.Unlock()

	if !o.used {
		o.used = true
		close(o.started)
	}

	if !o.open {
		o.held = append(o.held, chunk{w, bytes.Clone(p)})
	}

	return !o.open
}

// release prints the log, as far as it is not held as well, and what is.
func (o *output) release(log []byte) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.open {
		return
	}

	o.open = true

	var stdout, stderr []byte

	for _, c := range o.held {
		if c.w == &o.stdout {
			stdout = append(stdout, c.data...)
		} else {
			stderr = append(stderr, c.data...)
		}
	}

	if missed := log[:missing(log, stdout, stderr)]; len(missed) > 0 {
		o.stdout.Write(missed)
	}

	for _, c := range o.held {
		(*c.w).Write(c.data)
	}

	o.held = nil
}

func (o *output) released() bool {
	o.mu.Lock()
	defer o.mu.Unlock()

	return o.open
}

// attached returns whether there was any output but the log.
func (o *output) attached() bool {
	o.mu.Lock()
	defer o.mu.Unlock()

	return o.used
}

// missing returns the length of the part of a log that comes before stdout and
// stderr, whose lines are mixed in the log.
//
// With repeated output, there are several answers. Most likely, all of the log
// has arrived here as well, and if not, then the least is still on its way.
func missing(log, stdout, stderr []byte) int {
	held := len(stdout) + len(stderr)

	if held == 0 {
		return len(log)
	}

	result := len(log)

	for start := 0; start < len(log); {
		if continues(log[start:], stdout, stderr) {
			result = start

			if len(log)-start <= held {
				break
			}
		}

		end := bytes.IndexByte(log[start:], '\n')

		if end < 0 {
			break
		}

		start += end + 1
	}

	if result < len(log) || len(stdout) > 0 && len(stderr) > 0 {
		return result
	}

	// It may start in the middle of a line, or not be in the log yet.
	sample := slices.Concat(stdout, stderr)
	sample = sample[:min(len(sample), 1024)]

	for start := max(0, len(log)-held); start < len(log); start++ {
		if bytes.HasPrefix(sample, log[start:]) || bytes.HasPrefix(log[start:], sample) {
			return start
		}
	}

	if start := bytes.LastIndex(log, sample); start >= 0 {
		return start
	}

	return len(log)
}

// continues returns whether stdout and stderr have the lines of a log, which may
// be ahead of them. A few lines are enough to tell.
func continues(log, stdout, stderr []byte) bool {
	count := 0

	for line := range bytes.Lines(log) {
		if count++; count > 16 {
			break
		}

		switch {
		case bytes.HasPrefix(stdout, line):
			stdout = stdout[len(line):]

		case bytes.HasPrefix(stderr, line):
			stderr = stderr[len(line):]

		// What is left has to be the start of this line, if anything.
		case len(stdout) == 0:
			return bytes.HasPrefix(line, stderr)

		case len(stderr) == 0:
			return bytes.HasPrefix(line, stdout)

		default:
			return false
		}
	}

	return true
}
