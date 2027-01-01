package tunnel

import (
	"context"
	"errors"

	"github.com/adrianliechti/go-cli"
	"github.com/adrianliechti/loop/app"
	"github.com/adrianliechti/loop/pkg/remote/tunnel"
)

var Command = &cli.Command{
	Name:  "tunnel",
	Usage: "forward local ports to hosts reachable from the cluster",

	ArgsUsage: "[localport:]host:port [[localport:]host:port ...]",

	Flags: []cli.Flag{
		app.NamespaceFlag,

		&cli.StringFlag{
			Name:  "pod",
			Usage: "tunnel through an existing pod (exec) instead of a dedicated jump pod",
		},

		app.ContainerFlag,
	},

	ValidateArgs: cli.MinimumArgs(1),

	Action: func(ctx context.Context, cmd *cli.Command) error {
		pod := cmd.String("pod")
		container := app.Container(cmd)

		if container != "" && pod == "" {
			return errors.New("--container requires --pod")
		}

		forwards, err := tunnel.ParseTargets(cmd.Args())

		if err != nil {
			return err
		}

		client, err := app.Client(cmd)

		if err != nil {
			return err
		}

		return tunnel.Run(ctx, client, &tunnel.RunOptions{
			Namespace: app.Namespace(cmd),
			Pod:       pod,
			Container: container,

			Forwards: forwards,
		})
	},
}
