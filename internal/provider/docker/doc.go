// Package docker resolves container image versions from a registry's tags,
// using Docker Hub's API for hub.docker.com, Quay's API for quay.io, and the
// OCI registry v2 bearer-token challenge elsewhere, piggybacking on the user's
// existing docker login for credentials.
package docker
