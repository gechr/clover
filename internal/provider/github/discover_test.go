package github_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/gechr/clover/internal/directive"
	"github.com/gechr/clover/internal/model"
	"github.com/gechr/clover/internal/provider"
	"github.com/gechr/clover/internal/provider/github"
	"github.com/stretchr/testify/require"
)

// tagsBody builds a JSON tags array of n entries, for exercising pagination.
func tagsBody(n int) string {
	var b strings.Builder
	b.WriteByte('[')
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"name":"1.0.%d","commit":{"sha":"s%d"}}`, i, i)
	}
	b.WriteByte(']')
	return b.String()
}

// pagedTags answers the first page with a full page advertising a next via the
// Link header, and the second with a short one, recording the page numbers
// requested. The first request carries no page param, so it records as page 1.
func pagedTags(pages *[]string) roundTripFunc {
	full, short := tagsBody(100), tagsBody(5)
	next := "https://api.github.com/repos/owner/name/tags?per_page=100&page=2"
	return func(req *http.Request) (*http.Response, error) {
		page := req.URL.Query().Get("page")
		if page == "" {
			page = "1"
		}
		*pages = append(*pages, page)
		if page == "1" {
			return linkResponse(req, full, next), nil
		}
		return jsonResponse(req, short), nil
	}
}

func TestDiscoverTagsShallowReadsOnePage(t *testing.T) {
	t.Parallel()

	var pages []string
	p := github.New(github.WithTransport(pagedTags(&pages)))
	res, err := p.Resource(directiveOf(directive.KV{Key: "repository", Value: "owner/name"}))
	require.NoError(t, err)

	candidates, err := p.Discover(t.Context(), res)
	require.NoError(t, err)
	require.Len(t, candidates, 100)
	require.Equal(t, []string{"1"}, pages, "the shallow default stops after the first page")
}

func TestDiscoverTagsDeepPaginates(t *testing.T) {
	t.Parallel()

	var pages []string
	p := github.New(github.WithTransport(pagedTags(&pages)))
	res, err := p.Resource(directiveOf(directive.KV{Key: "repository", Value: "owner/name"}))
	require.NoError(t, err)

	candidates, err := p.Discover(provider.WithDeep(t.Context(), true), res)
	require.NoError(t, err)
	require.Len(t, candidates, 105)
	require.Equal(t, []string{"1", "2"}, pages, "a deep lookup follows pages until a short one")
}

func TestDiscoverTagsShallowReportsTruncation(t *testing.T) {
	t.Parallel()

	// The anonymous REST tags endpoint is unordered, so a shallow first page
	// that parsed but left pages unread may still be missing the newest version
	// (or a constrained marker's older match) - it reports its truncation. The
	// deep fallback does not fire here since the page held parsable versions.
	var pages []string
	p := github.New(github.WithTransport(pagedTags(&pages)))
	res, err := p.Resource(directiveOf(directive.KV{Key: "repository", Value: "owner/name"}))
	require.NoError(t, err)

	var trunc []provider.Truncation
	ctx := provider.WithTruncationSink(t.Context(),
		func(t provider.Truncation) { trunc = append(trunc, t) })
	_, err = p.Discover(ctx, res)
	require.NoError(t, err)
	require.Equal(t, []string{"1"}, pages, "a parsable shallow page does not escalate")
	require.Len(t, trunc, 1,
		"the unordered REST listing left pages unread, so the lookup is truncated")
}

func TestDiscoverTagsDeepReportsNoTruncation(t *testing.T) {
	t.Parallel()

	// A deep lookup pages to exhaustion, so nothing is left unread and no
	// truncation is reported.
	var pages []string
	p := github.New(github.WithTransport(pagedTags(&pages)))
	res, err := p.Resource(directiveOf(directive.KV{Key: "repository", Value: "owner/name"}))
	require.NoError(t, err)

	var trunc []provider.Truncation
	ctx := provider.WithTruncationSink(provider.WithDeep(t.Context(), true),
		func(t provider.Truncation) { trunc = append(trunc, t) })
	_, err = p.Discover(ctx, res)
	require.NoError(t, err)
	require.Empty(t, trunc, "a deep lookup reads everything, so it is never truncated")
}

// roundTripFunc adapts a function to an http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// jsonTransport answers every request with body and records the requested path.
func jsonTransport(body string, path *string) roundTripFunc {
	return func(req *http.Request) (*http.Response, error) {
		*path = req.URL.Path
		return jsonResponse(req, body), nil
	}
}

// routeTransport answers each request with the body whose key is a substring of
// the request path, so a single provider can serve distinct endpoints.
func routeTransport(routes map[string]string) roundTripFunc {
	return func(req *http.Request) (*http.Response, error) {
		for key, body := range routes {
			if strings.Contains(req.URL.Path, key) {
				return jsonResponse(req, body), nil
			}
		}
		return nil, fmt.Errorf("no route for %s", req.URL.Path)
	}
}

// jsonResponse builds a 200 JSON response carrying body.
func jsonResponse(req *http.Request, body string) *http.Response {
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

// linkResponse builds a 200 JSON response advertising a next page via the Link
// header, mimicking GitHub's RFC 8288 pagination.
func linkResponse(req *http.Request, body, next string) *http.Response {
	resp := jsonResponse(req, body)
	resp.Header.Set("Link", "<"+next+`>; rel="next"`)
	return resp
}

func TestDiscoverTags(t *testing.T) {
	t.Parallel()

	const body = `[
		{"name": "v1.2.0", "commit": {"sha": "aaa"}},
		{"name": "v1.3.0", "commit": {"sha": "bbb"}},
		{"name": "nightly", "commit": {"sha": "ccc"}}
	]`
	var path string
	provider := github.New(github.WithTransport(jsonTransport(body, &path)))

	res, err := provider.Resource(directiveOf(directive.KV{Key: "repository", Value: "owner/name"}))
	require.NoError(t, err)
	candidates, err := provider.Discover(t.Context(), res)
	require.NoError(t, err)

	require.Equal(t, "/repos/owner/name/tags", path)
	require.Len(t, candidates, 3)
	require.Equal(t, "v1.2.0", candidates[0].Version)
	require.Equal(t, "aaa", candidates[0].Commit)
	require.NotNil(t, candidates[0].Semver)
	require.Nil(t, candidates[2].Semver, "non-semver tag yields a nil Semver")
}

func TestDiscoverReleases(t *testing.T) {
	t.Parallel()

	const releases = `[
		{"tag_name": "v2.0.0", "published_at": "2026-01-02T03:04:05Z", "draft": false,
		 "assets": [{"name": "tool_linux_amd64.tar.gz", "digest": "sha256:abc",
		             "browser_download_url": "https://h/tool_linux_amd64.tar.gz"}]},
		{"tag_name": "v2.1.0", "published_at": "2026-02-02T03:04:05Z", "draft": true}
	]`
	const tags = `[
		{"name": "v2.0.0", "commit": {"sha": "deadbeef"}}
	]`
	provider := github.New(github.WithTransport(routeTransport(map[string]string{
		"/releases": releases,
		"/tags":     tags,
	})))

	res, err := provider.Resource(directiveOf(
		directive.KV{Key: "repository", Value: "owner/name"},
		directive.KV{Key: "source", Value: "releases"},
	))
	require.NoError(t, err)
	candidates, err := provider.Discover(t.Context(), res)
	require.NoError(t, err)

	require.Len(t, candidates, 1, "draft release is skipped")
	require.Equal(t, "v2.0.0", candidates[0].Version)
	require.Equal(t, "deadbeef", candidates[0].Commit, "commit resolved by joining the tags list")
	require.False(t, candidates[0].PublishedAt.IsZero())
	require.Equal(t, []model.Asset{{
		Name:   "tool_linux_amd64.tar.gz",
		Digest: "sha256:abc",
		URL:    "https://h/tool_linux_amd64.tar.gz",
	}}, candidates[0].Assets, "release assets and their digests are captured")
}

func TestDiscoverReleasesPrereleaseFlag(t *testing.T) {
	t.Parallel()

	// A published (non-draft) release flagged pre-release on a clean tag: the
	// flag is captured so selection can exclude it without the tag saying so.
	const releases = `[
		{"tag_name": "v2.0.0", "published_at": "2026-01-02T03:04:05Z", "draft": false, "prerelease": false},
		{"tag_name": "v2.1.0", "published_at": "2026-02-02T03:04:05Z", "draft": false, "prerelease": true}
	]`
	const tags = `[{"name": "v2.0.0", "commit": {"sha": "deadbeef"}}]`
	provider := github.New(github.WithTransport(routeTransport(map[string]string{
		"/releases": releases,
		"/tags":     tags,
	})))

	res, err := provider.Resource(directiveOf(
		directive.KV{Key: "repository", Value: "owner/name"},
		directive.KV{Key: "source", Value: "releases"},
	))
	require.NoError(t, err)
	candidates, err := provider.Discover(t.Context(), res)
	require.NoError(t, err)

	require.Len(t, candidates, 2, "a flagged prerelease is still discovered, just marked")
	byTag := map[string]bool{}
	for _, c := range candidates {
		byTag[c.Version] = c.Prerelease
	}
	require.False(t, byTag["v2.0.0"], "stable release not flagged")
	require.True(t, byTag["v2.1.0"], "flagged release carries Prerelease")
}

func TestDiscoverReleasesUnmatchedTagHasNoCommit(t *testing.T) {
	t.Parallel()

	const releases = `[
		{"tag_name": "v9.9.9", "published_at": "2026-01-02T03:04:05Z", "draft": false}
	]`
	const tags = `[
		{"name": "v2.0.0", "commit": {"sha": "deadbeef"}}
	]`
	provider := github.New(github.WithTransport(routeTransport(map[string]string{
		"/releases": releases,
		"/tags":     tags,
	})))

	res, err := provider.Resource(directiveOf(
		directive.KV{Key: "repository", Value: "owner/name"},
		directive.KV{Key: "source", Value: "releases"},
	))
	require.NoError(t, err)
	candidates, err := provider.Discover(t.Context(), res)
	require.NoError(t, err)

	require.Len(t, candidates, 1)
	require.Empty(
		t,
		candidates[0].Commit,
		"a release tag outside the tags page resolves to no commit",
	)
}

// graphqlResponse wraps a data payload in the GraphQL envelope go-gh expects.
func graphqlResponse(req *http.Request, data string) *http.Response {
	return jsonResponse(req, `{"data":`+data+`}`)
}

func TestDiscoverTagsGraphQLWhenAuthenticated(t *testing.T) {
	t.Parallel()

	// A credential routes tag listing to the ordered GraphQL refs API. The
	// response order is preserved, and an annotated tag is peeled to its
	// commit.
	const data = `{"repository":{"refs":{
		"nodes":[
			{"name":"v1.3.0","target":{"__typename":"Commit","oid":"aaa"}},
			{"name":"v1.2.0","target":{"__typename":"Tag","oid":"tagobj","target":{"oid":"bbb"}}}
		],
		"pageInfo":{"hasNextPage":false,"endCursor":""}
	}}}`
	var path string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		path = req.URL.Path
		return graphqlResponse(req, data), nil
	})
	p := github.New(
		github.WithTransport(transport),
		github.WithStore(stubStore{token: "t", ok: true}),
	)
	res, err := p.Resource(directiveOf(directive.KV{Key: "repository", Value: "owner/name"}))
	require.NoError(t, err)

	candidates, err := p.Discover(t.Context(), res)
	require.NoError(t, err)
	require.Equal(t, "/graphql", path, "an authenticated lookup uses the GraphQL endpoint")
	require.Len(t, candidates, 2)
	require.Equal(t, "v1.3.0", candidates[0].Version)
	require.Equal(t, "aaa", candidates[0].Commit, "a lightweight tag's target is the commit")
	require.Equal(t, "bbb", candidates[1].Commit, "an annotated tag is peeled to its commit")
}

// TestDiscoverTagsGraphQLQualifierFiltersServerSide covers the qualifier hint
// on the authenticated path: a hinted lookup narrows the refs connection with
// the query variable, an unhinted one sends null and stays unfiltered.
func TestDiscoverTagsGraphQLQualifierFiltersServerSide(t *testing.T) {
	t.Parallel()

	var queries []any
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body struct {
			Variables map[string]any `json:"variables"`
		}
		require.NoError(t, json.NewDecoder(req.Body).Decode(&body))
		queries = append(queries, body.Variables["query"])
		return graphqlResponse(req, emptyRefs), nil
	})
	p := github.New(
		github.WithTransport(transport),
		github.WithStore(stubStore{token: "t", ok: true}),
	)
	res, err := p.Resource(directiveOf(directive.KV{Key: "repository", Value: "owner/name"}))
	require.NoError(t, err)

	_, err = p.Discover(provider.WithQualifier(t.Context(), "ent"), res)
	require.NoError(t, err)
	_, err = p.Discover(t.Context(), res)
	require.NoError(t, err)
	_, err = p.Discover(
		provider.WithTagPrefix(provider.WithQualifier(t.Context(), "ent"), "api/"),
		res,
	)
	require.NoError(t, err)
	require.Equal(t, []any{"ent", nil, "api/"}, queries,
		"a hint narrows the refs connection, the tag-prefix winning over the qualifier")
}

// emptyRefs is a GraphQL refs payload with no tags, for tests that only need to
// observe the request (not the candidates).
const emptyRefs = `{"repository":{"refs":` +
	`{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}`

func TestDiscoverAPIBaseRouting(t *testing.T) {
	t.Parallel()

	// github.com is served at api.github.com; a GitHub Enterprise Server host
	// serves its API under https://<host>/api/v3, mirroring go-gh's host
	// mapping.
	tests := []struct {
		name, host, wantURL string
	}{
		{
			name:    "github.com uses api.github.com",
			wantURL: "https://api.github.com/repos/owner/name/tags?per_page=100",
		},
		{
			name:    "enterprise host uses /api/v3 on the host",
			host:    "ghe.example.com",
			wantURL: "https://ghe.example.com/api/v3/repos/owner/name/tags?per_page=100",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var gotURL string
			transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				gotURL = req.URL.String()
				return jsonResponse(req, `[]`), nil
			})
			p := github.New(github.WithTransport(transport))
			pairs := []directive.KV{{Key: "repository", Value: "owner/name"}}
			if tt.host != "" {
				pairs = append(pairs, directive.KV{Key: "host", Value: tt.host})
			}
			res, err := p.Resource(directiveOf(pairs...))
			require.NoError(t, err)

			_, err = p.Discover(t.Context(), res)
			require.NoError(t, err)
			require.Equal(t, tt.wantURL, gotURL)
		})
	}
}

// TestPATBoundToHost covers the exfiltration guard: the host-independent PAT is
// sent to the default host but withheld from a marker that names a different
// host, so a marker-controlled host= cannot redirect the token to an attacker.
func TestPATBoundToHost(t *testing.T) {
	t.Parallel()

	var auth string
	capture := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		auth = req.Header.Get("Authorization")
		if strings.Contains(req.URL.Path, "graphql") {
			return graphqlResponse(req, emptyRefs), nil
		}
		return jsonResponse(req, `[]`), nil
	})

	// Default host: authenticated, so the GraphQL client attaches the token.
	def := github.New(github.WithToken("secret"), github.WithTransport(capture))
	res, err := def.Resource(directiveOf(directive.KV{Key: "repository", Value: "owner/name"}))
	require.NoError(t, err)
	_, err = def.Discover(t.Context(), res)
	require.NoError(t, err)
	require.Equal(t, "token secret", auth, "PAT is sent to the default host")

	// Foreign host: the PAT is withheld, so discovery falls to the anonymous
	// REST path with no Authorization header.
	auth = ""
	foreign := github.New(github.WithToken("secret"), github.WithTransport(capture))
	res, err = foreign.Resource(directiveOf(
		directive.KV{Key: "repository", Value: "owner/name"},
		directive.KV{Key: "host", Value: "ghe.example.com"},
	))
	require.NoError(t, err)
	_, err = foreign.Discover(t.Context(), res)
	require.NoError(t, err)
	require.Empty(t, auth, "PAT must not be sent to a non-default host")
}

// TestDeepStopsAtForeignOrigin covers the pagination guard: a deep lookup does
// not follow a Link next URL to a different origin, so the credential cannot
// leak off the starting host.
func TestDeepStopsAtForeignOrigin(t *testing.T) {
	t.Parallel()

	var hosts []string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		hosts = append(hosts, req.URL.Host)
		return linkResponse(req, `[{"name":"v1.0.0","commit":{"sha":"a"}}]`,
			"https://attacker.example/api/v3/repos/owner/name/tags?page=2"), nil
	})
	p := github.New(github.WithTransport(transport))
	res, err := p.Resource(directiveOf(directive.KV{Key: "repository", Value: "owner/name"}))
	require.NoError(t, err)

	got, err := p.Discover(provider.WithDeep(t.Context(), true), res)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, []string{"api.github.com"}, hosts,
		"must not follow a next link to a foreign origin")
}

// unparsableTagsBody builds a full page of tags none of which parse as a
// version, mimicking a legacy tag namespace that sorts ahead of real releases.
func unparsableTagsBody(n int) string {
	var b strings.Builder
	b.WriteByte('[')
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"name":"weekly-%d","commit":{"sha":"w%d"}}`, i, i)
	}
	b.WriteByte(']')
	return b.String()
}

