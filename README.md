# Loop

## Installation

#### MacOS / Linux

[Homebrew](https://brew.sh)

```
brew install --cask adrianliechti/tap/loop
```

#### Windows

[Scoop](https://scoop.sh)

```shell
scoop bucket add adrianliechti https://github.com/adrianliechti/scoop-bucket
scoop install adrianliechti/loop
```

## Usage

All commands use the current context of your kubeconfig, unless `--context` or `--kubeconfig` say otherwise. Press Ctrl+C to end them, which also cleans up.

#### Connect to all services

Makes the services, ingresses and gateways of the cluster available under their own names and ports.

```shell
sudo loop connect
curl http://web.default:8080
```

This adds loopback addresses and entries in the hosts file, and therefore needs root (or an elevated prompt on Windows). Use `-n` to limit it to some namespaces.

#### Forward single ports

Reaches whatever a pod of the cluster can reach, such as a managed database.

```shell
loop tunnel web.default:8080
loop tunnel 5432:db.example.com:5432 9000:web.default:8080
```

#### Run a container

```shell
loop run alpine
loop run -p 8080:80 -v .:/usr/share/nginx/html nginx
loop run -v .:/src golang -- sh -c "cd /src && go test ./..."
```

Directories are mounted live, in both directions. Ports and volumes require Kubernetes 1.29 or newer, and a cluster that allows privileged pods for volumes.

#### Build an image

Builds and pushes an image without a local Docker.

```shell
loop build --image registry.example.com/app:1.0 .
```

Set `LOOP_REGISTRY_USERNAME` and `LOOP_REGISTRY_PASSWORD` if the registry requires a login.

#### Use Docker

Runs a Docker daemon in the cluster, which stays until it is deleted. This needs a cluster that allows privileged pods. While connected, `docker` and `docker compose` use it, including local directories and published ports.

```shell
loop docker create
loop docker connect
loop docker delete
```

## Development

```shell
go test ./...

# against the current cluster, as root to include "connect"
go test -tags integration ./test
```
