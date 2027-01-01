package docker

import (
	"fmt"
	"regexp"
	"strings"
)

const (
	// DefaultRegistry is the registry of images that do not name one.
	DefaultRegistry = "index.docker.io"

	defaultTag = "latest"
)

var (
	registryPattern   = regexp.MustCompile(`^([a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]*[a-zA-Z0-9])?)*|\[[a-fA-F0-9:]+\])(:[0-9]+)?$`)
	repositoryPattern = regexp.MustCompile(`^[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*)*$`)
	tagPattern        = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$`)
)

// Reference is a tagged image name with the defaults of Docker filled in.
type Reference struct {
	Registry   string
	Repository string
	Tag        string
}

// ParseReference parses [REGISTRY/]REPOSITORY[:TAG]. The first component is a
// registry only if it could not be part of a repository on Docker Hub, that is
// if it contains a dot or a port, or is "localhost".
func ParseReference(name string) (Reference, error) {
	ref := Reference{
		Registry: DefaultRegistry,
		Tag:      defaultTag,
	}

	if name == "" {
		return Reference{}, fmt.Errorf("image name is empty")
	}

	if strings.Contains(name, "@") {
		return Reference{}, fmt.Errorf("invalid image %q: want a tag, not a digest", name)
	}

	ref.Repository = name

	if host, rest, ok := strings.Cut(name, "/"); ok && (strings.ContainsAny(host, ".:") || host == "localhost") {
		ref.Registry = host
		ref.Repository = rest
	}

	if repository, tag, ok := strings.Cut(ref.Repository, ":"); ok {
		ref.Repository = repository
		ref.Tag = tag
	}

	if ref.Registry == "docker.io" {
		ref.Registry = DefaultRegistry
	}

	if ref.Registry == DefaultRegistry && !strings.Contains(ref.Repository, "/") {
		ref.Repository = "library/" + ref.Repository
	}

	switch {
	case !registryPattern.MatchString(ref.Registry):
		return Reference{}, fmt.Errorf("invalid image %q: bad registry %q", name, ref.Registry)

	case len(ref.Repository) > 255 || !repositoryPattern.MatchString(ref.Repository):
		return Reference{}, fmt.Errorf("invalid image %q: bad repository %q", name, ref.Repository)

	case !tagPattern.MatchString(ref.Tag):
		return Reference{}, fmt.Errorf("invalid image %q: bad tag %q", name, ref.Tag)
	}

	return ref, nil
}
