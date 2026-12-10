package docker_test

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gechr/clover/internal/directive"
	"github.com/gechr/clover/internal/model"
	"github.com/gechr/clover/internal/provider"
	"github.com/gechr/clover/internal/provider/docker"
	"github.com/stretchr/testify/require"
)

// quayResource resolves an inline quay.io repository against p.
func quayResource(t *testing.T, p *docker.Provider) provider.Resource {
	t.Helper()
	res, err := p.Resource(directiveOf(
		directive.KV{Key: "repository", Value: "quay.io/prometheus/prometheus"},
	))
	require.NoError(t, err)
	return res
}

// versions lists the candidates' raw versions, in discovery order.
func versions(candidates []model.Candidate) []string {
	out := make([]string, 0, len(candidates))
	for _, c := range candidates {
		out = append(out, c.Version)
	}
	return out
}

// statusResponse builds a bodiless response with the given status code.
func statusResponse(req *http.Request, code int) *http.Response {
	return &http.Response{
		StatusCode: code,
		Status:     fmt.Sprintf("%d %s", code, http.StatusText(code)),
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("")),
		Request:    req,
	}
}

// TestDiscoverQuayFixture serves testdata/quay-tags.json, a real, verbatim
// first page of quay.io's tag API (limit=9) with the full field set the
// provider ignores, so the test exercises the actual shape and newest-first
// order.
func TestDiscoverQuayFixture(t *testing.T) {
	t.Parallel()

	body, err := os.ReadFile(filepath.Join("testdata", "quay-tags.json"))
	require.NoError(t, err)

	var gotPath, gotQuery string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotPath, gotQuery = req.URL.Path, req.URL.RawQuery
		return jsonResponse(req, string(body)), nil
	})
	p := docker.New(docker.WithTransport(transport), anon())

	var truncated []provider.Truncation
	ctx := provider.WithTruncationSink(
		t.Context(),
		func(t provider.Truncation) { truncated = append(truncated, t) },
	)
	candidates, err := p.Discover(ctx, quayResource(t, p))
	require.NoError(t, err)

	require.Equal(t, "/api/v1/repository/prometheus/prometheus/tag/", gotPath)
	require.Equal(t, "limit=100&onlyActiveTags=true&page=1", gotQuery)
	require.Equal(t, []string{
		"v3.13.7-distroless",
		"v3.13.7",
		"v3.13.7-busybox",
		"main-distroless",
		"main",
		"main-busybox",
		"v3.17.0-rc.1-distroless",
		"v3.17.0-rc.1",
		"v3.17.0-rc.1-busybox",
	}, versions(candidates))
	require.Equal(t, time.Date(2026, 12, 9, 17, 28, 7, 0, time.UTC), candidates[1].PublishedAt,
		"start_ts dates the tag")
	require.Nil(t, candidates[4].Semver, "a non-semver tag yields a nil Semver")
	require.Equal(t, []provider.Truncation{{
		Resource: "quay.io/prometheus/prometheus",
		URL:      "https://quay.io/prometheus/prometheus",
	}}, truncated, "a shallow lookup with has_additional notes the truncation")
}

func TestDiscoverQuayFiltersServerSide(t *testing.T) {
	t.Parallel()

	var gotQuery string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotQuery = req.URL.RawQuery
		return jsonResponse(req, `{"tags":[],"page":1,"has_additional":false}`), nil
	})
	p := docker.New(docker.WithTransport(transport), anon())
	res := quayResource(t, p)

	ctx := provider.WithQualifier(t.Context(), "distroless")
	_, err := p.Discover(ctx, res)
	require.NoError(t, err)
	require.Equal(t, "filter_tag_name=like%3Adistroless&limit=100&onlyActiveTags=true&page=1",
		gotQuery, "a qualifier hint narrows the listing server-side")

	_, err = p.Discover(provider.WithTagPrefix(ctx, "v3."), res)
	require.NoError(t, err)
	require.Equal(t, "filter_tag_name=like%3Av3.&limit=100&onlyActiveTags=true&page=1",
		gotQuery, "the tag-prefix wins over the qualifier")
}

func TestDiscoverQuayDeepPaginates(t *testing.T) {
	t.Parallel()

	var pages []string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		page := req.URL.Query().Get("page")
		pages = append(pages, page)
		if page == "2" {
			return jsonResponse(req, `{"tags":[{"name":"1.0.0","start_ts":1700000000}],`+
				`"page":2,"has_additional":false}`), nil
		}
		return jsonResponse(req, `{"tags":[{"name":"1.2.0","start_ts":1700000200},`+
			`{"name":"1.1.0","start_ts":1700000100}],"page":1,"has_additional":true}`), nil
	})
	p := docker.New(docker.WithTransport(transport), anon())

	var truncated []provider.Truncation
	ctx := provider.WithTruncationSink(provider.WithDeep(t.Context(), true),
		func(t provider.Truncation) { truncated = append(truncated, t) })
	candidates, err := p.Discover(ctx, quayResource(t, p))
	require.NoError(t, err)

	require.Equal(t, []string{"1.2.0", "1.1.0", "1.0.0"}, versions(candidates))
	require.Equal(t, []string{"1", "2"}, pages, "a deep lookup reads until has_additional is false")
	require.Empty(t, truncated, "a deep lookup exhausts the pages, so nothing is truncated")
}

