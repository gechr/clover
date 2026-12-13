package match

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"regexp"
	"strings"

	"github.com/gechr/clover/internal/constant"
)

// base64Quantum is the group size base64 pads its output to.
const base64Quantum = 4

// sriSha256 is the one Subresource Integrity algorithm Clover can fill: it
// only ever resolves sha256 sums.
const sriSha256 = "sha256"

// sriDigestSize is each SRI algorithm's digest length in bytes, which a token's
// base64 body must decode to before it counts as a hash.
var sriDigestSize = map[string]int{
	sriSha256: sha256.Size,
	"sha384":  sha512.Size384,
	"sha512":  sha512.Size,
}

// sriOpen matches the algorithm prefix an SRI hash opens with. The algorithm
// is case-insensitive, so an upper-case spelling is still recognized (and, for
// another algorithm, still refused).
var sriOpen = regexp.MustCompile(`(?i)sha(?:256|384|512)-`)

// sriToken is an SRI-shaped run on a line: an algorithm prefix and the run
// glued to it. algo is the lower-cased algorithm when the run is a well-formed
// hash standing alone, and "" when it is not one (glued to a preceding or
// trailing word, or a body that is not the algorithm's digest in padded
// base64).
type sriToken struct {
	span Span
	algo string
}

// sriTokens finds every SRI-shaped run on the line, each spanning enough of
// the token that a caller masking it leaves no hex-looking fragment behind.
//
// A well-formed hash spans its base64 body and exactly the padding that body's
// length calls for. A malformed run spans through any glued word characters
// but stops at '=', which there may be a key's delimiter rather than padding
// (sha256-linux=<sum>): scanning resumes at it, so the value it assigns is
// still seen.
func sriTokens(line string) []sriToken {
	var tokens []sriToken
	for i := 0; i < len(line); {
		loc := sriOpen.FindStringIndex(line[i:])
		if loc == nil {
			break
		}
		start, body := i+loc[0], i+loc[1]
		end := body
		for end < len(line) && isBase64Byte(line[end]) {
			end++
		}
		padded := end
		for pad := (base64Quantum - (end-body)%base64Quantum) % base64Quantum; pad > 0 && padded < len(line) && line[padded] == '='; pad-- {
			padded++
		}

		token := sriToken{span: Span{Start: start, End: padded}}
		glued := start > 0 && isWordByte(line[start-1]) ||
			padded < len(line) && isTokenByte(line[padded])
		if algo, _, ok := parseSRI(line[start:padded]); ok && !glued {
			token.algo = algo
		} else {
			for end < len(line) && isTokenByte(line[end]) && line[end] != '=' {
				end++
			}
			token.span.End = end
		}
		tokens = append(tokens, token)
		i = token.span.End
	}
	return tokens
}

// parseSRI splits a well-formed SRI hash into its lower-cased algorithm and
// digest. ok is false unless s is exactly an algorithm prefix and that
// algorithm's digest in padded standard base64.
func parseSRI(s string) (string, []byte, bool) {
	algo, encoded, found := strings.Cut(s, "-")
	if !found {
		return "", nil, false
	}
	algo = strings.ToLower(algo)
	size, known := sriDigestSize[algo]
	if !known {
		return "", nil, false
	}
	sum, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(sum) != size {
		return "", nil, false
	}
	return algo, sum, true
}

// SRIHex returns the hex sha256 sum an SRI hash encodes, so a caller reasoning
// about the sum (an all-zero placeholder, say) need not care which spelling the
// line uses. ok is false when s is not a sha256 SRI hash.
func SRIHex(s string) (string, bool) {
	algo, sum, ok := parseSRI(s)
	if !ok || algo != sriSha256 {
		return "", false
	}
	return hex.EncodeToString(sum), true
}

// toSRI encodes a hex sha256 sum (bare or sha256:-prefixed) as an SRI hash,
// keeping the algorithm prefix spelled as the current hash spells it.
func toSRI(current, value string) (string, error) {
	sum, err := hex.DecodeString(strings.TrimPrefix(value, constant.DigestSha256))
	if err != nil || len(sum) != sha256.Size {
		return "", errors.New(
			"the target line holds an SRI hash, which only a sha256 value can fill",
		)
	}
	prefix := current[:len(sriSha256)+1]
	return prefix + base64.StdEncoding.EncodeToString(sum), nil
}

func isWordByte(b byte) bool {
	return b == '_' || b == '-' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' ||
		b >= 'A' && b <= 'Z'
}

// isBase64Byte reports whether b is in the standard base64 alphabet (padding
// aside).
func isBase64Byte(b byte) bool {
	return b == '+' || b == '/' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' ||
		b >= 'A' && b <= 'Z'
}

// isTokenByte reports whether b continues an SRI-shaped run: a word character
// or one of base64's own (+ / =).
func isTokenByte(b byte) bool {
	return isWordByte(b) || b == '+' || b == '/' || b == '='
}
