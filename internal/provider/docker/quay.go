package docker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	neturl "net/url"
	"strconv"
	"time"

	"github.com/gechr/clover/internal/model"
	"github.com/gechr/clover/internal/provider"
)

// quayHost is Quay's registry host. Its web API lists tags newest-first with
// push dates, which the OCI tags list it also serves lacks.
const quayHost = "quay.io"

// errQuayDenied marks a Quay API refusal to list a repository anonymously
// (private or missing), which first-page discovery falls back on.
var errQuayDenied = errors.New("anonymous access denied")

// quayTags is the subset of the Quay tags response clover reads. StartTS is the
// Unix time the tag began pointing at its current manifest - its push date.
// HasAdditional reports a further page.
type quayTags struct {
	HasAdditional bool `json:"has_additional"`
	Tags          []struct {
		Name    string `json:"name"`
		StartTS int64  `json:"start_ts"`
	} `json:"tags"`
}

// discoverQuay lists tags via the Quay API, newest-first and with dates. A
// shallow lookup reads only the first (newest) page; a deep lookup reads every
// page. The API answers a private or missing repository with 401 when called
// anonymously, so those fall back to the registry tags list, which uses the
// docker login credentials but carries no dates.
func (p *Provider) discoverQuay(ctx context.Context, ref reference) ([]model.Candidate, error) {
	query := neturl.Values{}
	query.Set("onlyActiveTags", "true")
	query.Set("limit", strconv.Itoa(pageSize))
	// filter_tag_name=like: narrows tags by substring server-side, the same
	// track-scoping the Hub API's name= gives.
	if q := cmp.Or(provider.TagPrefix(ctx), provider.Qualifier(ctx)); q != "" {
		query.Set("filter_tag_name", "like:"+q)
	}
	base := fmt.Sprintf("https://%s/api/v1/repository/%s/tag/", quayHost, ref.repository)

	var candidates []model.Candidate
	for n := 1; ; n++ {
		query.Set("page", strconv.Itoa(n))
		page, err := p.quayPage(ctx, base+"?"+query.Encode(), n)
		if errors.Is(err, errQuayDenied) && n == 1 {
			return p.discoverRegistry(ctx, ref)
		}
		if err != nil {
			return nil, err
		}
		for _, t := range page.Tags {
			candidates = append(candidates, candidate(t.Name, quayTime(t.StartTS)))
		}
		if !page.HasAdditional {
			break
		}
		if !provider.Deep(ctx) {
			provider.NoteTruncated(ctx, ref.String(), ref.url())
			break
		}
	}
	return candidates, nil
}

// quayPage fetches and decodes page n of Quay tags, anonymously. A status
// error carries no docker login hint, since this API never sends credentials.
func (p *Provider) quayPage(ctx context.Context, url string, n int) (quayTags, error) {
	resp, err := p.client.Get(ctx, url, "")
	if err != nil {
		return quayTags{}, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return quayTags{}, fmt.Errorf(
			"docker: list quay tags (page %d): %s: %w", n, resp.Status, errQuayDenied,
		)
	default:
		return quayTags{}, fmt.Errorf("docker: list quay tags (page %d): %s", n, resp.Status)
	}

	var page quayTags
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		return quayTags{}, fmt.Errorf("docker: decode quay tags: %w", err)
	}
	return page, nil
}

// quayTime converts a Quay start_ts to a time, leaving a missing one zero so
// the tag counts as undated rather than dated to the Unix epoch.
func quayTime(ts int64) time.Time {
	if ts <= 0 {
		return time.Time{}
	}
	return time.Unix(ts, 0).UTC()
}
