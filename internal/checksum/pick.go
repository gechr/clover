package checksum

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	cversion "github.com/gechr/clive/version"
	"github.com/gechr/clover/internal/pattern"
	"github.com/gechr/clover/internal/version"
	"github.com/gechr/x/set"
	xslices "github.com/gechr/x/slices"
)

// versionTokens are the tokens a pattern reads from the resolved version. The
// others (<commit>, <hex>, <sha256>) are unrelated to it and match any text.
var versionTokens = set.New(
	pattern.TokenVersion,
	pattern.TokenMajor,
	pattern.TokenMinor,
	pattern.TokenPatch,
	pattern.TokenMajorMinor,
	pattern.TokenMajorMinorPatch,
)

// pick returns the single item whose name matches the pattern raw, reading its
// version tokens as resolved, the version the checksum is for. No match and
// several matches are both errors: a checksum is never taken from a file that
// does not carry the version, unless the pattern says * in its place.
func pick[T any](items []T, name func(T) string, raw, resolved string) (T, error) {
	var zero T
	values := spellings(resolved)
	p, err := pattern.CompileResolved(raw, values)
	if err != nil {
		return zero, fmt.Errorf("checksum: invalid pattern %q: %w", raw, err)
	}
	// An unbound token would match any text, and so another version's file
	for _, t := range p.Tokens() {
		if versionTokens.Contains(t) && len(values[t]) == 0 {
			return zero, fmt.Errorf(
				"checksum: pattern %q uses %s, which version %q does not have",
				raw,
				t.Placeholder(),
				resolved,
			)
		}
	}
	matched := xslices.Filter(items, func(item T) bool { return p.Matches(name(item)) })
	switch len(matched) {
	case 0:
		if slices.ContainsFunc(p.Tokens(), versionTokens.Contains) {
			return zero, fmt.Errorf(
				"checksum: no asset matched pattern %q at version %q - use * where filenames spell it differently",
				raw,
				resolved,
			)
		}
		return zero, fmt.Errorf("checksum: no asset matched pattern %q", raw)
	case 1:
		return matched[0], nil
	default:
		return zero, fmt.Errorf("checksum: pattern %q matched %d assets", raw, len(matched))
	}
}

// spellings maps the version tokens to the texts they stand for at resolved.
// <version> matches with or without a leading v, since a tag and its filenames
// often disagree on it. A version that does not parse sets <version> alone.
func spellings(resolved string) pattern.Spellings {
	bare := cversion.RemovePrefix(resolved)
	if bare == "" {
		return nil
	}
	//nolint:exhaustive // only the tokens a version determines; the rest match any text.
	values := pattern.Spellings{pattern.TokenVersion: {bare, cversion.AddPrefix(bare)}}
	v, err := version.Parse(bare)
	if err != nil {
		return values
	}
	seg := xslices.Map(v.Segments(), strconv.Itoa) // go-version pads to three
	values[pattern.TokenMajor] = seg[:1]
	values[pattern.TokenMinor] = seg[1:2]
	values[pattern.TokenPatch] = seg[2:3]
	values[pattern.TokenMajorMinor] = []string{strings.Join(seg[:2], ".")}
	values[pattern.TokenMajorMinorPatch] = []string{strings.Join(seg[:3], ".")}
	return values
}
