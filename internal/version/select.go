package version

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"time"

	xstrings "github.com/gechr/x/strings"
)

// Attrs is the slice of a candidate the selection chain reads. Callers supply
// an extractor mapping their own candidate type to Attrs, so this package needs
// no knowledge of (and no import cycle with) the richer candidate model.
type Attrs struct {
	// Tag is the raw version string, matched by the include/exclude predicates.
	Tag string
	// Semver is the parsed version. A nil Semver is unorderable and never
	// selected.
	Semver *Version
	// Prerelease marks a candidate the upstream declares a prerelease out of
	// band of its tag (e.g. a GitHub release flagged pre-release). It is
	// excluded like a semver prerelease and, being an explicit upstream signal,
	// is not waived by the qualifier exemption.
	Prerelease bool
	// PublishedAt is the release time, consulted by cooldown. Zero disables
	// cooldown for the candidate.
	PublishedAt time.Time
	// Assets are the candidate's published asset filenames, matched by the
	// asset predicate. Empty for a provider that publishes none (tags, docker,
	// helm).
	Assets []string
}

// Predicate reports whether a raw tag matches. include/exclude are supplied as
// predicates rather than patterns so this package stays free of the pattern
// engine that sits above it.
type Predicate func(tag string) bool

// Reason explains why the chain rejected a candidate. The zero value,
// [ReasonEligible], means the candidate survived every filter.
type Reason int

const (
	ReasonEligible   Reason = iota // survived every filter
	ReasonUnparsable               // tag is not a parsable version
	ReasonFiltered                 // dropped by include/exclude
	ReasonScheme                   // a different version scheme than the line (e.g. calendar tag vs dotted semver)
	ReasonNoAsset                  // no published asset matched the asset filter
	ReasonPrerelease               // a prerelease, and they are not allowed
	ReasonCooldown                 // younger than the cooldown
	ReasonConstraint               // outside the constraint
	ReasonDowngrade                // older than current, downgrades disallowed
	ReasonExact                    // not the version an explicit pin demands
	reasonCount                    // count of reasons, for tallying the binding one
)

// String renders the reason as a short, stable label for logging.
func (r Reason) String() string {
	switch r { //nolint:exhaustive // reasonCount is a tallying sentinel, not a reason; default covers it
	case ReasonEligible:
		return "eligible"
	case ReasonUnparsable:
		return "unparsable"
	case ReasonFiltered:
		return "filtered"
	case ReasonScheme:
		return "scheme"
	case ReasonNoAsset:
		return "no-asset"
	case ReasonPrerelease:
		return "prerelease"
	case ReasonCooldown:
		return "cooldown"
	case ReasonConstraint:
		return "constraint"
	case ReasonDowngrade:
		return "downgrade"
	case ReasonExact:
		return "exact"
	default:
		return "unknown"
	}
}

// Detail is a human phrase explaining a rejection, used to enrich the
// no-candidate error so a failed run says why. It is empty for reasons that
// need no elaboration.
func (r Reason) Detail() string {
	switch r { //nolint:exhaustive // ReasonEligible and the reasonCount sentinel need no detail; default covers them
	case ReasonUnparsable:
		return "no parsable version was found"
	case ReasonFiltered:
		return "no version matched the include/exclude filters"
	case ReasonScheme:
		return "no version shares the version scheme on the line"
	case ReasonNoAsset:
		return "no version published a matching asset"
	case ReasonPrerelease:
		return "only prerelease versions are available"
	case ReasonCooldown:
		return "every version is still within its cooldown"
	case ReasonConstraint:
		return "no version satisfies the constraint"
	case ReasonDowngrade:
		return "every version is older than the current one"
	case ReasonExact:
		return "the requested version is not in the upstream listing"
	default:
		return ""
	}
}

// scored pairs a candidate with the fields the chain sorts and tie-breaks on,
// so the extractor runs once per candidate rather than once per comparison.
type scored[T any] struct {
	item   T
	semver *Version
	tag    string
}

// Select runs the selection chain over cands and returns the chosen candidate.
// The chain filters by include/exclude, prerelease, cooldown, constraint, and
// downgrade, then sorts the survivors newest-first and picks the one behind
// places back. ok is false when nothing survives or behind overshoots.
//
// current is the version in the file: it bounds downgrades and, via a keyword
// constraint, anchors the allowed range. The sort tie-breaks equal versions by
// raw tag so the result is deterministic regardless of discovery order.
func Select[T any](current *Version, cands []T, attrs func(T) Attrs, opts ...Option) (T, bool) {
	item, _, ok := SelectReason(current, cands, attrs, opts...)
	return item, ok
}

