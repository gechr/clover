package gitlab

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"time"

	"github.com/gechr/clover/internal/dates"
	"github.com/gechr/clover/internal/forge"
	"github.com/gechr/clover/internal/model"
	"github.com/gechr/clover/internal/provider"
	"github.com/gechr/clover/internal/version"
	xslices "github.com/gechr/x/slices"
)

// perPage is the page size, GitLab's ceiling for the list endpoints. A shallow
// lookup reads only the first page - enough for selection, since the listing is
// newest-first - so a marker costs one request. A deep lookup pages to
// exhaustion.
const perPage = 100

// tag is the subset of the /repository/tags response clover reads. CreatedAt is
// the tag's own creation time (cooldown's basis), not the target commit's
// date - a tag cut today on an old commit must read as new. GitLab returns null
// for a lightweight tag, which decodes to the zero time, leaving cooldown inert
// rather than falsely aged.
type tag struct {
	Name      string            `json:"name"`
	CreatedAt dates.ReleaseTime `json:"created_at"`
	Commit    struct {
		ID string `json:"id"`
	} `json:"commit"`
}

// release is the subset of the /releases response clover reads. UpcomingRelease
// marks a release dated in the future, which is not yet published and so is not
// a candidate. assets.links are arbitrary URLs GitLab attaches to a release;
// unlike a GitHub asset they carry no content digest, so a follower cannot
// source a sha256 without a download.
type release struct {
	TagName         string            `json:"tag_name"`
	ReleasedAt      dates.ReleaseTime `json:"released_at"`
	UpcomingRelease bool              `json:"upcoming_release"`
	Commit          struct {
		ID string `json:"id"`
	} `json:"commit"`
	Assets struct {
		Links []struct {
			Name           string `json:"name"`
			URL            string `json:"url"`
			DirectAssetURL string `json:"direct_asset_url"`
		} `json:"links"`
	} `json:"assets"`
}

// Discover lists candidate versions for a resource from tags or releases.
func (p *Provider) Discover(ctx context.Context, r provider.Resource) ([]model.Candidate, error) {
	res, ok := r.(resource)
	if !ok {
		return nil, fmt.Errorf("gitlab: invalid resource %T", r)
	}

	switch res.source {
	case forge.SourceReleases:
		return p.discoverReleases(ctx, res)
	case forge.SourceTags:
		return p.discoverTags(ctx, res)
	}
	return nil, fmt.Errorf("gitlab: unknown source %q", res.source)
}

// discoverTags lists a project's tags as candidates, ordered highest-version
// first by the order_by=version&sort=desc query, so the shallow first page
// holds the latest version - not the most recently updated tag, which a
// backport to an old release line would otherwise float to the top.
func (p *Provider) discoverTags(ctx context.Context, res resource) ([]model.Candidate, error) {
	// search= filters tags server-side (a ^-anchored prefix or a bare
	// substring) and composes with the version ordering. Every tag selection
	// can accept carries the hinted tag-prefix or qualifier, so the filter only
	// skips tags that could never be selected. The prefix wins when both are
	// set, being the stronger constraint.
	var search string
	switch {
	case provider.TagPrefix(ctx) != "":
		search = "&search=" + url.QueryEscape("^"+provider.TagPrefix(ctx))
	case provider.Qualifier(ctx) != "":
		search = "&search=" + url.QueryEscape(provider.Qualifier(ctx))
	}
	// The listing is version-ordered, so a page reaching below the hinted floor
	// is the last one that can hold a selectable version - later pages are
	// lower still, and selection cannot pick below the current version.
	floor := versionFloor(ctx)
	tags, truncated, err := listAll(
		ctx, p.rest, "tags", res.host, p.credential(res.host),
		func(page int) string {
			return fmt.Sprintf(
				"projects/%s/repository/tags?order_by=version&sort=desc&per_page=%d&page=%d",
				res.projectID(),
				perPage,
				page,
			) + search
		},
		func(batch []tag) bool { return belowFloor(batch, floor) },
	)
	if err != nil {
		return nil, err
	}
	if truncated {
		provider.NoteTruncated(ctx, p.Describe(res), webURL(res)+"/-/tags")
	}

	candidates := xslices.Map(tags, func(t tag) model.Candidate {
		return candidate(t.Name, t.Commit.ID, t.CreatedAt.Time, nil)
	})
	return candidates, nil
}

