package checksum_test

import (
	"strings"
	"testing"

	"github.com/gechr/clover/internal/checksum"
	"github.com/gechr/clover/internal/model"
	"github.com/stretchr/testify/require"
)

// variants are the filenames of a release that publishes one tool in three
// flavors, so a <version> matching any text matches all three.
func variants(version string) []string {
	return []string{
		"tool_" + version + "_linux-amd64.tar.gz",
		"tool_extra_" + version + "_linux-amd64.tar.gz",
		"tool_full_" + version + "_linux-amd64.tar.gz",
	}
}

// TestPickResolvesVersion covers how a pattern's version tokens select a file.
// Each case runs over the release assets and over a checksums file, whose
// selection must agree. The wanted file comes first and alone carries sumA.
func TestPickResolvesVersion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		version string
		pattern string
		files   []string
		wantErr string
	}{
		{
			name:    "only the exact version, not a longer variant name",
			version: "1.2.3",
			pattern: "tool_<version>_linux-amd64.tar.gz",
			files:   variants("1.2.3"),
		},
		{
			name:    "bare version, v-prefixed filename",
			version: "1.2.3",
			pattern: "tool_<version>_linux-amd64.tar.gz",
			files:   variants("v1.2.3"),
		},
		{
			name:    "v-prefixed version, bare filename",
			version: "v1.2.3",
			pattern: "tool_<version>_linux-amd64.tar.gz",
			files:   variants("1.2.3"),
		},
		{
			name:    "build metadata is literal",
			version: "1.2.3+ent.hsm.fips1403",
			pattern: "tool_<version>_linux-amd64.tar.gz",
			files:   variants("1.2.3+ent.hsm.fips1403"),
		},
		{
			name:    "glob metacharacters in the version are literal",
			version: "1.[2]*{3,4}",
			pattern: "tool_<version>.tar.gz",
			files:   []string{"tool_1.[2]*{3,4}.tar.gz", "tool_1.2.3.tar.gz", "tool_1.23.tar.gz"},
		},
		{
			name:    "component tokens",
			version: "1.2.3",
			pattern: "tool_<major.minor>_<major.minor.patch>.tar.gz",
			files:   []string{"tool_1.2_1.2.3.tar.gz", "tool_1.2_extra_1.2.3.tar.gz"},
		},
		{
			name:    "single component tokens",
			version: "1.2.3",
			pattern: "tool_<major>_<minor>_<patch>.tar.gz",
			files:   []string{"tool_1_2_3.tar.gz", "tool_extra_1_2_3.tar.gz"},
		},
		{
			name:    "a wildcard accepts a version spelled differently",
			version: "1.2.3+ent",
			pattern: "tool_*_linux-amd64.tar.gz",
			files: []string{
				"tool_1.2.3.ent_linux-amd64.tar.gz",
				"tool_1.2.3.ent_linux-arm64.tar.gz",
			},
		},
		{
			name:    "a version that is not semver is literal",
			version: "main",
			pattern: "tool_<version>_linux-amd64.tar.gz",
			files:   variants("main"),
		},
		{
			name:    "a lone file for another version is an error",
			version: "1.2.3",
			pattern: "tool_<version>_linux-amd64.tar.gz",
			files:   []string{"tool_1.2.2_linux-amd64.tar.gz"},
			wantErr: `checksum: no asset matched pattern "tool_<version>_linux-amd64.tar.gz" at version "1.2.3" - use * where filenames spell it differently`,
		},
		{
			name:    "a lone variant is an error",
			version: "1.2.3",
			pattern: "tool_<version>_linux-amd64.tar.gz",
			files:   []string{"tool_extra_1.2.3_linux-amd64.tar.gz"},
			wantErr: `checksum: no asset matched pattern "tool_<version>_linux-amd64.tar.gz" at version "1.2.3" - use * where filenames spell it differently`,
		},
		{
			name:    "several files carrying the version are an error",
			version: "1.2.3",
			pattern: "*_<version>_linux-amd64.tar.gz",
			files:   variants("1.2.3"),
			wantErr: `checksum: pattern "*_<version>_linux-amd64.tar.gz" matched 3 assets`,
		},
		{
			name:    "an empty version is an error",
			version: "",
			pattern: "tool_<version>.tar.gz",
			files:   []string{"tool_1.2.3.tar.gz"},
			wantErr: `checksum: pattern "tool_<version>.tar.gz" uses <version>, which version "" does not have`,
		},
		{
			name:    "a bare v is an empty version",
			version: "v",
			pattern: "tool_<version>.tar.gz",
			files:   []string{"tool_1.2.3.tar.gz"},
			wantErr: `checksum: pattern "tool_<version>.tar.gz" uses <version>, which version "v" does not have`,
		},
		{
			name:    "a component of a version that is not semver is an error",
			version: "nightly",
			pattern: "tool_<major.minor>.tar.gz",
			files:   []string{"tool_1.2.tar.gz"},
			wantErr: `checksum: pattern "tool_<major.minor>.tar.gz" uses <major.minor>, which version "nightly" does not have`,
		},
		{
			name:    "a token unrelated to the version matches any text",
			version: "1.2.3",
			pattern: "tool_<version>_<hex>.tar.gz",
			files:   []string{"tool_1.2.3_abc123.tar.gz", "tool_1.2.4_abc123.tar.gz"},
		},
		{
			name:    "a regex without a match gets no version hint",
			version: "1.2.3",
			pattern: `/^tool_(?P<version>9)$/`,
			files:   variants("1.2.3"),
			wantErr: "checksum: no asset matched pattern \"/^tool_(?P<version>9)$/\"",
		},
		{
			name:    "a regex and an empty version",
			version: "",
			pattern: `/^tool_1\.2\.3(?P<version>)\.tar\.gz$/`,
			files:   []string{"tool_1.2.3.tar.gz", "tool_1.2.4.tar.gz"},
		},
		{
			name:    "no match at all is an error",
			version: "1.2.3",
			pattern: "tool_<version>_windows.zip",
			files:   variants("1.2.3"),
			wantErr: `checksum: no asset matched pattern "tool_<version>_windows.zip" at version "1.2.3" - use * where filenames spell it differently`,
		},
		{
			name:    "no match for a pattern without a version is an error",
			version: "1.2.3",
			pattern: "tool_windows.zip",
			files:   variants("1.2.3"),
			wantErr: `checksum: no asset matched pattern "tool_windows.zip"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var (
				assets []model.Asset
				sums   strings.Builder
			)
			for i, file := range tt.files {
				sum := sumB
				if i == 0 {
					sum = sumA
				}
				assets = append(assets, model.Asset{Name: file, Digest: "sha256:" + sum})
				sums.WriteString(sum + "  " + file + "\n")
			}

			check := func(got string, err error) {
				t.Helper()
				if tt.wantErr != "" {
					require.EqualError(t, err, tt.wantErr)
					return
				}
				require.NoError(t, err)
				require.Equal(t, sumA, got)
			}
			check(checksum.Resolve(t.Context(), failClient(t), checksum.Request{
				Source: "digest", Assets: assets, Pattern: tt.pattern, Version: tt.version,
			}))
			check(checksum.Resolve(t.Context(), serveBody(sums.String()), checksum.Request{
				Source: "checksums", URL: "http://x/sums.txt",
				Pattern: tt.pattern, Version: tt.version,
			}))
			check(checksum.Fetch(t.Context(), serveBody(sums.String()),
				"http://x/sums.txt", tt.version, tt.pattern))
		})
	}
}
