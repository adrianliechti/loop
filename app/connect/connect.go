package connect

import (
	"context"
	"errors"
	"log/slog"

	"github.com/adrianliechti/go-cli"
	"github.com/adrianliechti/loop/app"
	"github.com/adrianliechti/loop/pkg/catapult"
	"github.com/adrianliechti/loop/pkg/gateway"
	"github.com/adrianliechti/loop/pkg/kubernetes"
	"github.com/adrianliechti/loop/pkg/system"
)

var Command = &cli.Command{
	Name:  "connect",
	Usage: "connect Kubernetes network",

	Flags: []cli.Flag{
		app.ScopeFlag,
		app.NamespacesFlag,
	},

	ValidateArgs: cli.ExactArgs(0),

	Action: func(ctx context.Context, cmd *cli.Command) error {
		elevated, err := system.IsElevated()

		if err != nil {
			return err
		}

		if !elevated {
			return errors.New("this command must be run as root")
		}

		client, err := app.Client(cmd)

		if err != nil {
			return err
		}

		if err := Connect(ctx, client, app.Namespaces(cmd), app.Scope(cmd)); ctx.Err() == nil {
			return err
		}

		return nil
	},
}

func Connect(ctx context.Context, client kubernetes.Client, namespaces []string, scope string) error {
	if scope == "" && len(namespaces) > 0 {
		scope = namespaces[0]
	}

	if scope == "" {
		scope = client.Namespace()
	}

	logger := slog.Default()

	added := func(address string, hosts []string, ports []int) {
		logger.InfoContext(ctx, "adding tunnel", "address", address, "hosts", hosts, "ports", ports)
	}

	removed := func(address string, hosts []string, ports []int) {
		logger.InfoContext(ctx, "removing tunnel", "address", address, "hosts", hosts, "ports", ports)
	}

	catapult, err := catapult.New(client, catapult.CatapultOptions{
		Scope:      scope,
		Namespaces: namespaces,

		Logger: logger,

		AddFunc:    added,
		DeleteFunc: removed,
	})

	if err != nil {
		return err
	}

	gateway, err := gateway.New(client, gateway.GatewayOptions{
		Namespaces: namespaces,

		Logger: logger,

		AddFunc:    added,
		DeleteFunc: removed,
	})

	if err != nil {
		return err
	}

	// Share a cancellable context so the first failure tears down the other
	// side too; otherwise an early gateway error would block on the catapult
	// goroutine until the user interrupts the whole command.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	errs := make(chan error, 2)

	go func() {
		errs <- catapult.Start(ctx)
	}()

	go func() {
		errs <- gateway.Start(ctx)
	}()

	first := <-errs
	cancel()
	second := <-errs

	return errors.Join(first, second)
}
