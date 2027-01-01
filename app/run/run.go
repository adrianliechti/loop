package run

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/adrianliechti/go-cli"
	"github.com/adrianliechti/go-cli/tty"
	"github.com/adrianliechti/loop/app"
	"github.com/adrianliechti/loop/pkg/remote/run"
)

var Command = &cli.Command{
	Name:  "run",
	Usage: "run cluster container",

	ArgsUsage: "IMAGE [-- ARG...]",

	Description: "Runs a container on the cluster and removes it when it ends. The exit code is\n" +
		"the one of the container.",

	Flags: []cli.Flag{
		app.NamespaceFlag,

		&cli.StringSliceFlag{
			Name:    "port",
			Aliases: []string{"p"},
			Usage:   "forward a local port (format: source:target)",
		},

		&cli.StringSliceFlag{
			Name:    "volume",
			Aliases: []string{"v"},
			Usage:   "mount a local directory (format: source:target)",
		},
	},

	ValidateArgs: cli.MinimumArgs(1),

	Action: func(ctx context.Context, cmd *cli.Command) error {
		ports, err := parsePorts(cmd.StringSlice("port"))

		if err != nil {
			return err
		}

		volumes, err := parseVolumes(cmd.StringSlice("volume"))

		if err != nil {
			return err
		}

		client, err := app.Client(cmd)

		if err != nil {
			return err
		}

		container := &run.Container{
			Image: cmd.Args().First(),
			Args:  cmd.Args().Tail(),

			// A terminal would echo piped input and mangle piped output.
			TTY: tty.IsTerminal(os.Stdin) && tty.IsTerminal(os.Stdout),

			Stdin:  os.Stdin,
			Stdout: os.Stdout,
			Stderr: os.Stderr,

			Ports:   ports,
			Volumes: volumes,
		}

		options := &run.RunOptions{
			Namespace: app.Namespace(cmd),

			SyncMode: run.SyncModeMount,
		}

		return run.Run(ctx, client, container, options)
	},
}

func parsePorts(ports []string) ([]run.Port, error) {
	var result []run.Port

	for _, v := range ports {
		parts := strings.Split(v, ":")

		if len(parts) != 2 {
			return nil, fmt.Errorf("port %q must be in the form 'source:target'", v)
		}

		source, err := strconv.ParseUint(parts[0], 10, 16)

		if err != nil || source == 0 {
			return nil, fmt.Errorf("invalid source port %q", parts[0])
		}

		target, err := strconv.ParseUint(parts[1], 10, 16)

		if err != nil || target == 0 {
			return nil, fmt.Errorf("invalid target port %q", parts[1])
		}

		result = append(result, run.Port{
			Source: int(source),
			Target: int(target),
		})
	}

	return result, nil
}

func parseVolumes(volumes []string) ([]run.Volume, error) {
	var result []run.Volume

	for _, v := range volumes {
		// The source may have a colon of its own, as in C:\data.
		i := strings.LastIndex(v, ":")

		if i <= 0 {
			return nil, fmt.Errorf("volume %q must be in the form 'source:target'", v)
		}

		source, target := v[:i], v[i+1:]

		if !path.IsAbs(target) || path.Clean(target) == "/" {
			return nil, fmt.Errorf("invalid volume target %q: must be an absolute path other than /", target)
		}

		abs, err := filepath.Abs(source)

		if err != nil {
			return nil, fmt.Errorf("invalid volume source %q: %w", source, err)
		}

		result = append(result, run.Volume{
			Source: abs,
			Target: path.Clean(target),
		})
	}

	return result, nil
}
