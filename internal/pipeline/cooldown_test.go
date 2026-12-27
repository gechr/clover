package pipeline_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gechr/clover/internal/model"
	"github.com/gechr/clover/internal/pipeline"
	"github.com/gechr/clover/internal/provider"
	"github.com/stretchr/testify/require"
)

// countingProvider records how many times Discover is called, so a test can
// prove the cooldown short-circuit skipped the fetch. It embeds fakeProvider
// and so is not a Dater.
type countingProvider struct {
	fakeProvider

	calls *int
}

func (p countingProvider) Discover(
	ctx context.Context,
	r provider.Resource,
) ([]model.Candidate, error) {
	*p.calls++
	return p.fakeProvider.Discover(ctx, r)
}

// datedProvider is a countingProvider that declares the Dater capability, so
// the cooldown short-circuit lets it through to Discover.
type datedProvider struct{ countingProvider }

func (datedProvider) Dated() {}

// A cooldown on a source that carries no publication dates can never be
// honored. An undated provider (no Dater) is skipped before Discover, saving
// the fetch, while a Dater still fetches and falls to the post-discovery date
// check - both skip with the same reason.
func TestRunCooldownShortCircuitsUndatedProvider(t *testing.T) {
	now := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)
	const reason = "cooldown not supported - source does not provide publication dates"

	t.Run("undated provider skips before discovery", func(t *testing.T) {
		var calls int
		provider.Register(countingProvider{
			name:       "undated",
			candidates: []model.Candidate{candidate(t, "1.3.0")},
			calls:      &calls,
		})

		dir := write(t, map[string]string{
			"app.txt": "# clover: provider=undated repository=x/y cooldown=7d\nversion: 1.2.0\n",
		})
		files, err := pipeline.Run(context.Background(), []string{dir}, pipeline.WithNow(now))
		require.NoError(t, err)

		r := files[0].Results[0]
		require.True(t, r.Skipped)
		require.Equal(t, reason, r.Reason)
		require.Zero(t, calls, "the fetch is skipped when the source can never date candidates")
	})

	t.Run("dater fetches then skips on undated candidates", func(t *testing.T) {
		var calls int
		provider.Register(datedProvider{countingProvider{
			name:       "dated",
			candidates: []model.Candidate{candidate(t, "1.3.0")},
			calls:      &calls,
		}})

		dir := write(t, map[string]string{
			"app.txt": "# clover: provider=dated repository=x/y cooldown=7d\nversion: 1.2.0\n",
		})
		files, err := pipeline.Run(context.Background(), []string{dir}, pipeline.WithNow(now))
		require.NoError(t, err)

		r := files[0].Results[0]
		require.True(t, r.Skipped)
		require.Equal(t, reason, r.Reason)
		require.Equal(t, 1, calls, "a Dater still fetches and falls to the post-discovery check")
	})
}

// An explicit --to pin bypasses the cooldown, so neither undated-source skip
// applies: a non-Dater is fetched and a Dater's undated listing is used, both
// resolving the pinned version.
func TestRunToBypassesCooldownSkip(t *testing.T) {
	now := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name string
		prov provider.Provider
	}{
		{
			name: "undated provider",
			prov: countingProvider{
				name:       "pinundated",
				candidates: []model.Candidate{candidate(t, "1.3.0")},
				calls:      new(int),
			},
		},
		{
			name: "dater with undated candidates",
			prov: datedProvider{countingProvider{
				name:       "pindated",
				candidates: []model.Candidate{candidate(t, "1.3.0")},
				calls:      new(int),
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider.Register(tt.prov)

			dir := write(t, map[string]string{
				"app.txt": "# clover: provider=" + tt.prov.Name() +
					" repository=x/y cooldown=7d\nversion: 1.2.0\n",
			})
			files, err := pipeline.Run(
				context.Background(),
				[]string{dir},
				pipeline.WithNow(now),
				pipeline.WithTo("1.3.0"),
			)
			require.NoError(t, err)

			r := files[0].Results[0]
			require.False(t, r.Skipped)
			require.NoError(t, r.Err)
			require.Equal(t, "1.3.0", r.Resolved)
		})
	}
}

// A line already on a version younger than its cooldown is up to date, not an
// error, and its followers still resolve.
func TestRunCooldownKeepsFreshCurrent(t *testing.T) {
	now := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)
	sum := strings.Repeat("e", 64)

	older, current := candidate(t, "1.2.0"), candidate(t, "1.3.0")
	older.PublishedAt = now.AddDate(0, 0, -30)
	current.PublishedAt = now.AddDate(0, 0, -2)
	current.Assets = []model.Asset{{Name: "app-1.3.0.tgz", Digest: "sha256:" + sum}}
	provider.Register(datedProvider{countingProvider{
		name:       "freshcurrent",
		candidates: []model.Candidate{current, older},
		calls:      new(int),
	}})

	for name, pinned := range map[string]string{
		"pinned checksum is held":      strings.Repeat("a", 64),
		"placeholder checksum is set":  strings.Repeat("0", 64),
		"matching checksum is current": sum,
	} {
		t.Run(name, func(t *testing.T) {
			dir := write(t, map[string]string{
				"app.sh": "# clover: provider=freshcurrent repository=x/y id=app" +
					" constraint=minor cooldown=7d\nVERSION=1.3.0\n" +
					"# clover: from=app value=sha256 pattern=app-<version>.tgz\n" +
					"SHA256=" + pinned + "\n",
			})
			files, err := pipeline.Run(context.Background(), []string{dir}, pipeline.WithNow(now))
			require.NoError(t, err)

			results := files[0].Results
			require.Len(t, results, 2)
			require.NoError(t, results[0].Err)
			require.False(t, results[0].Changed)
			require.Equal(t, "VERSION=1.3.0", results[0].NewLine)

			want := pinned
			if strings.Trim(pinned, "0") == "" {
				want = sum
			}
			require.NoError(t, results[1].Err)
			require.False(t, results[1].Skipped)
			require.Equal(t, "SHA256="+want, results[1].NewLine)
		})
	}
}
