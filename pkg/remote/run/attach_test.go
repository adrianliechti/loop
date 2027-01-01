package run

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adrianliechti/loop/internal/kubetest"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestMissing(t *testing.T) {
	for name, tt := range map[string]struct {
		log, stdout, stderr string

		want string
	}{
		"nothing held":              {"a\nb\n", "", "", "a\nb\n"},
		"nothing logged":            {"", "a\n", "", ""},
		"all held":                  {"a\nb\n", "a\nb\n", "", ""},
		"some held":                 {"a\nb\n", "b\n", "", "a\n"},
		"not in the log yet":        {"a\n", "b\n", "", "a\n"},
		"partly in the log":         {"a\nb\n", "b\nc\n", "", "a\n"},
		"log is ahead":              {"a\nb\nc\n", "b\n", "", "a\n"},
		"log is ahead in a line":    {"a\nbcd\n", "bc", "", "a\n"},
		"line in the log cut":       {"a\nbc", "bcd\n", "", "a\n"},
		"prompt":                    {"a\r\n", "$ ", "", "a\r\n"},
		"starts within a line":      {"a\nbcd\n", "cd\n", "", "a\nb"},
		"within a line, log behind": {"a\nb", "\nbcd\n", "", "a"},
		"no line ends":              {"abcd", "cd", "", "ab"},
		"repeated":                  {".\n.\n.\n", ".\n", "", ".\n.\n"},
		"repeated then another":     {"a\na\nb\n", "a\nb\n", "", "a\n"},
		"repeated, log is ahead":    {"a\na\nb\n", "a\n", "", "a\n"},
		"both streams":              {"a\nx\nb\ny\n", "b\n", "x\ny\n", "a\n"},
		"both streams, just errors": {"a\nx\n", "", "x\n", "a\n"},
		"both streams, log ahead":   {"a\nx\nb\ny\n", "b\n", "x\n", "a\n"},
	} {
		if got := tt.log[:missing([]byte(tt.log), []byte(tt.stdout), []byte(tt.stderr))]; got != tt.want {
			t.Errorf("%s: got %q, want %q", name, got, tt.want)
		}
	}
}

// The log and the output of a container overlap in any way.
func FuzzMissing(f *testing.F) {
	f.Add([]byte{1, 2, 3}, 2, 4, 9)
	f.Add([]byte{1, 2, 3}, 2, 8, 4)
	f.Add([]byte{4}, 1, 1, 2)

	f.Fuzz(func(t *testing.T, lines []byte, attached, logged, received int) {
		// Nobody could tell repeated output apart, so use each character once.
		var text []rune

		for _, length := range lines[:min(len(lines), 100)] {
			for range length%5 + 1 {
				text = append(text, rune(0x4e00+len(text)))
			}

			text = append(text, '\n')
		}

		// Whatever was printed before attaching has to be in the log.
		if attached < 0 || attached > logged || logged > len(text) || received <= attached || received > len(text) {
			return
		}

		// Line ends are the exception.
		if text[attached] == '\n' {
			return
		}

		log, held, rest := string(text[:logged]), string(text[attached:received]), string(text[received:])

		if got := log[:missing([]byte(log), []byte(held), nil)] + held + rest; got != string(text) {
			t.Errorf("got %q of %q, attached at %d, logged until %d and received until %d", got, string(text), attached, logged, received)
		}
	})
}

// A lot of output must not take long, in particular if it is always the same.
func TestMissingRepeated(t *testing.T) {
	log := bytes.Repeat([]byte("y\n"), 1<<20)

	for name, tt := range map[string]struct {
		held []byte
		want int
	}{
		"some held":   {log[:1<<20], 1 << 20},
		"all held":    {log, 0},
		"not held":    {[]byte("n\n"), len(log)},
		"other lines": {bytes.Repeat([]byte("n"), 1<<20), len(log)},
	} {
		start := time.Now()

		if got := missing(log, tt.held, nil); got != tt.want {
			t.Errorf("%s: got %d, want %d", name, got, tt.want)
		}

		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%s: took %v", name, d)
		} else {
			t.Logf("%s: took %v", name, d)
		}
	}
}

// What is printed while attaching is in the log only.
func TestRunOutputWhileAttaching(t *testing.T) {
	for name, tt := range map[string]struct {
		missed, attached string
	}{
		"then more":    {"missed\n", "more\n"},
		"then nothing": {"missed\n", ""},
		"only after":   {"", "more\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			client := kubetest.New()
			client.Start = running

			var log, stdout bytes.Buffer

			var once sync.Once
			shown := make(chan struct{})

			client.Logs = func(_ string, w io.Writer) error {
				_, err := w.Write(log.Bytes())
				return err
			}

			client.Attach = func(_ string, _ bool, stdin io.Reader, w, _ io.Writer) error {
				log.WriteString(tt.missed + tt.attached)

				go io.Copy(io.Discard, stdin)
				io.WriteString(w, tt.attached)

				// It runs on without printing anything else.
				<-shown
				finish(t, client, 3)

				return nil
			}

			err := Run(t.Context(), client, &Container{Image: "alpine", Stdin: strings.NewReader(""), Stdout: writerFunc(func(p []byte) (int, error) {
				stdout.Write(p)

				if stdout.String() == tt.missed+tt.attached {
					once.Do(func() { close(shown) })
				}

				return len(p), nil
			})}, nil)

			if exit, ok := errors.AsType[*ExitError](err); !ok || exit.Code != 3 {
				t.Errorf("got %v", err)
			}

			if got, want := stdout.String(), tt.missed+tt.attached; got != want {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// The terminal has to be found behind the wrappers.
func TestStreamFiles(t *testing.T) {
	out := &output{stdout: os.Stdout, started: make(chan struct{})}

	if w, ok := out.writer(&out.stdout).(interface{ File() *os.File }); !ok || w.File() != os.Stdout {
		t.Error("output has no file")
	}

	if w := out.writer(&out.stderr); w != nil {
		t.Errorf("got %v for a stream that is not used", w)
	}

	in := &input{Reader: os.Stdin, attached: make(chan struct{})}

	if r, ok := in.reader().(interface{ File() *os.File }); !ok || r.File() != os.Stdin {
		t.Error("input has no file")
	}
}

func TestEnded(t *testing.T) {
	for name, tt := range map[string]struct {
		state corev1.ContainerState
		want  bool
	}{
		"waiting": {state: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{}}},
		"unknown": {},
		"failed":  {state: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}, want: true},
		"done":    {state: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}, want: true},

		// A connection that is really lost
		"running": {state: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			p := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "mine"},
				Status:     corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: mainContainer, State: tt.state}}},
			}

			if got := ended(t.Context(), kubetest.New(p), p); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}