func TestDiscoverQuayMissingStartIsUndated(t *testing.T) {
	t.Parallel()

	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonResponse(req, `{"tags":[{"name":"1.0.0","start_ts":null},{"name":"1.1.0"}],`+
			`"page":1,"has_additional":false}`), nil
	})
	p := docker.New(docker.WithTransport(transport), anon())

	candidates, err := p.Discover(t.Context(), quayResource(t, p))
	require.NoError(t, err)

	require.Equal(t, []string{"1.0.0", "1.1.0"}, versions(candidates))
	require.True(t, candidates[0].PublishedAt.IsZero(), "a null start_ts leaves the tag undated")
	require.True(t, candidates[1].PublishedAt.IsZero(), "a missing start_ts leaves the tag undated")
}

// TestDiscoverQuayFallsBackToRegistry covers a repository the anonymous API
// cannot list (private or missing): discovery falls back to the registry tags
// list, which authenticates with docker login credentials but carries no dates.
func TestDiscoverQuayFallsBackToRegistry(t *testing.T) {
	t.Parallel()

	for _, code := range []int{
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
	} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			t.Parallel()

			var registryPath string
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.HasPrefix(req.URL.Path, "/api/v1/"):
					return statusResponse(req, code), nil
				case strings.Contains(req.URL.Path, "/token"):
					return jsonResponse(req, `{"token":"abc"}`), nil
				case strings.Contains(req.URL.Path, "/tags/list"):
					if req.Header.Get("Authorization") == "" {
						return challengeResponse(req), nil
					}
					registryPath = req.URL.Host + req.URL.Path
					return jsonResponse(req, `{"tags":["1.0.0","1.1.0"]}`), nil
				}
				return nil, fmt.Errorf("no route for %s", req.URL)
			})
			p := docker.New(docker.WithTransport(transport), anon())

			candidates, err := p.Discover(t.Context(), quayResource(t, p))
			require.NoError(t, err)

			require.Equal(t, "quay.io/v2/prometheus/prometheus/tags/list", registryPath)
			require.Equal(t, []string{"1.0.0", "1.1.0"}, versions(candidates))
			require.True(
				t,
				candidates[0].PublishedAt.IsZero(),
				"the registry tags list has no dates",
			)
		})
	}
}

func TestDiscoverQuayStatusError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		code int
		want string
	}{
		{
			http.StatusInternalServerError,
			"docker: list quay tags (page 1): 500 Internal Server Error",
		},
		// The API is read anonymously, so a rate limit carries no docker login hint.
		{http.StatusTooManyRequests, "docker: list quay tags (page 1): 429 Too Many Requests"},
	}
	for _, tt := range tests {
		t.Run(http.StatusText(tt.code), func(t *testing.T) {
			t.Parallel()

			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return statusResponse(req, tt.code), nil
			})
			p := docker.New(docker.WithTransport(transport), anon())

			_, err := p.Discover(t.Context(), quayResource(t, p))
			require.EqualError(t, err, tt.want)
		})
	}
}

// TestDiscoverQuayDeniedAfterFirstPage covers a denial mid-way through a deep
// lookup: only a first-page denial means the repository is private or missing,
// so a later one fails rather than falling back with a partial listing.
func TestDiscoverQuayDeniedAfterFirstPage(t *testing.T) {
	t.Parallel()

	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Query().Get("page") == "2" {
			return statusResponse(req, http.StatusUnauthorized), nil
		}
		return jsonResponse(req, `{"tags":[{"name":"1.1.0","start_ts":1700000100}],`+
			`"page":1,"has_additional":true}`), nil
	})
	p := docker.New(docker.WithTransport(transport), anon())

	_, err := p.Discover(provider.WithDeep(t.Context(), true), quayResource(t, p))
	require.EqualError(t, err,
		"docker: list quay tags (page 2): 401 Unauthorized: anonymous access denied")
}

// TestDiscoverQuayHostIsCaseInsensitive routes a mixed-case quay.io host,
// which pulls fine, through the dated API, while the reference keeps its own
// spelling for labels and the registry fallback.
func TestDiscoverQuayHostIsCaseInsensitive(t *testing.T) {
	t.Parallel()

	var gotURL string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotURL = req.URL.Host + req.URL.Path
		return jsonResponse(req, `{"tags":[{"name":"1.0.0","start_ts":1700000000}],`+
			`"page":1,"has_additional":false}`), nil
	})
	p := docker.New(docker.WithTransport(transport), anon())

	res, err := p.Resource(directiveOf(
		directive.KV{Key: "repository", Value: "Quay.io/prometheus/prometheus"},
	))
	require.NoError(t, err)
	candidates, err := p.Discover(t.Context(), res)
	require.NoError(t, err)

	require.Equal(t, "quay.io/api/v1/repository/prometheus/prometheus/tag/", gotURL)
	require.Equal(t, []string{"1.0.0"}, versions(candidates))
	require.Equal(t, time.Unix(1700000000, 0).UTC(), candidates[0].PublishedAt)
	require.Equal(t, "Quay.io/prometheus/prometheus", p.Describe(res))
}