// SelectReason is [Select], additionally reporting why no candidate was chosen.
// When ok is false it returns the binding reason: the latest-stage filter any
// candidate reached before being rejected (see [bindingReason]), so a caller
// explains the failure by the constraint that actually stood in the way rather
// than the one the most tags happened to trip. When ok is true the reason is
// [ReasonEligible].
func SelectReason[T any](
	current *Version,
	cands []T,
	attrs func(T) Attrs,
	opts ...Option,
) (T, Reason, bool) {
	q := query{}
	for _, o := range opts {
		o(&q)
	}
	if current != nil {
		q.currentArity = numericArity(current.Original())
	}
	if q.exact != "" {
		// A parse failure leaves exactVersion nil, so matching falls back to
		// raw tag equality. An explicit pin also neutralizes behind: the pin
		// names one version, not an offset from it.
		q.exactVersion, _ = Parse(q.exact)
		q.behind = 0
	}

	kept := make([]scored[T], 0, len(cands))
	var rejected [reasonCount]int
	for _, c := range cands {
		a := attrs(c)
		if r := q.eligible(current, a); r != ReasonEligible {
			rejected[r]++
			if q.observe != nil {
				q.observe(a.Tag, r)
			}
			continue
		}
		kept = append(kept, scored[T]{item: c, semver: a.Semver, tag: a.Tag})
	}

	if q.behind >= len(kept) {
		var zero T
		return zero, bindingReason(rejected), false
	}

	slices.SortStableFunc(kept, func(x, y scored[T]) int {
		if c := Compare(y.semver, x.semver); c != 0 {
			return c
		}
		// Equal versions: prefer the more specific tag - the one with more
		// numeric components - so a precise, immutable v7.0.0 outranks a
		// floating v7 that maintainers re-point at the same commit, documenting
		// the pin with the exact release rather than a moving pointer. At equal
		// precision prefer the shorter (less decorated) tag, so a plain tag is
		// never out-ranked by a variant of the same version; fall back to a
		// lexical compare for a deterministic order. Tags left equal differ only
		// in the numbers in their build metadata, where the highest is latest.
		// Numbers that tie, as +02 and +2 do, fall back to length and text.
		if c := cmp.Compare(numericArity(y.tag), numericArity(x.tag)); c != 0 {
			return c
		}
		xs, ys := maskBuildNumbers(x.tag), maskBuildNumbers(y.tag)
		if c := cmp.Compare(len(xs), len(ys)); c != 0 {
			return c
		}
		if c := strings.Compare(ys, xs); c != 0 {
			return c
		}
		return cmp.Or(
			xstrings.CompareNatural(y.tag, x.tag),
			cmp.Compare(len(x.tag), len(y.tag)),
			strings.Compare(y.tag, x.tag),
		)
	})
	return kept[q.behind].item, ReasonEligible, true
}

// bindingReason returns the binding rejection reason from a tally: the
// latest-stage filter any candidate reached before being rejected. Because
// [query.eligible] checks filters in a fixed order and the [Reason] constants
// are declared in that same order, the highest reason with a hit is the
// furthest a candidate progressed - the constraint that actually stood between
// the field and a selection. Reporting that, rather than the most numerous
// reason, keeps a flood of tags failing an early filter (say include/exclude)
// from masking the handful that passed it only to fail a later one (say
// prerelease). It is [ReasonEligible] when nothing was rejected (no candidates
// at all).
func bindingReason(rejected [reasonCount]int) Reason {
	for r := reasonCount - 1; r > ReasonEligible; r-- {
		if rejected[r] > 0 {
			return r
		}
	}
	return ReasonEligible
}

// eligible reports the [Reason] a candidate was rejected, or [ReasonEligible]
// when it survives every filter. The order of the checks fixes the reported
// reason when more than one would apply.
func (q *query) eligible(current *Version, a Attrs) Reason {
	if a.Semver == nil {
		return ReasonUnparsable
	}
	// An explicit pin replaces the whole chain: the one named version is
	// eligible and everything else is not, whatever the other rules say.
	if q.exact != "" {
		if q.matchesExact(a) {
			return ReasonEligible
		}
		return ReasonExact
	}
	switch {
	case !q.included(a.Tag) || q.excluded(a.Tag):
		return ReasonFiltered
	case q.schemeMismatch(a.Tag):
		return ReasonScheme
	case len(q.assets) > 0 && !q.hasAsset(a.Assets):
		return ReasonNoAsset
	case !q.prerelease && (a.Prerelease || (isPrerelease(a.Semver) && !q.qualifierExempt(a.Tag))):
		return ReasonPrerelease
	case q.tooFresh(a.PublishedAt) && !q.isCurrent(current, a):
		return ReasonCooldown
	case !q.constraint.Allowed(a.Semver):
		return ReasonConstraint
	case q.isDowngrade(current, a.Semver):
		return ReasonDowngrade
	default:
		return ReasonEligible
	}
}

// matchesExact reports whether a candidate is the pinned version: parsed
// equality when the pin parses (so 1.21 matches v1.21.0), else raw tag equality
// ignoring a leading v. Build metadata in the pin names one build, and parsed
// equality ignores it, so it is compared separately.
func (q *query) matchesExact(a Attrs) bool {
	if _, want, ok := strings.Cut(q.exact, "+"); ok {
		if _, got, _ := strings.Cut(a.Tag, "+"); got != want {
			return false
		}
	}
	if q.exactVersion != nil {
		return Compare(a.Semver, q.exactVersion) == 0
	}
	return strings.TrimPrefix(a.Tag, "v") == strings.TrimPrefix(q.exact, "v")
}

