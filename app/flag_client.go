package app

import (
	"github.com/adrianliechti/go-cli"
	"github.com/adrianliechti/loop/pkg/kubernetes"
)

var KubeconfigFlag = &cli.StringFlag{
	Name:  "kubeconfig",
	Usage: "path to the kubeconfig file",
}

var ContextFlag = &cli.StringFlag{
	Name:  "context",
	Usage: "name of the kubeconfig context to use",
}

// Client connects to the cluster selected by the global flags.
func Client(cmd *cli.Command) (kubernetes.Client, error) {
	kubeconfig, _ := KubeconfigFlag.Lookup(cmd)
	context, _ := ContextFlag.Lookup(cmd)

	return kubernetes.NewFromFile(kubeconfig, context)
}
