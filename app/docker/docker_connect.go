package docker

import (
	"context"

	"github.com/adrianliechti/go-cli"
	"github.com/adrianliechti/loop/app"
	"github.com/adrianliechti/loop/pkg/remote/docker"
)

var CommandConnect = &cli.Command{
	Name:  "connect",
	Usage: "connect to an existing Docker instance",

	ArgsUsage: "[NAME]",

	Flags: []cli.Flag{
		app.NamespaceFlag,
	},

	ValidateArgs: cli.MaximumArgs(1),

	Action: func(ctx context.Context, cmd *cli.Command) error {
		client, err := app.Client(cmd)

		if err != nil {
			return err
		}

		namespace := app.Namespace(cmd)
		name, err := instanceName(ctx, client, namespace, cmd.Args().First())

		if err != nil {
			return err
		}

		return docker.Connect(ctx, client, name, &docker.ConnectOptions{
			Namespace: namespace,
		})
	},
}