// qualifierExempt reports whether a candidate shares the line's trailing
// suffix, so its prerelease segment is the wanted vendor track (1.15.0-ent
// selecting 2.0.3-ent) rather than a true prerelease to exclude. The scoping to
// that suffix is the include's job; this only spares the matched track from the
// prerelease gate.
func (q *query) qualifierExempt(tag string) bool {
	return q.qualifier != "" && Qualifier(tag) == q.qualifier
}

// schemeMismatch reports whether a candidate uses a different version scheme
// than the line: a bare single-number tag (a calendar stamp like 20260127) may
// not replace a dotted multi-part version (3.18.0), nor the reverse. It is the
// scheme-level distinction only - 2- vs 3-part precision is deliberately not
// locked - so it catches the calendar-tag-beats-semver footgun without
// rejecting an ordinary patch or major bump. Inert when the line has no current
// version (currentArity 0), the candidate has no numeric core, or
// [WithBareMajor] declares a single-number line a major pin.
func (q *query) schemeMismatch(tag string) bool {
	if q.currentArity == 0 || (q.bareMajor && q.currentArity == 1) {
		return false
	}
	if n := numericArity(tag); n != 0 {
		return (n == 1) != (q.currentArity == 1)
	}
	return false
}

// numericArity counts the leading dotted numeric components of a version
// string: 3.18.0 -> 3, 7.2 -> 2, 20260127 -> 1, 1.15.0-ent -> 3. A leading v is
// ignored and a prerelease or build suffix is dropped, so the count reflects
// the version core's shape. It is 0 when the string has no numeric core.
func numericArity(tag string) int {
	core := strings.TrimPrefix(tag, "v")
	core, _, _ = strings.Cut(core, "-")
	core, _, _ = strings.Cut(core, "+")
	n := 0
	for part := range strings.SplitSeq(core, ".") {
		if !xstrings.IsDigits(part) {
			break
		}
		n++
	}
	return n
}

// maskBuildNumbers replaces each number in a tag's build metadata with a 0, so
// tags that differ only in those numbers come out equal: 1.30.0+k3s2 and
// 1.30.0+k3s10 both give 1.30.0+k0s0. A tag without metadata is unchanged.
func maskBuildNumbers(tag string) string {
	core, build, ok := strings.Cut(tag, "+")
	if !ok {
		return tag
	}
	return core + "+" + buildNumber.ReplaceAllLiteralString(build, "0")
}

var buildNumber = regexp.MustCompile(`\d+`)

// included reports whether tag matches the include set (OR), or true when no
// include predicates were given.
func (q *query) included(tag string) bool {
	if len(q.includes) == 0 {
		return true
	}
	for _, p := range q.includes {
		if p(tag) {
			return true
		}
	}
	return false
}

// excluded reports whether tag matches any exclude predicate.
func (q *query) excluded(tag string) bool {
	for _, p := range q.excludes {
		if p(tag) {
			return true
		}
	}
	return false
}

// hasAsset reports whether any asset filename matches any asset predicate, so a
// candidate qualifies when it publishes at least one matching asset.
func (q *query) hasAsset(names []string) bool {
	for _, p := range q.assets {
		if slices.ContainsFunc(names, p) {
			return true
		}
	}
	return false
}

// tooFresh reports whether a candidate published at t is younger than the
// cooldown. It is inert without a cooldown, an injected now, or a publish time.
func (q *query) tooFresh(t time.Time) bool {
	return TooFresh(q.now, t, q.cooldown)
}

// isCurrent reports whether a candidate is the version already on the line. The
// cooldown delays adopting a version, so it does not apply to one adopted
// already. Another build or variant of the same version orders equal to it but
// is a different release, so the build metadata and suffix must match too.
func (q *query) isCurrent(current *Version, a Attrs) bool {
	return current != nil &&
		Compare(a.Semver, current) == 0 &&
		a.Semver.Metadata() == current.Metadata() &&
		Qualifier(a.Tag) == cmp.Or(q.qualifier, Qualifier(current.Original()))
}

// TooFresh reports whether something published at published is younger than
// cooldown, measured against now. It is inert (false) without a cooldown, a
// reference now, or a publish time, so the track path can reuse the same
// freshness rule selection applies, passing zero values freely.
func TooFresh(now, published time.Time, cooldown time.Duration) bool {
	if cooldown <= 0 || now.IsZero() || published.IsZero() {
		return false
	}
	return now.Sub(published) < cooldown
}

// isDowngrade reports whether cand is older than current, unless downgrades are
// allowed or there is no current to compare against.
func (q *query) isDowngrade(current, cand *Version) bool {
	if q.downgrade || current == nil {
		return false
	}
	return Compare(cand, current) < 0
}

// isPrerelease reports whether v carries a prerelease segment.
func isPrerelease(v *Version) bool { return v.Prerelease() != "" }
