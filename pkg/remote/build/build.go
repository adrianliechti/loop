package build

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/adrianliechti/go-cli"
	"github.com/adrianliechti/loop/internal/pod"
	"github.com/adrianliechti/loop/pkg/docker"
	"github.com/adrianliechti/loop/pkg/kubernetes"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/version"
)

const (
	container = "buildkitd"
)

type Image struct {
	Name string
	Tag  string

	Insecure bool
	Registry string

	Username string
	Password string
}

type RunOptions struct {
	Name      string
	Namespace string

	// Rootless BuildKit image overwrite
	Image string

	Stdout io.Writer
	Stderr io.Writer

	AuthConfigs map[string]docker.AuthConfig

	OnPod     func(ctx context.Context, client kubernetes.Client, pod *corev1.Pod) error
	OnContext func(ctx context.Context, client kubernetes.Client, pod *corev1.Pod, path string) error
	OnReady   func(ctx context.Context, client kubernetes.Client, pod *corev1.Pod) error
	OnDelete  func(ctx context.Context, client kubernetes.Client, pod *corev1.Pod) error
}

func (i *Image) String() string {
	s := i.Name

	if i.Registry != "" {
		s = i.Registry + "/" + s
	}

	if i.Tag != "" {
		s = s + ":" + i.Tag
	}

	s = strings.TrimPrefix(s, "index.docker.io/")

	return s
}

func ParsePath(path string) (string, error) {
	if path == "" || path == "." {
		return os.Getwd()
	}

	return filepath.Abs(path)
}

func ParseImage(image string) (Image, error) {
	ref, err := docker.ParseReference(image)

	if err != nil {
		return Image{}, err
	}

	return Image{
		Name: ref.Repository,
		Tag:  ref.Tag,

		Registry: ref.Registry,
	}, nil
}

func Run(ctx context.Context, client kubernetes.Client, image Image, dir, file string, options *RunOptions) error {
	if options == nil {
		options = new(RunOptions)
	}

	if options.Name == "" {
		options.Name = "loop-build-" + rand.String(7)
	}

	if options.Namespace == "" {
		options.Namespace = client.Namespace()
	}

	if options.Image == "" {
		options.Image = "moby/buildkit:rootless"
	}

	if options.Stdout == nil {
		options.Stdout = os.Stdout
	}

	if options.Stderr == nil {
		options.Stderr = os.Stderr
	}

	authConfigs := maps.Clone(options.AuthConfigs)

	if authConfigs == nil {
		authConfigs = map[string]docker.AuthConfig{}
	}

	if image.Username != "" && image.Password != "" {
		registry := image.Registry

		if registry == docker.DefaultRegistry || registry == "" {
			registry = "https://index.docker.io/v1/"
		}

		authConfigs[registry] = docker.AuthConfig{
			Username: image.Username,
			Password: image.Password,

			Auth: base64.StdEncoding.EncodeToString([]byte(image.Username + ":" + image.Password)),
		}
	}

	if dir == "" || dir == "." {
		wd, err := os.Getwd()

		if err != nil {
			return err
		}

		dir = wd
	}

	if file == "" {
		file = "Dockerfile"
	}

	// The Dockerfile is named relative to the build context, which is all that
	// gets uploaded; anything outside it could not be read remotely anyway.
	file = path.Clean(filepath.ToSlash(file))

	if path.IsAbs(file) || file == ".." || strings.HasPrefix(file, "../") {
		return fmt.Errorf("dockerfile %q must be inside the build context", file)
	}

	archive, err := contextOptions(dir, file)

	if err != nil {
		return err
	}

	// Checked here to fail right away instead of after starting a builder. A
	// hook may still add the Dockerfile later on.
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(file))); err != nil && options.OnContext == nil {
		return fmt.Errorf("could not read dockerfile: %w", err)
	}

	p := templatePod(ctx, client, options)

	if options.OnPod != nil {
		if err := options.OnPod(ctx, client, p); err != nil {
			return err
		}
	}

	if options.OnDelete != nil {
		defer func() {
			ctx, cancel := pod.CleanupContext(ctx)
			defer cancel()

			if err := options.OnDelete(ctx, client, p); err != nil {
				cli.Warnf("★ Cleanup failed: %v", err)
			}
		}()
	}

	cli.Infof("★ Creating container (%s/%s)...", p.Namespace, p.Name)

	if err := pod.Create(ctx, client, p); err != nil {
		return err
	}

	defer func() {
		cli.Infof("★ Removing container (%s/%s)...", p.Namespace, p.Name)

		ctx, cancel := pod.CleanupContext(ctx)
		defer cancel()

		if err := pod.Delete(ctx, client, p.Namespace, p.Name); err != nil {
			cli.Warnf("★ Could not remove container (%s/%s): %v", p.Namespace, p.Name, err)
		}
	}()

	if _, err := client.WaitForPod(ctx, p.Namespace, p.Name); err != nil {
		return err
	}

	cli.Infof("★ Copying build context...")

	builderPath := "/data/build-" + rand.String(7)

	// buildctl takes the Dockerfile as a directory plus a filename opt, so a
	// `-f sub/dir/Dockerfile.dev` has to be split. Without the filename opt the
	// dockerfile frontend silently falls back to "Dockerfile".
	builderDockerfile := path.Join(builderPath, path.Dir(file))
	builderDockerfileName := path.Base(file)

	if err := copyContext(ctx, client, p, builderPath, dir, archive, options); err != nil {
		return err
	}

	if options.OnContext != nil {
		if err := options.OnContext(ctx, client, p, builderPath); err != nil {
			return err
		}
	}

	if len(authConfigs) > 0 {
		data, err := json.Marshal(docker.ConfigFile{
			AuthConfigs: authConfigs,
		})

		if err != nil {
			return err
		}

		// See CreateFileInPod for why this needs the exit.
		command := []string{"sh", "-c", "umask 077 && mkdir -p /home/user/.docker && cat > /home/user/.docker/config.json; exit $?"}

		if err := client.PodExec(ctx, p.Namespace, p.Name, container, command, false, bytes.NewReader(data), options.Stdout, options.Stderr); err != nil {
			return err
		}
	}

	if options.OnReady != nil {
		if err := options.OnReady(ctx, client, p); err != nil {
			return err
		}
	}

	output := []string{
		"type=image",
		"push=true",
		"name=" + image.String(),
	}

	if image.Insecure {
		output = append(output, "registry.insecure=true")
	}

	build := []string{
		"buildctl",
		"build",

		"--frontend", "dockerfile.v0",

		"--local", "context=" + builderPath,
		"--local", "dockerfile=" + builderDockerfile,
		"--opt", "filename=" + builderDockerfileName,

		"--output", strings.Join(output, ","),
	}

	return client.PodExec(ctx, p.Namespace, p.Name, container, build, false, nil, options.Stdout, options.Stderr)
}

