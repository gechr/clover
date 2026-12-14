package match

import (
	"errors"
	"fmt"
	"strings"

	"github.com/gechr/clover/internal/model"
	xstrings "github.com/gechr/x/strings"
)

// commitLen and sha256Len are the hex lengths of a git commit and a sha256
// sum - the two hash kinds a follower projects onto its line.
const (
	commitLen = 40
	sha256Len = 64
)

// Hash rewrites a follower's commit or sha256 line by swapping the existing
// hash for the resolved one. It locates by shape (a 40- or 64-char hex run, or
// a sha256 SRI hash), so it needs no anchor. The resolved value is spliced in
// the spelling the line already uses: re-encoded over SRI, upper-cased over
// upper-case hex, and verbatim otherwise.
type Hash struct {
	commit bool // a commit follower, which an SRI hash cannot hold
}

// NewHash returns the hash rewriter for a sha256 follower (stateless value,
// like Smart).
func NewHash() Hash { return Hash{} }

// NewCommitHash returns the hash rewriter for a commit follower. It refuses an
// SRI line at Locate, so the mismatch fails validation rather than reaching a
// hold that would compare a commit against an SRI hash.
func NewCommitHash() Hash { return Hash{commit: true} }

// Locate finds the single hash on the line - a commit- or sha256-length hex
// run, or a sha256 SRI hash - erroring when there is none or more than one (the
// ambiguity it fails loud on).
//
// An SRI hash for another algorithm is an error rather than something to step
// around: Clover cannot compute it, and beside a sha256 one (an integrity
// attribute listing both) it is the hash a browser checks, so updating only
// the sha256 would leave the effective pin stale.
func (h Hash) Locate(line string) (Location, error) {
	// Blank out every SRI-shaped run, well-formed or not, so no hex-looking
	// fragment of one is read as a hash of its own.
	masked := []byte(line)
	var sri []Span
	for _, token := range sriTokens(line) {
		copy(
			masked[token.span.Start:token.span.End],
			strings.Repeat(" ", token.span.End-token.span.Start),
		)
		switch token.algo {
		case "":
		case sriSha256:
			sri = append(sri, token.span)
		default:
			return nil, fmt.Errorf(
				"the line holds a %s SRI hash, which Clover cannot compute",
				token.algo,
			)
		}
	}
	if h.commit && len(sri) > 0 {
		return nil, errors.New("the target line holds an SRI hash, which a commit cannot fill")
	}

	spans := hexSpans(string(masked))
	switch len(spans) + len(sri) {
	case 0:
		return nil, errors.New("no commit or sha256 hash on the target line")
	case 1:
		if len(sri) == 1 {
			return hashLocated{raw: line[sri[0].Start:sri[0].End], span: sri[0], sri: true}, nil
		}
		return hashLocated{raw: line[spans[0].Start:spans[0].End], span: spans[0]}, nil
	default:
		return nil, errors.New("multiple hashes on the line, so the target is ambiguous")
	}
}

// hexSpans finds every commit- or sha256-length hex run on the line.
func hexSpans(line string) []Span {
	var spans []Span
	for i := 0; i < len(line); {
		if !xstrings.IsHexChar(rune(line[i])) {
			i++
			continue
		}
		j := i
		for j < len(line) && xstrings.IsHexChar(rune(line[j])) {
			j++
		}
		if n := j - i; n == commitLen || n == sha256Len {
			spans = append(spans, Span{Start: i, End: j})
		}
		i = j
	}
	return spans
}

// hashLocated is a single hash span a follower swaps for its resolved value. It
// carries no semver. sri records that the span is an SRI hash, so the resolved
// hex sum is re-encoded rather than spliced verbatim.
type hashLocated struct {
	anchored

	span Span
	sri  bool
}

// Render splices the resolved value (carried in Candidate.Version) over the
// located span, in the spelling the span already uses.
func (l hashLocated) Render(line string, candidate model.Candidate) (string, bool, error) {
	span := l.span
	if span.Start < 0 || span.End > len(line) || span.Start > span.End {
		return "", false, errors.New("located hash span no longer fits the line")
	}
	value, err := l.encode(candidate.Version)
	if err != nil {
		return "", false, err
	}
	newLine := line[:span.Start] + value + line[span.End:]
	return newLine, newLine != line, nil
}

// Rendered reports the hash text written for candidate, so a run reports the
// spelling it wrote (SRI, upper-case hex) rather than the hex sum it resolved.
// An unencodable value falls back to the raw version (Render reports the
// error).
func (l hashLocated) Rendered(candidate model.Candidate) string {
	if value, err := l.encode(candidate.Version); err == nil {
		return value
	}
	return candidate.Version
}

// encode spells value as the current hash is spelled: re-encoded over an SRI
// hash, upper-cased over upper-case hex, and verbatim otherwise.
func (l hashLocated) encode(value string) (string, error) {
	switch {
	case l.sri:
		return toSRI(l.raw, value)
	case isUpperHex(l.raw):
		return strings.ToUpper(value), nil
	default:
		return value, nil
	}
}

// isUpperHex reports whether hex s is spelled upper-case: it has an A-F letter
// and no a-f one. All digits carry no case, so they keep the resolved spelling.
func isUpperHex(s string) bool {
	return strings.ContainsAny(s, "ABCDEF") && !strings.ContainsAny(s, "abcdef")
}
