package executor

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
)

var (
	registryHost = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)
	registryPath = regexp.MustCompile(`^[a-z0-9]+([._-][a-z0-9]+)*$`)
)

// ValidateDockerHubMirror accepts a registry host with an optional port and repository prefix.
func ValidateDockerHubMirror(mirror string) error {
	if mirror == "" {
		return nil
	}
	invalid := errors.New("DURPDEPLOY_DOCKERHUB_MIRROR requires a registry host and optional repository prefix")
	parts := strings.Split(mirror, "/")
	host, port, hasPort := strings.Cut(parts[0], ":")
	if !registryHost.MatchString(host) || (!hasPort && host != "localhost" && !strings.Contains(host, ".")) {
		return invalid
	}
	if hasPort {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 || port[0] == '0' {
			return invalid
		}
	}
	for _, segment := range parts[1:] {
		if !registryPath.MatchString(segment) {
			return invalid
		}
	}
	return nil
}

func (r *ContainerExecutor) stagingImage() string {
	if r.dockerHubMirror == "" {
		return stagingHelperImage
	}
	return r.dockerHubMirror + strings.TrimPrefix(stagingHelperImage, "docker.io")
}
