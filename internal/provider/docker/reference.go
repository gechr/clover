package docker

import (
	"fmt"
	"strings"

	"github.com/gechr/clover/internal/constant"
	"github.com/gechr/clover/internal/oci"
	"github.com/gechr/x/set"
	xstrings "github.com/gechr/x/strings"
)

// Registry hosts that all mean Docker Hub. Docker Hub is addressed by several
// aliases (and an empty registry= defaults to it); the canonical registry host
// is registry-1.docker.io, but tag discovery uses the richer hub.docker.com API
// rather than the registry, so the alias is recorded as dockerHub instead.
const (
	hubAPIHost          = "hub.docker.com"       // Docker Hub's web API (newest-first tags, with dates)
	hubRegistryHost     = "registry-1.docker.io" // Docker Hub's OCI registry (manifests, digests)
	hubAuthHost         = "index.docker.io"      // the host docker login stores Hub credentials under
	hubDefaultNamespace = "library/"             // implicit namespace for a bare official image
)

// dockerHubAliases are the registry= values that resolve to Docker Hub.
var dockerHubAliases = set.New(
	"",
	"docker.io",
	"index.docker.io",
	"registry-1.docker.io",
	"registry.hub.docker.com",
	hubAPIHost,
)

// reference is docker's validated descriptor: the registry host and the
// repository path within it, plus whether it points at Docker Hub - which has
// its own, richer tags API and an implicit library/ namespace for bare names.
// platform, when set, pins a specific os/arch manifest digest instead of the
// multi-arch index digest.
type reference struct {
	registry   string
	repository string
	platform   string
	dockerHub  bool
}

// splitHost separates an inline registry host from a repository path when the
// first segment looks like a host. The canonical Docker rule (matching
// `docker pull`): the first segment is a host if it contains a "." or a ":"
// (port), or equals "localhost". So ghcr.io/owner/img splits to host ghcr.io +
// repo owner/img, but library/redis and team/app (no dot) stay whole repository
// paths. A single-segment value never splits.
func splitHost(repository string) (string, string) {
	first, rest, ok := strings.Cut(repository, "/")
	if ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		return first, rest
	}
	return "", repository
}

// newReference validates and normalizes a registry host and repository path. An
// empty or Docker Hub registry routes to the Hub API; a bare single-segment
// repository on Docker Hub gains the implicit library/ namespace (nginx ->
// library/nginx), matching docker's own resolution. With no explicit registry,
// an inline host on the repository (ghcr.io/owner/img) is split out, so a
// `docker pull`-shaped reference works without a separate registry=.
func newReference(registry, repository, platform string) (reference, error) {
	registry = strings.TrimSuffix(strings.TrimPrefix(registry, constant.SchemeHTTPS), "/")
	repository = strings.Trim(repository, "/")
	switch {
	case repository == "":
		return reference{}, fmt.Errorf("docker: %q is required", keyRepository)
	case strings.ContainsAny(repository, " \t"):
		return reference{}, fmt.Errorf(
			"docker: %q must not contain whitespace, got %q",
			keyRepository,
			repository,
		)
	case strings.Contains(repository, "://"):
		return reference{}, fmt.Errorf(
			"docker: put the registry host in %q, not %q (got %q)",
			keyRegistry, keyRepository, repository,
		)
	}
	if err := validatePlatform(platform); err != nil {
		return reference{}, err
	}

	// Explicit registry= always wins; only an unset registry parses an inline
	// host.
	if registry == "" {
		if host, repo := splitHost(repository); host != "" {
			registry, repository = host, repo
		}
	}

	if dockerHubAliases.Contains(registry) {
		if !strings.Contains(repository, "/") {
			repository = hubDefaultNamespace + repository
		}
		return reference{
			registry:   hubAPIHost,
			repository: repository,
			platform:   platform,
			dockerHub:  true,
		}, nil
	}
	return reference{registry: registry, repository: repository, platform: platform}, nil
}

// validatePlatform rejects a platform that is not os/arch (exactly one slash,
// both halves non-empty, no whitespace). An empty platform is valid and means
// "pin the multi-arch index digest", the default.
func validatePlatform(platform string) error {
	if platform == "" {
		return nil
	}
	os, arch, ok := strings.Cut(platform, "/")
	if !ok || xstrings.AnyEmpty(os, arch) || strings.ContainsAny(platform, " \t") {
		return fmt.Errorf("docker: %q must be os/arch, got %q", keyPlatform, platform)
	}
	return nil
}

// String returns a human-readable label for the reference.
func (r reference) String() string {
	if r.dockerHub {
		return "docker.io/" + r.repository
	}
	return r.registry + "/" + r.repository
}

// url is the reference's upstream web page, mirroring String: a Docker Hub
// repository links to its hub.docker.com page (the /_ namespace for official
// library images), and any other registry to its host path.
func (r reference) url() string {
	if r.dockerHub {
		if name, ok := strings.CutPrefix(r.repository, hubDefaultNamespace); ok {
			return constant.SchemeHTTPS + hubAPIHost + "/_/" + name
		}
		return constant.SchemeHTTPS + hubAPIHost + "/r/" + r.repository
	}
	return constant.SchemeHTTPS + r.registry + "/" + r.repository
}

// registryV2Host is the OCI registry host that serves manifests for the
// reference. Docker Hub discovery uses its web API, but digests come from the
// registry, so Hub maps to registry-1.docker.io.
func (r reference) registryV2Host() string {
	if r.dockerHub {
		return hubRegistryHost
	}
	return r.registry
}

// authHost is the host credentials are keyed under. Docker login stores Hub
// credentials under index.docker.io, not the web-API or registry host.
func (r reference) authHost() string {
	if r.dockerHub {
		return hubAuthHost
	}
	return r.registry
}

// ociRepo is the repository for tag discovery on a (non-Hub) OCI registry,
// where the registry host both serves /v2 and keys credentials.
func (r reference) ociRepo() oci.Repo {
	return oci.Repo{Host: r.registry, Repository: r.repository}
}

// manifestRepo is the repository for digest resolution: manifests come from the
// registry v2 host, but credentials are keyed under the (possibly distinct)
// auth host - the two diverge for Docker Hub.
func (r reference) manifestRepo() oci.Repo {
	return oci.Repo{
		Host:       r.registryV2Host(),
		AuthHost:   r.authHost(),
		Repository: r.repository,
		Platform:   r.platform,
	}
}