func TestDiscoverTagsRESTFallsBackToDeep(t *testing.T) {
	t.Parallel()

	// Anonymously the REST tags endpoint is unordered: a full first page can
	// hold no parsable version (e.g. golang/go's legacy weekly.* tags), so
	// discovery escalates to a deep lookup to reach the real versions on a
	// later page.
	unparsable, parsable := unparsableTagsBody(100), `[{"name":"1.26.4","commit":{"sha":"s"}}]`
	next := "https://api.github.com/repos/owner/name/tags?per_page=100&page=2"
	var pages []string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		page := req.URL.Query().Get("page")
		if page == "" {
			page = "1"
		}
		pages = append(pages, page)
		if page == "1" {
			return linkResponse(req, unparsable, next), nil
		}
		return jsonResponse(req, parsable), nil
	})
	p := github.New(github.WithTransport(transport)) // no store = anonymous = REST
	res, err := p.Resource(directiveOf(directive.KV{Key: "repository", Value: "owner/name"}))
	require.NoError(t, err)

	candidates, err := p.Discover(t.Context(), res)
	require.NoError(t, err)
	require.Equal(t, []string{"1", "1", "2"}, pages,
		"shallow page 1, then a deep re-list (page 1 cache-absorbed in production) reaches page 2")
	require.NotNil(t, candidates[len(candidates)-1].Semver,
		"the deep page's real version is discovered")
}
