package docker

import (
	"context"

	"github.com/adrianliechti/go-cli"
	"github.com/adrianliechti/loop/app"
	"github.com/adrianliechti/loop/pkg/remote/docker"
)

var CommandList = &cli.Command{
	Name:  "list",
	Usage: "list Docker instances",

	Flags: []cli.Flag{
		app.NamespaceFlag,
	},

	ValidateArgs: cli.ExactArgs(0),

	Action: func(ctx context.Context, cmd *cli.Command) error {
		client, err := app.Client(cmd)

		if err != nil {
			return err
		}

		instances, err := docker.List(ctx, client, &docker.ListOptions{
			Namespace: app.Namespace(cmd),
		})

		if err != nil {
			return err
		}

		// Just the names for scripts
		if !cli.IsTerminal() {
			for _, i := range instances {
				cli.Info(i.Name)
			}

			return nil
		}

		if len(instances) == 0 {
			cli.Info("No Docker instances found")
			return nil
		}

		var rows [][]string

		for _, i := range instances {
			rows = append(rows, []string{i.Name, status(i), age(i)})
		}

		cli.Table([]string{"Name", "Status", "Age"}, rows)

		return nil
	},
}