// discoverReleases lists a project's releases as candidates. The endpoint is
// newest-first by release date.
func (p *Provider) discoverReleases(ctx context.Context, res resource) ([]model.Candidate, error) {
	releases, truncated, err := listAll[release](
		ctx, p.rest, "releases", res.host, p.credential(res.host),
		func(page int) string {
			return fmt.Sprintf(
				"projects/%s/releases?per_page=%d&page=%d",
				res.projectID(),
				perPage,
				page,
			)
		},
		nil, // date-ordered, so no version floor applies
	)
	if err != nil {
		return nil, err
	}
	if truncated {
		provider.NoteTruncated(ctx, p.Describe(res), webURL(res)+"/-/releases")
	}

	candidates := make([]model.Candidate, 0, len(releases))
	for _, rel := range releases {
		// An upcoming release is scheduled but not yet published, so it is not
		// a candidate - mirroring the github provider dropping draft releases.
		if rel.TagName == "" || rel.UpcomingRelease {
			continue
		}
		assets := make([]model.Asset, 0, len(rel.Assets.Links))
		for _, l := range rel.Assets.Links {
			// url is the api/v4 endpoint that streams the bytes and honors a
			// credential, kept on APIURL for the authenticated download path;
			// direct_asset_url is the public browser form.
			assets = append(assets, model.Asset{
				Name:   l.Name,
				URL:    cmp.Or(l.DirectAssetURL, l.URL),
				APIURL: l.URL,
			})
		}
		candidates = append(
			candidates,
			candidate(rel.TagName, rel.Commit.ID, rel.ReleasedAt.Time, assets),
		)
	}
	return candidates, nil
}

// listAll fetches the first page of pathFor(page), or every page when ctx
// requests a deep lookup. It learns whether more pages remain from GitLab's
// X-Next-Page header rather than guessing from the item count, so a full final
// page is not mistaken for a truncated one. The second return reports a
// truncated shallow lookup - a first page with more behind it - so a
// constrained marker that finds no candidate can be hinted toward --deep. A
// non-nil stop that reports true for a batch ends the walk there without
// truncation: nothing selectable remains behind it, so no lookup is deeper.
func listAll[T any](
	ctx context.Context,
	rest forge.RESTClient,
	what, host, token string,
	pathFor func(page int) string,
	stop func(batch []T) bool,
) ([]T, bool, error) {
	var all []T
	for page := 1; ; page++ {
		var batch []T
		header, err := rest.DoWithContext(
			ctx,
			apiURL(host, pathFor(page)),
			forge.Bearer(token),
			&batch,
		)
		if err != nil {
			return nil, false, fmt.Errorf("gitlab: list %s: %w", what, err)
		}
		all = append(all, batch...)
		if stop != nil && stop(batch) {
			return all, false, nil
		}
		hasNext := header.Get("X-Next-Page") != ""
		if !hasNext || !provider.Deep(ctx) {
			return all, !provider.Deep(ctx) && hasNext, nil
		}
	}
}

// versionFloor parses the version floor hint, nil when absent or unparsable.
func versionFloor(ctx context.Context) *version.Version {
	floor := provider.VersionFloor(ctx)
	if floor == "" {
		return nil
	}
	v, err := version.Parse(floor)
	if err != nil {
		return nil
	}
	return v
}

// belowFloor reports whether the version-ordered batch reaches below the floor:
// any tag parsing strictly under it means every later page is lower still.
func belowFloor(batch []tag, floor *version.Version) bool {
	if floor == nil {
		return false
	}
	for _, t := range batch {
		if v, err := version.Parse(t.Name); err == nil && v.LessThan(floor) {
			return true
		}
	}
	return false
}

// candidate builds a model.Candidate, parsing the raw tag for comparison and
// carrying the commit SHA and date the API supplied for free. A tag that is not
// semver-shaped yields a nil Semver and is skipped by selection.
func candidate(raw, commit string, published time.Time, assets []model.Asset) model.Candidate {
	c := model.NewCandidate(raw)
	c.Commit = commit
	c.PublishedAt = published
	c.Assets = assets
	return c
}
