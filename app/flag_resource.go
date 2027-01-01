package app

import (
	"github.com/adrianliechti/go-cli"
)

var ContainerFlag = &cli.StringFlag{
	Name:  "container",
	Usage: "container of the pod (default: the first one)",
}

func Container(cmd *cli.Command) string {
	container, _ := ContainerFlag.Lookup(cmd)
	return container
}

var NamespaceFlag = &cli.StringFlag{
	Name:    "namespace",
	Aliases: []string{"n"},
	Usage:   "namespace to use (default: the one of the kubeconfig context)",
}

func Namespace(cmd *cli.Command) string {
	namespace, _ := NamespaceFlag.Lookup(cmd)
	return namespace
}

var NamespacesFlag = &cli.StringSliceFlag{
	Name:    "namespace",
	Aliases: []string{"n"},
	Usage:   "namespaces to connect (default: all)",
}

func Namespaces(cmd *cli.Command) []string {
	namespaces, _ := NamespacesFlag.Lookup(cmd)
	return namespaces
}

var ScopeFlag = &cli.StringFlag{
	Name:  "scope",
	Usage: "namespace whose services are reachable by their short name",
}

func Scope(cmd *cli.Command) string {
	scope, _ := ScopeFlag.Lookup(cmd)
	return scope
}