// contextOptions reads the ignore file of the build. BuildKit applies it again,
// so all this saves is uploading what it would drop anyway, which for a .git or
// node_modules directory is often nearly everything.
func contextOptions(dir, file string) (*docker.TarballOptions, error) {
	info, err := os.Stat(dir)

	if err != nil {
		return nil, fmt.Errorf("could not read build context: %w", err)
	}

	if !info.IsDir() {
		return nil, fmt.Errorf("build context %q is not a directory", dir)
	}

	options := &docker.TarballOptions{
		// The user that the rootless image runs as.
		UID: new(1000),
		GID: new(1000),
	}

	// A Dockerfile can have an ignore file of its own, in place of the general one.
	for _, name := range []string{file + ".dockerignore", ".dockerignore"} {
		f, err := os.Open(filepath.Join(dir, filepath.FromSlash(name)))

		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		if err != nil {
			return nil, err
		}

		defer f.Close()

		ignore, err := docker.ParseIgnore(f)

		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}

		options.Ignore = ignore
		options.Keep = []string{file, name}

		break
	}

	return options, nil
}

func copyContext(ctx context.Context, client kubernetes.Client, pod *corev1.Pod, target, dir string, archive *docker.TarballOptions, options *RunOptions) error {
	r, w := io.Pipe()

	// Closing the reader on exit unblocks WriteTarball if the consumer goes
	// away early (e.g. the PodExec below fails); it then exits with
	// ErrClosedPipe instead of leaking the goroutine.
	defer r.Close()

	archiveErr := make(chan error, 1)

	go func() {
		err := docker.WriteTarball(w, dir, archive)

		if !errors.Is(err, io.ErrClosedPipe) {
			archiveErr <- err
		}

		// Propagate write-side failures to the tar consumer so a partial
		// archive becomes a hard error instead of a silently short stream.
		w.CloseWithError(err)
	}()

	command := []string{"sh", "-c", `mkdir -p "$1" && tar xmf - -C "$1"`, "sh", target}
	err := client.PodExec(ctx, pod.Namespace, pod.Name, container, command, false, r, options.Stdout, options.Stderr)

	// A file that could not be read is the cause, and tar complaining about the
	// short archive only the symptom.
	select {
	case cause := <-archiveErr:
		if cause != nil {
			return fmt.Errorf("could not copy build context: %w", cause)
		}
	default:
	}

	return err
}

func templatePod(ctx context.Context, client kubernetes.Client, options *RunOptions) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      options.Name,
			Namespace: options.Namespace,
		},

		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: container,

					Image:           options.Image,
					ImagePullPolicy: corev1.PullAlways,

					Args: []string{
						"--oci-worker-no-process-sandbox",
					},

					SecurityContext: &corev1.SecurityContext{
						AppArmorProfile: &corev1.AppArmorProfile{
							Type: corev1.AppArmorProfileTypeUnconfined,
						},

						SeccompProfile: &corev1.SeccompProfile{
							Type: corev1.SeccompProfileTypeUnconfined,
						},

						RunAsUser:  new(int64(1000)),
						RunAsGroup: new(int64(1000)),
					},

					// The pod is ready once this succeeds. There is no liveness probe
					// on purpose: a build that uses all of the CPU would make it time
					// out, and the restart lose the build.
					StartupProbe: &corev1.Probe{
						ProbeHandler: corev1.ProbeHandler{
							Exec: &corev1.ExecAction{
								Command: []string{
									"buildctl",
									"debug",
									"workers",
								},
							},
						},

						PeriodSeconds:    1,
						TimeoutSeconds:   5,
						FailureThreshold: 120,
					},

					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      "data",
							MountPath: "/data",
						},
						{
							Name:      "buildkit",
							MountPath: "/home/user/.local/share/buildkit",
						},
					},
				},
			},

			Volumes: []corev1.Volume{
				{
					Name: "data",
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{},
					},
				},
				{
					Name: "buildkit",
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{},
					},
				},
			},

			RestartPolicy: corev1.RestartPolicyNever,

			TerminationGracePeriodSeconds: new(int64(10)),
		},
	}

	// Before Kubernetes 1.30, the profile is an annotation. Only major and minor
	// are compared: a suffix such as -gke.100 marks no pre-release.
	if v, err := client.Version(ctx); err == nil && version.MajorMinor(v.Major(), v.Minor()).LessThan(version.MajorMinor(1, 30)) {
		pod.Spec.Containers[0].SecurityContext.AppArmorProfile = nil

		pod.Annotations = map[string]string{
			"container.apparmor.security.beta.kubernetes.io/buildkitd": "unconfined",
		}
	}

	return pod
}
