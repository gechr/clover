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

// TestRunCarriesBuildMetadata confirms a producer and its followers agree on
// build metadata: the version lines keep it, a bare follower stays bare, and the
// checksum is for the file that carries it.
func TestRunCarriesBuildMetadata(t *testing.T) {
	sum := strings.Repeat("e", 64)
	cand := candidate(t, "1.3.0+ent.hsm")
	cand.Assets = []model.Asset{
		{Name: "app_1.3.0+ent.hsm_linux.zip", Digest: "sha256:" + sum},
		{Name: "app_1.3.0_linux.zip", Digest: "sha256:" + strings.Repeat("f", 64)},
	}
	provider.Register(fakeProvider{name: "buildmeta", candidates: []model.Candidate{cand}})

	dir := write(t, map[string]string{
		"app.txt": "# clover: provider=buildmeta repository=x/y id=app\n" +
			"version: 1.2.0+ent.hsm\n" +
			"# clover: from=app\n" +
			"copy: v1.2.0+ent.hsm\n" +
			"# clover: from=app\n" +
			"bare: 1.2.0\n" +
			"# clover: from=app value=sha256 pattern=app_<version>_linux.zip\n" +
			"sum: " + strings.Repeat("0", 64) + "\n",
	})

	files, err := pipeline.Run(context.Background(), []string{dir})
	require.NoError(t, err)
	results := files[0].Results
	require.Len(t, results, 4)
	for i, want := range []string{
		"version: 1.3.0+ent.hsm", "copy: v1.3.0+ent.hsm", "bare: 1.3.0", "sum: " + sum,
	} {
		require.NoError(t, results[i].Err)
		require.Equal(t, want, results[i].NewLine)
	}
}

// TestRunToExplicitBuild confirms --to picks the build it names, and changes
// nothing when that build was never published.
func TestRunToExplicitBuild(t *testing.T) {
	provider.Register(fakeProvider{name: "buildpin", candidates: []model.Candidate{
		candidate(t, "1.2.3+r10"), candidate(t, "1.2.3+r2"),
	}})
	dir := write(t, map[string]string{
		"app.txt": "# clover: provider=buildpin repository=x/y\nversion: 1.2.0+r1\n",
	})

	files, err := pipeline.Run(context.Background(), []string{dir}, pipeline.WithTo("1.2.3+r2"))
	require.NoError(t, err)
	require.NoError(t, files[0].Results[0].Err)
	require.Equal(t, "version: 1.2.3+r2", files[0].Results[0].NewLine)

	files, err = pipeline.Run(context.Background(), []string{dir}, pipeline.WithTo("1.2.3+r9"))
	require.NoError(t, err)
	require.Error(t, files[0].Results[0].Err)
	require.False(t, files[0].Results[0].Changed)
}
