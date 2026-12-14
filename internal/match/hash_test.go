package match_test

import (
	"strings"
	"testing"

	"github.com/gechr/clover/internal/match"
	"github.com/gechr/clover/internal/model"
	"github.com/stretchr/testify/require"
)

func TestHashRender(t *testing.T) {
	t.Parallel()

	old64 := strings.Repeat("a", 64)
	new64 := strings.Repeat("b", 64)
	old40 := strings.Repeat("c", 40)
	new40 := strings.Repeat("d", 40)

	tests := []struct {
		name     string
		line     string
		resolved string
		want     string
	}{
		{
			name:     "sha256 assignment",
			line:     "TOOL_SHA256=" + old64,
			resolved: new64,
			want:     "TOOL_SHA256=" + new64,
		},
		{
			name:     "commit pin in quotes",
			line:     `  rev = "` + old40 + `"`,
			resolved: new40,
			want:     `  rev = "` + new40 + `"`,
		},
		{
			name:     "SRI hash keeps its spelling",
			line:     `  hash = "` + emptySRI + `";`,
			resolved: abcHex,
			want:     `  hash = "` + abcSRI + `";`,
		},
		{
			name:     "SRI integrity attribute",
			line:     `<script src="app.js" integrity="` + emptySRI + `"></script>`,
			resolved: abcHex,
			want:     `<script src="app.js" integrity="` + abcSRI + `"></script>`,
		},
		{
			name:     "SRI hash from a prefixed digest",
			line:     "integrity: " + emptySRI,
			resolved: "sha256:" + abcHex,
			want:     "integrity: " + abcSRI,
		},
		{
			// Without masking, the 40-char hex run inside the base64 would read
			// as a second hash (a commit) and make the line ambiguous.
			name:     "hex-looking run inside an SRI hash",
			line:     "hash: sha256-" + strings.Repeat("a", 40) + "zzz=",
			resolved: abcHex,
			want:     "hash: " + abcSRI,
		},
		{
			name:     "upper-case sha256 keeps its case",
			line:     "SHA256=" + strings.ToUpper(emptyHex),
			resolved: abcHex,
			want:     "SHA256=" + strings.ToUpper(abcHex),
		},
		{
			name:     "upper-case commit keeps its case",
			line:     "rev: " + strings.Repeat("C", 40),
			resolved: new40,
			want:     "rev: " + strings.ToUpper(new40),
		},
		{
			name:     "mixed-case hex takes the resolved spelling",
			line:     "SUM=" + strings.ToUpper(emptyHex[:32]) + emptyHex[32:],
			resolved: abcHex,
			want:     "SUM=" + abcHex,
		},
		{
			name:     "all-digit hex takes the resolved spelling",
			line:     "SUM=" + strings.Repeat("1", 64),
			resolved: abcHex,
			want:     "SUM=" + abcHex,
		},
	}

	rw := match.NewHash()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			located, err := rw.Locate(tt.line)
			require.NoError(t, err)
			out, changed, err := located.Render(tt.line, model.Candidate{Version: tt.resolved})
			require.NoError(t, err)
			require.True(t, changed)
			require.Equal(t, tt.want, out)
		})
	}
}

// The sha256 of "" and of "abc", as hex and as an SRI hash.
const (
	emptyHex = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	emptySRI = "sha256-47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU="
	abcHex   = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	abcSRI   = "sha256-ungWv48Bz+pBQUDeXa4iI7ADYaOWF3qctBD/YfIAFa0="
)

func TestHashSRIRenderedAndCurrent(t *testing.T) {
	t.Parallel()

	located, err := match.NewHash().Locate(`hash = "` + emptySRI + `"`)
	require.NoError(t, err)
	require.Equal(t, emptySRI, located.Current())

	renderer, ok := located.(match.Renderer)
	require.True(t, ok)
	require.Equal(t, abcSRI, renderer.Rendered(model.Candidate{Version: abcHex}))
}

func TestHashSRIRejectsCommit(t *testing.T) {
	t.Parallel()

	line := "hash: " + emptySRI
	located, err := match.NewHash().Locate(line)
	require.NoError(t, err)
	_, _, err = located.Render(line, model.Candidate{Version: strings.Repeat("d", 40)})
	require.EqualError(
		t,
		err,
		"the target line holds an SRI hash, which only a sha256 value can fill",
	)
}

func TestSRIHex(t *testing.T) {
	t.Parallel()

	sum, ok := match.SRIHex(emptySRI)
	require.True(t, ok)
	require.Equal(t, emptyHex, sum)

	for _, s := range []string{"", emptyHex, "sha256:" + emptyHex, "sha256-short=", "sha512-" + emptySRI[7:]} {
		_, ok := match.SRIHex(s)
		require.False(t, ok, s)
	}
}

func TestHashLocateErrors(t *testing.T) {
	t.Parallel()

	rw := match.NewHash()

	_, err := rw.Locate("VERSION=1.2.3")
	require.EqualError(t, err, "no commit or sha256 hash on the target line")

	twoHashes := "a=" + strings.Repeat("a", 64) + " b=" + strings.Repeat("b", 64)
	_, err = rw.Locate(twoHashes)
	require.EqualError(t, err, "multiple hashes on the line, so the target is ambiguous")

	_, err = rw.Locate("hash=" + emptySRI + " sum=" + abcHex)
	require.EqualError(t, err, "multiple hashes on the line, so the target is ambiguous")

	// An SRI-shaped run glued into a longer token is not a hash, and no
	// hex-looking fragment of it is read as one either.
	for _, line := range []string{
		"x" + emptySRI,
		emptySRI + "A",
		emptySRI + "_",
		emptySRI + "-",
		"_" + emptySRI,
		"xsha256-" + strings.Repeat("a", 40) + "zzA=",
		"sha256-" + strings.Repeat("a", 64),
	} {
		_, err = rw.Locate(line)
		require.EqualError(t, err, "no commit or sha256 hash on the target line", line)
	}
}

