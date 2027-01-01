package build

import (
	"context"

	"github.com/adrianliechti/go-cli"
	"github.com/adrianliechti/loop/app"
	"github.com/adrianliechti/loop/pkg/remote/build"
)

var Command = &cli.Command{
	Name:  "build",
	Usage: "build image on cluster",

	ArgsUsage: "[PATH]",

	Flags: []cli.Flag{
		app.NamespaceFlag,

		&cli.StringFlag{
			Name:    "file",
			Usage:   "name of the Dockerfile (default: \"PATH/Dockerfile\")",
			Aliases: []string{"f"},
		},

		&cli.StringFlag{
			Name:     "image",
			Usage:    "image name (format: registry/repository:tag)",
			Required: true,
		},

		&cli.BoolFlag{
			Name:  "insecure",
			Usage: "use insecure registry",
		},

		&cli.StringFlag{
			Name:   "username",
			Usage:  "registry username",
			EnvVar: "LOOP_REGISTRY_USERNAME",
		},

		&cli.StringFlag{
			Name:   "password",
			Usage:  "registry password",
			EnvVar: "LOOP_REGISTRY_PASSWORD",
		},
	},

	ValidateArgs: cli.MaximumArgs(1),

	Action: func(ctx context.Context, cmd *cli.Command) error {
		path, err := build.ParsePath(cmd.Args().First())

		if err != nil {
			return err
		}

		image, err := build.ParseImage(cmd.String("image"))

		if err != nil {
			return err
		}

		image.Insecure = cmd.Bool("insecure")

		image.Username = cmd.String("username")
		image.Password = cmd.String("password")

		client, err := app.Client(cmd)

		if err != nil {
			return err
		}

		return build.Run(ctx, client, image, path, cmd.String("file"), &build.RunOptions{
			Namespace: app.Namespace(cmd),
		})
	},
}
