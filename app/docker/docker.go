package docker

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/adrianliechti/go-cli"
	"github.com/adrianliechti/go-cli/tty"
	"github.com/adrianliechti/loop/pkg/kubernetes"
	"github.com/adrianliechti/loop/pkg/remote/docker"

	"k8s.io/apimachinery/pkg/util/duration"
)

var Command = &cli.Command{
	Name:  "docker",
	Usage: "manage remote Docker instances",

	Commands: []*cli.Command{
		CommandList,
		CommandCreate,
		CommandDelete,
		CommandConnect,
	},
}

// instanceName returns the instance given as an argument, or else prompts for
// one of those in the namespace.
func instanceName(ctx context.Context, client kubernetes.Client, namespace, name string) (string, error) {
	if name != "" {
		return name, nil
	}

	if !interactive() {
		return "", errors.New("name of the Docker instance is required")
	}

	instances, err := docker.List(ctx, client, &docker.ListOptions{
		Namespace: namespace,
	})

	if err != nil {
		return "", err
	}

	if len(instances) == 0 {
		return "", errors.New("no Docker instances found")
	}

	picker := cli.Picker[string]{Label: "Daemon"}

	for _, i := range instances {
		picker.Items = append(picker.Items, cli.Choice[string]{
			Value:       i.Name,
			Label:       i.Name,
			Description: status(i) + ", " + age(i),
		})
	}

	return picker.Select()
}

func interactive() bool {
	return tty.IsTerminal(os.Stdin) && tty.IsTerminal(os.Stdout)
}

func status(d docker.Daemon) string {
	if d.Ready {
		return "ready"
	}

	return "not ready"
}

func age(d docker.Daemon) string {
	return duration.HumanDuration(time.Since(d.Created))
}