// An SRI-shaped key ends at its '=': the value it assigns is still a hash, and
// a second hash beyond it is still seen, so the line is ambiguous rather than
// silently resolved to whichever value the scan did not swallow.
func TestHashLocateSRIShapedKey(t *testing.T) {
	t.Parallel()

	rw := match.NewHash()
	sum, other := strings.Repeat("a", 64), strings.Repeat("b", 64)

	for _, tt := range []struct{ line, want string }{
		{"sha256-linux=" + sum, sum},
		{"sha256-linux=" + emptySRI, emptySRI},
	} {
		located, err := rw.Locate(tt.line)
		require.NoError(t, err, tt.line)
		require.Equal(t, tt.want, located.Current(), tt.line)
	}

	for _, line := range []string{
		"sha256-linux=" + sum + " sha256_other=" + other,
		"sha256-linux=" + emptySRI + " sha256_other=" + other,
	} {
		_, err := rw.Locate(line)
		require.EqualError(t, err, "multiple hashes on the line, so the target is ambiguous", line)
	}
}

// An SRI hash for an algorithm Clover cannot compute is refused, alone or
// beside a sha256 one, in either order and any case - updating only the sha256
// would leave the hash a browser actually checks stale.
func TestHashLocateRefusesOtherSRIAlgorithms(t *testing.T) {
	t.Parallel()

	sha384 := "sha384-" + strings.Repeat("Z", 64)
	sha512 := "sha512-" + strings.Repeat("A", 86) + "=="

	tests := []struct {
		line string
		want string
	}{
		{`integrity="` + emptySRI + " " + sha384 + `"`, "sha384"},
		{`integrity="` + sha512 + " " + emptySRI + `"`, "sha512"},
		{`integrity="` + emptySRI + " SHA384-" + strings.Repeat("Z", 64) + `"`, "sha384"},
		{"sha384-" + strings.Repeat("A", 64), "sha384"},
	}

	for _, tt := range tests {
		_, err := match.NewHash().Locate(tt.line)
		require.EqualError(
			t,
			err,
			"the line holds a "+tt.want+" SRI hash, which Clover cannot compute",
			tt.line,
		)
	}
}

func TestHashUpperHexRendered(t *testing.T) {
	t.Parallel()

	located, err := match.NewHash().Locate("SUM=" + strings.ToUpper(emptyHex))
	require.NoError(t, err)

	renderer, ok := located.(match.Renderer)
	require.True(t, ok)
	require.Equal(t, strings.ToUpper(abcHex), renderer.Rendered(model.Candidate{Version: abcHex}))
}

func TestHashSRIKeepsAlgorithmCase(t *testing.T) {
	t.Parallel()

	line := "hash: SHA256-" + emptySRI[len("sha256-"):]
	located, err := match.NewHash().Locate(line)
	require.NoError(t, err)
	out, changed, err := located.Render(line, model.Candidate{Version: abcHex})
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, "hash: SHA256-"+abcSRI[len("sha256-"):], out)
}

// A commit follower cannot fill an SRI hash, so its rewriter refuses the line
// at Locate (failing validation) while still taking a hex commit.
func TestCommitHashRefusesSRI(t *testing.T) {
	t.Parallel()

	rw := match.For(match.Context{Line: "hash: " + emptySRI, Provider: "follow", Value: "commit"})
	_, err := rw.Locate("hash: " + emptySRI)
	require.EqualError(t, err, "the target line holds an SRI hash, which a commit cannot fill")

	located, err := rw.Locate("rev: " + strings.Repeat("c", 40))
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("c", 40), located.Current())
}

func TestForRoutesFollowerHashes(t *testing.T) {
	t.Parallel()

	for _, value := range []string{"commit", "sha256"} {
		rw := match.For(
			match.Context{Line: "X=" + strings.Repeat("a", 64), Provider: "follow", Value: value},
		)
		require.IsType(t, match.Hash{}, rw, value)
	}
}

// A follower must reach the hash rewriter wherever its target line sits. The
// dispatch table is ordered, so a route whose guards a follower's context
// happens to satisfy would shadow it - and a follower's target line is a bare
// hex token, which is exactly what a secure-pin route matches. Pinning the
// combination (follower context, a path some route guards, a line some route
// matches) is what a per-route test cannot see.
func TestFollowerDispatchIsNotShadowed(t *testing.T) {
	t.Parallel()

	const sha = "552baf822992936134cbd31a38f69c8cfe7c0f05"

	tests := []struct {
		name  string
		path  string
		line  string
		value string
	}{
		{
			// The frozen pre-commit route matches a bare hex rev in this very
			// file.
			name:  "commit follower on a pre-commit rev line",
			path:  ".pre-commit-config.yaml",
			line:  "  rev: " + sha,
			value: "commit",
		},
		{
			name:  "sha256 follower on a pre-commit line",
			path:  ".pre-commit-config.yaml",
			line:  "  rev: " + strings.Repeat("a", 64),
			value: "sha256",
		},
		{
			// A workflow line a uses: route would otherwise claim.
			name:  "commit follower on a workflow uses: line",
			path:  ".github/workflows/ci.yml",
			line:  "      uses: owner/repo@" + sha,
			value: "commit",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rw := match.For(match.Context{
				Path:     tt.path,
				Line:     tt.line,
				Provider: "follow",
				Value:    tt.value,
			})
			require.IsType(t, match.Hash{}, rw)
		})
	}
}
