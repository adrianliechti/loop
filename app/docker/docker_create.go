package docker

import (
	"context"
	"fmt"

	"github.com/adrianliechti/go-cli"

	"github.com/adrianliechti/loop/app"
	"github.com/adrianliechti/loop/pkg/remote/docker"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/rand"
)

var CommandCreate = &cli.Command{
	Name:  "create",
	Usage: "create a new Docker instance",

	ArgsUsage: "[NAME]",

	Flags: []cli.Flag{
		app.NamespaceFlag,

		&cli.StringFlag{
			Name:  "cpu",
			Usage: "cpu resources",
			Value: "500m",
		},

		&cli.StringFlag{
			Name:  "memory",
			Usage: "memory resources",
			Value: "1024Mi",
		},

		&cli.StringFlag{
			Name:  "storage",
			Usage: "storage size for docker data",
			Value: "20Gi",
		},
	},

	ValidateArgs: cli.MaximumArgs(1),

	Action: func(ctx context.Context, cmd *cli.Command) error {
		cpu, err := quantity(cmd, "cpu")

		if err != nil {
			return err
		}

		memory, err := quantity(cmd, "memory")

		if err != nil {
			return err
		}

		storage, err := quantity(cmd, "storage")

		if err != nil {
			return err
		}

		client, err := app.Client(cmd)

		if err != nil {
			return err
		}

		name := cmd.Args().First()

		if name == "" {
			name = rand.String(5)

			if interactive() {
				if name, err = cli.Input("Name", name); err != nil {
					return err
				}
			}
		}

		return docker.Create(ctx, client, &docker.CreateOptions{
			Name:      name,
			Namespace: app.Namespace(cmd),

			CPU:     cpu,
			Memory:  memory,
			Storage: storage,
		})
	},
}

func quantity(cmd *cli.Command, flag string) (resource.Quantity, error) {
	value := cmd.String(flag)
	result, err := resource.ParseQuantity(value)

	if err != nil {
		return result, fmt.Errorf("invalid %s value %q: %w", flag, value, err)
	}

	return result, nil
}
