package pipeline_test

import (
	"context"
	"strings"
	"testing"

	"github.com/gechr/clover/internal/model"
	"github.com/gechr/clover/internal/pipeline"
	"github.com/gechr/clover/internal/provider"
	"github.com/stretchr/testify/require"
)

// TestFollowerRejectsSelectionKeys confirms lint and run both refuse a
// version-selection key on a follower, which would otherwise be silently inert,
// and that the refused line does not change.
func TestFollowerRejectsSelectionKeys(t *testing.T) {
	provider.Register(fakeProvider{
		name:       "followkeys",
		candidates: []model.Candidate{candidate(t, "1.3.0")},
	})

	for key, value := range map[string]string{
		"asset":      "*linux*",
		"behind":     "1",
		"constraint": "minor",
		"cooldown":   "7d",
		"downgrade":  "true",
		"exclude":    "*-rc*",
		"include":    "1.*",
		"prerelease": "true",
		"tag-prefix": "app/",
	} {
		t.Run(key, func(t *testing.T) {
			dir := write(t, map[string]string{
				"app.txt": "# clover: provider=followkeys repository=x/y id=app\nlead: 1.2.0\n" +
					"# clover: from=app " + key + "=" + value + "\ntail: 1.2.0\n",
			})
			want := `"` + key + `" cannot be used with "from" - ` +
				`it selects a version, so set it on the producer`

			files, err := pipeline.Validate(context.Background(), []string{dir})
			require.NoError(t, err)
			require.Len(t, files[0].Results, 2)
			require.NoError(t, files[0].Results[0].Err)
			require.EqualError(t, files[0].Results[1].Err, want)

			files, err = pipeline.Run(context.Background(), []string{dir})
			require.NoError(t, err)
			require.NoError(t, files[0].Results[0].Err)
			require.EqualError(t, files[0].Results[1].Err, want)
			require.False(t, files[0].Results[1].Changed)
		})
	}
}

// TestValidateMissingProviderOutranksSelectionKey confirms a marker with
// neither provider nor from is told what it is missing, not that its selection
// key belongs elsewhere.
func TestValidateMissingProviderOutranksSelectionKey(t *testing.T) {
	dir := write(t, map[string]string{
		"app.txt": "# clover: repository=x/y include=1.*\nversion: 1.2.0\n",
		"b.txt":   "# clover: include=1.*\nversion: 1.2.0\n",
	})

	files, err := pipeline.Validate(context.Background(), []string{dir})
	require.NoError(t, err)
	require.Len(t, files, 2)
	require.EqualError(t, files[0].Results[0].Err, `unknown key "repository"`)
	require.EqualError(t, files[1].Results[0].Err,
		`a follower needs "from" naming the producer to follow`)
}

// TestRunSha256FollowerMatchesResolvedVersion confirms the version the producer
// resolved reaches asset selection, after its tag-prefix is stripped, so a
// <version> pattern picks one of several similarly named assets.
func TestRunSha256FollowerMatchesResolvedVersion(t *testing.T) {
	sum := strings.Repeat("e", 64)
	other := strings.Repeat("f", 64)
	cand := model.NewCandidate("app/v1.3.0")
	cand.Assets = []model.Asset{
		{Name: "app_1.3.0_linux.tar.gz", Digest: "sha256:" + sum},
		{Name: "app_extra_1.3.0_linux.tar.gz", Digest: "sha256:" + other},
	}
	provider.Register(fakeProvider{name: "versionpick", candidates: []model.Candidate{cand}})

	dir := write(t, map[string]string{
		"app.txt": "# clover: provider=versionpick repository=x/y id=app tag-prefix=app/\n" +
			"version: 1.2.0\n" +
			"# clover: from=app value=sha256 pattern=app_<version>_linux.tar.gz\n" +
			"sum: " + strings.Repeat("0", 64) + "\n",
	})

	files, err := pipeline.Run(context.Background(), []string{dir})
	require.NoError(t, err)
	require.Len(t, files[0].Results, 2)
	require.NoError(t, files[0].Results[1].Err)
	require.Equal(t, "sum: "+sum, files[0].Results[1].NewLine)
}
