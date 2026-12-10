package mode

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gechr/clover/internal/comment"
	"github.com/gechr/clover/internal/config"
	"github.com/gechr/clover/internal/constant"
	"github.com/gechr/clover/internal/directive"
	"github.com/gechr/clover/internal/infer"
	"github.com/gechr/clover/internal/log/field"
	"github.com/gechr/clover/internal/match"
	"github.com/gechr/clover/internal/pipeline"
	"github.com/gechr/clover/internal/progress"
	"github.com/gechr/clover/internal/provider"
	"github.com/gechr/clover/internal/scan"
	"github.com/gechr/clover/internal/sidecar"
	"github.com/gechr/forge/vcs"
	"github.com/gechr/x/set"
	xslices "github.com/gechr/x/slices"
	xsync "github.com/gechr/x/sync"
)

// syntheticInferencePath is the YAML path annotate hands [match.Infer] when
// recognizing a JSON leaf: the auto-routes that read an image:/uses: reference
// are scoped to YAML, so a synthesized `<key>: <value>` line is inferred as if
// it were YAML. Recognition reuses the real inference engine without teaching
// it JSON's quoted-key syntax; resolution still runs against the real JSON
// path.
const syntheticInferencePath = "clover-sidecar.yaml"

// syntheticInferenceTable is the dispatch table scoped to the synthetic path,
// built once: every JSON leaf infers against the same path, and rebuilding the
// table per leaf dwarfs the inference itself on a large tree.
var syntheticInferenceTable = match.NewTable(syntheticInferencePath)

// versionPlaceholder is the find-pattern token the rewriter rewrites in place;
// a generated docker entry anchors its find on `<repository>:<version>`.
const versionPlaceholder = "<version>"

func sidecarModeline() string {
	return "# yaml-language-server: $schema=" + sidecar.SchemaURL() + "\n\n"
}

// strictJSON reports whether path is a strict-JSON file - one that cannot host
// an inline comment, so a directive for it must live in a sidecar. The comment-
// hosting JSON dialects (.jsonc, .json5) are excluded: they take inline
// comments like any other commentable format.
func strictJSON(path string) bool {
	return strings.EqualFold(filepath.Ext(path), ".json")
}

// sidecarTarget reports whether path is a target whose directives must live in
// a sidecar because an inline comment would corrupt it. Most are comment-less -
// a strict-JSON file, a whole-line version pin - while a SwiftPM manifest is
// commentable everywhere except the one line worth tracking: the tools-version
// declaration has to stay at the top, since SwiftPM below 6.0 rejects one that
// is not the first line, so a directive above it would break the manifest.
func sidecarTarget(path string) bool {
	return strictJSON(path) || match.PythonVersionFile(path) ||
		match.SwiftVersionFile(path) || match.NodeVersionFile(path) ||
		match.RustToolchainFile(path) || match.PackageSwiftFile(path)
}

// proposeSidecar builds the sidecar proposal for a target whose directive
// cannot sit inline: strict JSON gets the leaf-based generator, every other
// shape the line-based one. It must only be called for a [sidecarTarget]. Only
// the JSON generator takes force - a text entry carries no source keys beyond
// the provider, so there is no drift to repair.
func proposeSidecar(file scan.File, force bool) (*AnnotateSidecar, []AnnotateSkip) {
	if strictJSON(file.Path) {
		return annotateSidecar(file, force)
	}
	return annotateTextSidecar(file)
}

// AnnotateChange is one comment line annotate would write: At is the 0-based
// line index it acts on, Line the comment text, Provider the provider the line
// was inferred to track (for reporting). Existing distinguishes the two
// shapes - a fresh insertion above a recognized line (Existing false), or a
// rewrite of an existing directive comment at At into its canonical minimal
// form (Existing true, only under --force).
type AnnotateChange struct {
	At          int
	Line        string
	Provider    string
	Resource    string // the tracked resource id (a follower's producer's), for reporting; empty when none
	ResourceURL string // the resource's upstream landing page, for the report hyperlink
	Existing    bool

	// The claim pass reads these; they never leave the package. id and from are
	// the inferred pairing keys (unnamespaced - the pass namespaces by
	// repository root itself), and bareLine is the same comment rendered
	// without the id, the form a producer degrades to when another file already
	// claimed it.
	id, from, bareLine string

	// producerLine is the target line of the version pin a follower's pairing
	// names as its producer, or -1 when no single line in the file publishes
	// from. A written id binds the follower only when it governs that line.
	producerLine int
}

// AnnotateSkip records a recognized annotation candidate that annotate left
// alone, with the reason it failed an opt-out or offline safety gate. Skips are
// diagnostics only; they never affect Added/Updated counts.
type AnnotateSkip struct {
	Line    int // 0-based target line; -1 when the reason belongs to the file
	Reason  string
	Sidecar string
}

// AnnotateFile is the annotate outcome for one file: the comment lines it would
// add or rewrite (for a commentable file), or the sidecar it would generate
// (for a comment-less strict-JSON target), and whether they were written. The
// two are mutually exclusive - a file either hosts inline comments or it does
// not.
type AnnotateFile struct {
	Path      string
	Changes   []AnnotateChange
	Sidecar   *AnnotateSidecar
	Skips     []AnnotateSkip
	Annotated int // recognized lines already carrying an annotation, left as-is
	Written   bool
	WriteErr  error
}

// AnnotateSidecar is the sidecar annotate would write beside a comment-less
// target: its path, the full canonical YAML to write, and one entry-change per
// fresh or rewritten entry (for counts and reporting). Content is the exact
// bytes `--write` lays down - a fresh document, or the existing one with new
// entries appended.
type AnnotateSidecar struct {
	Path    string
	Content string
	Entries []SidecarEntryChange
}

// SidecarEntryChange is one sidecar entry annotate would add or, under --force,
// rewrite: the 0-based target line in the target file it governs, the provider
// the entry tracks (for reporting), and whether it replaces an existing entry
// rather than introducing a new one.
type SidecarEntryChange struct {
	Target      int
	Provider    string
	Resource    string // the tracked resource id, for reporting; empty when none
	ResourceURL string // the resource's upstream landing page, for the report hyperlink
	Existing    bool
}

// AnnotateSummary is the annotate outcome over all roots, in file order.
type AnnotateSummary struct {
	Files   []AnnotateFile
	Scanned int           // total files examined during the walk
	Elapsed time.Duration // wall-clock time the run took, for the summary line
}

// Added reports how many fresh annotations annotate would insert.
func (s AnnotateSummary) Added() int { return s.count(false) }

// Updated reports how many existing annotations annotate would rewrite
// (--force).
func (s AnnotateSummary) Updated() int { return s.count(true) }

// Total reports the total number of comment lines annotate would add or
// rewrite.
func (s AnnotateSummary) Total() int { return s.Added() + s.Updated() }

// Annotated reports how many recognized lines already carry an annotation and
// were left as-is - the trackable lines onboarding has nothing left to do for.
func (s AnnotateSummary) Annotated() int {
	var n int
	for _, f := range s.Files {
		n += f.Annotated
	}
	return n
}

// OK reports whether every recognized line is already annotated canonically -
// nothing to add or rewrite.
func (s AnnotateSummary) OK() bool { return s.Total() == 0 }

func (s AnnotateSummary) count(existing bool) int {
	var n int
	for _, f := range s.Files {
		for _, c := range f.Changes {
			if c.Existing == existing {
				n++
			}
		}
		if f.Sidecar != nil {
			for _, e := range f.Sidecar.Entries {
				if e.Existing == existing {
					n++
				}
			}
		}
	}
	return n
}

// Annotate scans every text file under roots and, for each line that clover can
// already track but is not yet annotated, proposes a `@clover` comment above
// it - the inverse of the auto-detection that resolves such a marker. It is the
// onboarding command: it leans on the same dispatch routes [match.Infer] uses,
// so a line only earns an annotation that is guaranteed to re-resolve. By
// default it never touches an existing annotation; with force it also rewrites
// a recognized line's directive into its canonical minimal form, collapsing
// keys inference supplies while preserving every rule key. With write off it
// reports what it would do and writes nothing; otherwise it rewrites each
// changed file atomically. With sidecars off it proposes inline comments only,
// leaving sidecar targets untouched instead of generating sidecars.
func Annotate(
	ctx context.Context,
	roots []string,
	write bool,
	force bool,
	sidecars bool,
	configs *config.Resolver,
	reporter progress.Reporter,
	parallelism int,
	opts ...pipeline.Option,
) (AnnotateSummary, error) {
	opts = append(opts,
		pipeline.WithConfig(configs),
		pipeline.WithRequireDirective(false),
	)
	files, scanned, err := pipeline.Scan(ctx, roots, opts...)
	if err != nil {
		return AnnotateSummary{}, err
	}

	// Inferring and verifying each file's trackable lines is the slow half on a
	// large tree; a transient line keeps it from looking hung. Its size is
	// known, so it shows a fraction; it is erased on return, so the discovery
	// log supplants it.
	verify := reporter.Track("Verifying annotation candidates", field.Progress, len(files))
	defer verify.Stop()

	// Each file is annotated independently - the per-file work only reads
	// immutable shared state - so files are processed concurrently, each result
	// kept at its own index to preserve order. A skipped sidecar file leaves a
	// nil slot, compacted away below. Writing waits for the claim pass: which
	// pair keeps its inferred id depends on every other file, so no file may be
	// written before all have proposed.
	results := make([]*AnnotateFile, len(files))
	var done atomic.Int64
	xsync.Parallel(parallelism, len(files), func(i int) {
		// Count each file as it finishes - the closure defers the increment to
		// exit (not defer-time), so the final tally reaches len(files);
		// registered before the sidecar early-return so skipped files still
		// count.
		defer func() { verify.Set(int(done.Add(1))) }()
		file := files[i]
		if scan.IsSidecar(file.Path) {
			return // never propose inline directives inside a sidecar file
		}
		// A sidecar target cannot host an inline comment, so a recognized line
		// earns a sidecar entry instead of a comment that would corrupt it.
		// With sidecars off the target is left untouched - it must not fall
		// through to the inline path either.
		if sidecarTarget(file.Path) {
			if sidecars {
				results[i] = annotateSidecarFile(file, force, write)
			}
			return
		}
		annotated := annotateFile(file, force)
		results[i] = &annotated
	})

	claimAnnotationIDs(files, results)

	if write {
		xsync.Parallel(parallelism, len(files), func(i int) {
			annotated := results[i]
			if annotated == nil || annotated.Sidecar != nil || len(annotated.Changes) == 0 {
				return
			}
			lines := applyAnnotations(files[i].Lines, annotated.Changes)
			if err := writeFile(files[i].Path, lines); err != nil {
				annotated.WriteErr = err
			} else {
				annotated.Written = true
			}
		})
	}

	out := make([]AnnotateFile, 0, len(files))
	for _, annotated := range results {
		if annotated != nil {
			out = append(out, *annotated)
		}
	}
	return AnnotateSummary{Files: out, Scanned: scanned}, nil
}

// annotationClaim records who holds an id: the file that claimed it, whether a
// human wrote it there and on which target line, and whether several files
// wrote it (ambiguous, so no proposed follower may bind to it).
type annotationClaim struct {
	path      string
	line      int
	written   bool
	ambiguous bool
}

// claimAnnotationIDs settles, serially and in path order, which proposed
// changes keep their inferred id - the parallel phase proposes each file blind
// to the others, and two files pairing the same tool both want `id=go`. Without
// this pass annotate would write config whose ambiguity the pipeline then has
// to degrade, and which file won would depend on scheduling.
//
// Claims are namespaced by repository root, like the pipeline's own ids, so the
// same tool paired in two checkouts never contends. The set is seeded with
// every id already written in a scanned file: a hand-written `id=go` anywhere
// in the repository outranks every inferred claim, however early the claimant
// sorts.
//
// A producer whose id is taken - by another file, or by a written id in its
// own - is annotated in its bare form instead: the version stays tracked, which
// is what annotate gave that line before pairing existed, and the follower that
// needed the id is dropped with a reason naming the holder. A follower binds
// only to a claim its own file holds: pairing is per-file evidence, so a
// cross-file binding is precisely the guess this pass exists to rule out. A
// written id in its own file binds it only when written on the version line its
// pairing names; anywhere else it belongs to an unrelated directive.
func claimAnnotationIDs(files []scan.File, results []*AnnotateFile) {
	resolver := vcs.NewResolver()
	key := func(path, id string) string { return resolver.Root(path) + "\x00" + id }

	claims := make(map[string]*annotationClaim)
	for _, f := range files {
		for _, loc := range f.Found {
			id, _ := loc.Directive.Get(constant.DirectiveID)
			if id == "" {
				continue
			}
			k := key(f.Path, id)
			if held, ok := claims[k]; ok {
				// A written duplicate - same file or not - is lint's to
				// hard-error, so no proposed follower may be written against
				// it.
				held.ambiguous = true
				continue
			}
			claims[k] = &annotationClaim{
				path:    f.Path,
				line:    resolvedTarget(f, loc),
				written: true,
			}
		}
	}

	order := make([]int, len(files))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		return strings.Compare(files[a].Path, files[b].Path)
	})

	for _, i := range order {
		annotated := results[i]
		if annotated == nil || annotated.Sidecar != nil {
			continue
		}
		path := files[i].Path

		// Ids first, in a pass of their own: a pair's sum line may precede its
		// version line, and the follower must judge the file's claims as
		// settled.
		for c := range annotated.Changes {
			change := &annotated.Changes[c]
			if change.id == "" {
				continue
			}
			k := key(path, change.id)
			held, taken := claims[k]
			if !taken {
				claims[k] = &annotationClaim{path: path}
				continue
			}
			// Another file's claim, or a written one anywhere: change.id is
			// only ever inferred, so a written holder is always some other
			// directive.
			if held.path != path || held.written {
				if change.bareLine != "" {
					change.Line = change.bareLine
				}
				change.id = ""
			}
		}

		kept := annotated.Changes[:0]
		for _, change := range annotated.Changes {
			if change.from != "" {
				k := key(path, change.from)
				held, taken := claims[k]
				if !taken {
					// Nobody holds the id, so this file may: the pairing
					// guarantees the producer is in this same file, just
					// already annotated (a bare `@clover` re-infers the id at
					// bind). Dropping here would leave the sum line untracked
					// while reporting the file fully annotated - the follower a
					// user writes by hand in exactly this shape lints clean.
					claims[k] = &annotationClaim{path: path}
					held = claims[k]
				}
				// A written id in this file binds the follower only when it
				// governs the line its pairing names; on any other line it is
				// an unrelated directive's id, and the follower would bind to
				// the wrong upstream.
				unrelated := held.written && held.line != change.producerLine
				if held.path != path || held.ambiguous || unrelated {
					annotated.Skips = append(annotated.Skips, AnnotateSkip{
						Line:   change.At,
						Reason: followerClaimReason(change.from, held),
					})
					continue
				}
			}
			kept = append(kept, change)
		}
		annotated.Changes = kept
	}
}

// followerClaimReason says why a proposed follower was dropped and how to get
// it back by hand. An unclaimed id is never a reason: the filter claims it for
// the file instead, so by the time a drop is reported someone else holds the
// id.
func followerClaimReason(id string, held *annotationClaim) string {
	if held.ambiguous {
		return fmt.Sprintf(
			"id %q is written more than once - rename one, then pair by hand",
			id,
		)
	}
	holder := held.path
	if held.written {
		holder = fmt.Sprintf("%s:%d", held.path, held.line+1)
	}
	return fmt.Sprintf(
		"id %q is claimed by %s - write id=/from= by hand to pair with this file's pin",
		id,
		holder,
	)
}

// annotateSidecarFile proposes the sidecar for a [sidecarTarget] and, with
// write, lays it down.
func annotateSidecarFile(file scan.File, force, write bool) *AnnotateFile {
	generated, skips := proposeSidecar(file, force)
	annotated := AnnotateFile{Path: file.Path, Sidecar: generated, Skips: skips}
	for _, loc := range file.Found {
		if loc.Sidecar {
			annotated.Annotated++ // an entry already governs this target line
		}
	}
	if annotated.Sidecar != nil && write {
		if err := writeSidecar(annotated.Sidecar); err != nil {
			annotated.WriteErr = err
		} else {
			annotated.Written = true
		}
	}
	return &annotated
}

// annotateFile walks a file's lines and collects the annotations to add (and,
// under force, the existing ones to canonicalize). A line bound to an existing
// directive is left alone unless force is set; a line clover does not recognize
// is never annotated, so manual, http, follow, and unrelated lines are
// untouched.
func annotateFile(file scan.File, force bool) AnnotateFile {
	syntax := comment.For(file.Path)
	recognizer := infer.NewRecognizer(file.Path)
	annotated := AnnotateFile{Path: file.Path}

	// A directive binds to the line below it, so its comment and target are
	// both off-limits to a fresh insertion. existing maps a target line to its
	// directive so force can rewrite the comment above it.
	governed := set.New[int]()
	existing := map[int]scan.Located{}
	existingIndex := map[int]int{} // target line to the file.Found index of existing's entry

	// A follower tracks no upstream of its own, so its change reports the
	// resource of the producer it follows. That producer is whatever the file
	// will hold once annotated: its existing directives as a run binds them,
	// overlaid with the rewrites and insertions proposed below. Its producer
	// may sit below it (a sum line above its version line), so followers are
	// resolved after the walk.
	//
	// Each directive is its own entry - existing ones at their file.Found
	// index, a rewrite replacing only its own, an insert appended - never keyed
	// by the line it governs: two directives may govern one line (offset=,
	// target=), and both still publish their ids.
	entries := make([]effectiveDirective, 0, len(file.Found))
	for _, loc := range file.Found {
		entries = append(entries, effectiveOf(file, resolvedTarget(file, loc), loc.Directive))
	}
	type follower struct{ change, entry int }
	var followers []follower

	// paired maps each id a recognized line infers to that line, so a follower
	// can tell its own producer's written id from an unrelated one; -1 marks an
	// id several lines infer.
	paired := map[string]int{}
	for idx, loc := range file.Found {
		if loc.Sidecar {
			governed.Add(loc.Line) // the sidecar already rewrites this line; never re-annotate it
			continue
		}
		governed.Add(loc.Line, loc.Line+1)
		existing[loc.Line+1] = loc
		existingIndex[loc.Line+1] = idx
	}

	for i, line := range file.Lines {
		if file.Ignored.Contains(i) {
			if recognizer.Recognizable(file.Lines, i) {
				annotated.Skips = append(annotated.Skips, skip(i, "ignored"))
			}
			continue // a clover:ignore control opts this line out
		}
		// A commented-out example (# - uses: …, # image: …) is documentation,
		// not a live field, so it is never a target - inference reads raw line
		// text and would otherwise match inside the comment.
		if syntax.IsComment(line) {
			if recognizer.Recognizable(file.Lines, i) {
				annotated.Skips = append(annotated.Skips, skip(i, "commented out"))
			}
			continue
		}
		// Recognize both matches the auto routes and runs the same offline
		// resolution checks lint does, so annotate never emits a directive lint
		// would reject: an incomplete reference, a resource that does not
		// build, or a version the rewriter cannot locate all skip with the
		// reason.
		inf, reason, ok := recognizer.Recognize(file.Lines, i)
		if !ok {
			continue
		}
		if reason != "" {
			annotated.Skips = append(annotated.Skips, skip(i, reason))
			continue
		}
		if inf.ID != "" && !inf.Follower() {
			if _, seen := paired[inf.ID]; seen {
				paired[inf.ID] = -1
			} else {
				paired[inf.ID] = i
			}
		}

		if loc, bound := existing[i]; bound {
			annotated.Annotated++
			// An existing annotation is only canonicalized under force, and
			// only when it is one clover owns: provider=auto or a redundant
			// explicit provider the line itself infers. A deliberate
			// non-inferable directive (provider=http, a find/replace, a tracked
			// ref) is left untouched - rewriting it to provider=auto would drop
			// keys it needs and break the marker.
			if !force || !forceEligible(loc.Directive, inf.Provider) {
				continue
			}
			if change, ok := rewrite(syntax, file.Lines[loc.Line], loc, inf); ok {
				idx := existingIndex[i]
				entries[idx] = effectiveOf(
					file, resolvedTarget(file, loc), canonicalDirective(loc.Directive, inf),
				)
				followers = append(followers, follower{len(annotated.Changes), idx})
				annotated.Changes = append(annotated.Changes, change)
			}
			continue
		}
		if governed.Contains(i) {
			continue
		}
		if change, ok := insert(syntax, i, line, inf); ok {
			entries = append(entries,
				effectiveOf(file, i, canonicalDirective(directive.Directive{}, inf)))
			followers = append(followers, follower{len(annotated.Changes), len(entries) - 1})
			annotated.Changes = append(annotated.Changes, change)
		} else {
			annotated.Skips = append(annotated.Skips, skip(i, "comment syntax unavailable"))
		}
	}

	for c := range annotated.Changes {
		change := &annotated.Changes[c]
		change.producerLine = -1
		if line, ok := paired[change.from]; ok && change.from != "" {
			change.producerLine = line
		}
	}

	publishers := map[string][]effectiveDirective{}
	for _, e := range entries {
		if id, _ := e.directive.Get(constant.DirectiveID); id != "" {
			publishers[id] = append(publishers[id], e)
		}
	}
	for _, f := range followers {
		if e := entries[f.entry]; e.provider == constant.ProviderFollow {
			change := &annotated.Changes[f.change]
			change.Resource, change.ResourceURL = followedResource(e, publishers)
		}
	}
	return annotated
}

// effectiveDirective is a directive as a run binds it: the provider it resolves
// to (follow for an omitted one) and its parameters, inferred ones included.
type effectiveDirective struct {
	provider  string
	directive directive.Directive
}

// resolvedTarget is the line loc's directive governs, or -1 when its target
// does not resolve - the line a run binds it to, where it still publishes its
// id.
func resolvedTarget(file scan.File, loc scan.Located) int {
	target, err := loc.Target(file.Lines)
	if err != nil {
		return -1
	}
	return target
}

// effectiveOf binds d to line target of file the way a run would.
func effectiveOf(file scan.File, target int, d directive.Directive) effectiveDirective {
	provider, d := pipeline.Effective(file, target, d)
	return effectiveDirective{provider: provider, directive: d}
}

// followedResource walks follower e's chain through publishers - the file's
// directives by the id each publishes - to the producer at its end, returning
// that producer's resource. It is empty for a broken or cyclic chain, and for a
// hop whose id several directives publish, which the claim pass or lint rejects
// and annotate must not guess between.
func followedResource(
	e effectiveDirective,
	publishers map[string][]effectiveDirective,
) (string, string) {
	seen := set.New[string]()
	for e.provider == constant.ProviderFollow {
		from, _ := e.directive.Get(constant.DirectiveFrom)
		if from == "" || seen.Contains(from) || len(publishers[from]) != 1 {
			return "", ""
		}
		seen.Add(from)
		e = publishers[from][0]
	}
	return resourceOf(e.provider, e.directive)
}

// skip builds a target-line diagnostic.
func skip(line int, reason string) AnnotateSkip {
	return AnnotateSkip{Line: line, Reason: reason}
}

// forceEligible reports whether an existing directive may be canonicalized
// under --force. Only an annotation clover would itself produce qualifies:
// provider=auto or an explicit provider equal to what the line infers, and
// never one carrying find/replace or track, which select a different rewriter
// and are deliberate choices a collapse to provider=auto would silently break.
func forceEligible(d directive.Directive, inferred string) bool {
	if d.Has(constant.DirectiveFind) ||
		d.Has(constant.DirectiveReplace) ||
		d.Has(constant.DirectiveTrack) {
		return false
	}
	p, _ := d.Get(constant.DirectiveProvider)
	return p == constant.ProviderAuto || p == inferred
}

// insert builds the fresh annotation for a recognized, unannotated line: a
// `@clover` comment indented to match the line. ok is false when the file's
// syntax exposes no comment delimiter.
func insert(syntax comment.Syntax, i int, line string, inf match.Inference) (AnnotateChange, bool) {
	body := directive.Render(canonicalDirective(directive.Directive{}, inf))
	comment, ok := syntax.Comment(leadingWhitespace(line), body)
	if !ok {
		return AnnotateChange{}, false
	}
	id, url := resourceFor(infer.Directive(inf))
	change := AnnotateChange{
		At:          i,
		Line:        comment,
		Provider:    inf.Provider,
		Resource:    id,
		ResourceURL: url,
		id:          inf.ID,
		from:        inf.From,
		bareLine:    bareAlternative(syntax, line, directive.Directive{}, inf),
	}
	return change, true
}

// bareAlternative renders the same annotation with the inferred id withheld:
// the line a producer's change falls back to when the claim pass finds its id
// taken. Pre-rendering it beside the preferred form keeps the pass a pure
// selection - no re-rendering, no re-parsing of comment text - so it cannot
// disagree with what the parallel phase would have written. Empty when the
// inference publishes no id, or when the fallback fails to render where the
// original did not.
func bareAlternative(
	syntax comment.Syntax,
	line string,
	d directive.Directive,
	inf match.Inference,
) string {
	if inf.ID == "" {
		return ""
	}
	inf.ID = ""
	body := directive.Render(canonicalDirective(d, inf))
	comment, ok := syntax.Comment(leadingWhitespace(line), body)
	if !ok {
		return ""
	}
	return comment
}

// resourceFor derives the tracked resource's id and upstream landing page from
// a directive, reusing the provider's [provider.Identifier] capability so the
// value matches what a run reports. It returns empty strings when the provider
// is unknown, the directive does not validate, or the provider names no
// resource.
func resourceFor(d directive.Directive) (string, string) {
	name, _ := d.Get(constant.DirectiveProvider)
	return resourceOf(name, d)
}

// resourceOf is [resourceFor] for a directive whose provider is resolved apart
// from its provider key - provider=auto bound to the provider its line infers.
func resourceOf(name string, d directive.Directive) (string, string) {
	prov, ok := provider.Get(name)
	if !ok {
		return "", ""
	}
	res, err := prov.Resource(d)
	if err != nil {
		return "", ""
	}
	idr, ok := prov.(provider.Identifier)
	if !ok {
		return "", ""
	}
	return idr.Identify(res)
}

// rewrite canonicalizes an existing directive comment into its minimal form,
// returning the rewritten line. ok is false when the comment cannot be
// re-rendered or the canonical form is identical to what is already there.
func rewrite(
	syntax comment.Syntax,
	line string,
	loc scan.Located,
	inf match.Inference,
) (AnnotateChange, bool) {
	body := directive.Render(canonicalDirective(loc.Directive, inf))
	rendered, ok := syntax.Render(line, body)
	if !ok || rendered == line {
		return AnnotateChange{}, false
	}
	id, url := resourceFor(infer.Directive(inf))
	change := AnnotateChange{
		At:          loc.Line,
		Line:        rendered,
		Provider:    inf.Provider,
		Resource:    id,
		ResourceURL: url,
		Existing:    true,
	}
	// A user-written id is the user's claim, not this change's: leadingPairs
	// already deferred to it, so only a freshly inferred id enters the claim
	// pass.
	if !loc.Directive.Has(constant.DirectiveID) {
		change.id = inf.ID
	}
	if !loc.Directive.Has(constant.DirectiveFrom) {
		change.from = inf.From
	}
	if change.id != "" {
		bare := inf
		bare.ID = ""
		if body := directive.Render(canonicalDirective(loc.Directive, bare)); body != "" {
			if fallback, ok := syntax.Render(line, body); ok {
				change.bareLine = fallback
			}
		}
	}
	return change, true
}

// canonicalDirective returns the minimal directive annotate writes for a
// recognized line: provider=auto first, then every key from the existing
// directive except the ones auto-detection supplies from the line itself (see
// [inferenceOwns]), kept in their original order. For a fresh insertion the
// input is empty, so the result is just provider=auto. Dropping the inference-
// owned keys is what lets force both shed a redundant explicit value and repair
// one that has drifted from its line, while every rule key survives.
func canonicalDirective(d directive.Directive, inf match.Inference) directive.Directive {
	pairs := leadingPairs(d, inf)
	for _, kv := range d.Pairs {
		if inferenceOwns(kv.Key, inf) {
			continue
		}
		pairs = append(pairs, kv)
	}
	return directive.Directive{Pairs: pairs}
}

// leadingPairs are the keys the canonical directive opens with: the follow edge
// for a line that projects another marker's value, else provider=auto plus the
// id a producer publishes under. Only a pairing supplies an id, so an ordinary
// recognized line still renders as the bare `@clover` shorthand.
//
// A key the existing directive already carries is left to it, so force
// canonicalizes around a user's own id or asset pattern rather than overwriting
// it with the inferred one.
func leadingPairs(d directive.Directive, inf match.Inference) []directive.KV {
	var pairs []directive.KV
	add := func(key, value string) {
		if value == "" || d.Has(key) {
			return
		}
		pairs = append(pairs, directive.KV{Key: key, Value: value})
	}
	if inf.Follower() {
		// No provider: an omitted one is what makes a marker a follower, and
		// provider=auto here would re-infer the line as one anyway.
		add(constant.DirectiveFrom, inf.From)
		add(constant.DirectiveValue, inf.Value)
		add(constant.DirectivePattern, inf.Pattern)
		return pairs
	}
	pairs = append(pairs, directive.KV{
		Key:   constant.DirectiveProvider,
		Value: constant.ProviderAuto,
	})
	add(constant.DirectiveID, inf.ID)
	return pairs
}

// inferenceOwns reports whether auto-detection supplies key for a line inf was
// inferred from, so force can drop it and let resolution re-derive it. The
// provider, repository, and registry are always inference's to supply; the host
// and product only when the line itself names one, so an explicit host pointing
// a reference at a self-managed instance survives the collapse.
func inferenceOwns(key string, inf match.Inference) bool {
	switch key {
	case constant.DirectiveProvider,
		constant.DirectiveRepository,
		constant.DirectiveRegistry,
		constant.DirectiveChart:
		return true
	case constant.DirectiveHost:
		return inf.Host != ""
	case constant.DirectiveProduct:
		return inf.Product != ""
	case constant.DirectiveSource:
		return inf.Source != ""
	case constant.RuleTagPrefix:
		return inf.TagPrefix != ""
	default:
		return false
	}
}

// applyAnnotations returns a copy of lines with each change applied. Insertions
// shift every line below them, so changes are applied highest index first: each
// splice then leaves the lower indices it has not reached still valid.
func applyAnnotations(lines []string, changes []AnnotateChange) []string {
	out := make([]string, len(lines))
	copy(out, lines)

	ordered := slices.Clone(changes)
	slices.SortFunc(ordered, func(a, b AnnotateChange) int { return cmp.Compare(b.At, a.At) })
	for _, c := range ordered {
		if c.Existing {
			out[c.At] = c.Line
			continue
		}
		out = slices.Insert(out, c.At, c.Line)
	}
	return out
}

// leadingWhitespace returns the run of spaces and tabs that indents line, so a
// synthesized comment aligns with the line it annotates.
func leadingWhitespace(line string) string {
	return line[:len(line)-len(strings.TrimLeft(line, " \t"))]
}

// sidecarEntry is one entry annotate would render into a sidecar: the directive
// and the 0-based target line it governs (used for reporting).
type sidecarEntry struct {
	directive directive.Directive
	target    int
}

// annotateSidecar proposes the sidecar for a comment-less JSON target. It
// enumerates the JSON's string leaves, keeps the ones that name a trackable
// reference and are not already governed, and renders each as an explicit
// directive (provider + repository, a jq locator, and a repository-anchored
// find so a later edit of the line fails loud rather than tracking the wrong
// source). Without force it appends only fresh entries, leaving an existing
// sidecar's bytes untouched; with force it re-derives the source keys of every
// reproducible entry too, repairing one that has drifted - preserving every
// other entry, locator, and comment. It returns nil when there is nothing to
// add or rewrite.
func annotateSidecar(file scan.File, force bool) (*AnnotateSidecar, []AnnotateSkip) {
	source := []byte(strings.Join(file.Lines, "\n"))
	leaves, err := sidecar.Leaves(source)
	if err != nil {
		return nil, []AnnotateSkip{{Line: -1, Reason: err.Error()}}
	}

	governed := set.New[int]()
	for _, loc := range file.Found {
		if loc.Sidecar {
			governed.Add(loc.Line)
		}
	}

	var fresh []sidecarEntry
	var skips []AnnotateSkip
	for _, leaf := range leaves {
		if leaf.Line >= len(file.Lines) {
			continue
		}
		if file.Ignored.Contains(leaf.Line) {
			if recognizedLeaf(leaf) {
				skips = append(skips, skip(leaf.Line, "ignored"))
			}
			continue
		}
		if governed.Contains(leaf.Line) {
			continue
		}
		d, reason, ok := recognizeLeaf(file.Lines[leaf.Line], leaf)
		if ok {
			fresh = append(fresh, sidecarEntry{directive: d, target: leaf.Line})
			governed.Add(
				leaf.Line,
			) // a line earns one entry; a second leaf on it would double-govern at lint
		} else if reason != "" {
			skips = append(skips, skip(leaf.Line, reason))
		}
	}

	path, data, found := loadSidecar(file.Path)
	if force && found {
		sidecar, reason := forceSidecar(file, leaves, fresh, path, data)
		if reason != "" {
			skips = append(skips, AnnotateSkip{Line: -1, Reason: reason, Sidecar: path})
		}
		return sidecar, skips
	}
	if len(fresh) == 0 {
		return nil, skips // idempotent: every recognized line already has an entry
	}
	sidecar, reason := appendSidecar(fresh, path, data, found)
	if reason != "" {
		skips = append(skips, AnnotateSkip{Line: -1, Reason: reason, Sidecar: path})
	}
	return sidecar, skips
}

// annotateTextSidecar proposes the sidecar for a non-JSON target whose
// directive cannot sit inline (a .python-version, .swift-version,
// .node-version, or rust-toolchain pin, or a SwiftPM manifest): each line
// auto-detection recognizes earns an entry carrying the inferred directive and
// a find locator. A whole-line pin is the version itself, so its find is the
// bare version placeholder - which also means a second recognized line would
// make every locator ambiguous, and such a file is skipped. A shape holding
// other version-shaped lines names its target with a more specific find (see
// [match.SidecarFind]).
func annotateTextSidecar(file scan.File) (*AnnotateSidecar, []AnnotateSkip) {
	governed := set.New[int]()
	for _, loc := range file.Found {
		if loc.Sidecar {
			governed.Add(loc.Line)
		}
	}

	find := versionPlaceholder
	if shape, ok := match.SidecarFind(file.Path); ok {
		find = shape
	}
	locator := sidecar.NewLocator(file.Lines)

	var fresh []sidecarEntry
	var skips []AnnotateSkip
	for i, line := range file.Lines {
		if governed.Contains(i) {
			continue
		}
		inf, ok := match.Infer(file.Path, file.Lines, i)
		if !ok {
			continue
		}
		if reason := inf.Missing(); reason != "" {
			skips = append(skips, skip(i, reason))
			continue
		}
		d := infer.Directive(inf)
		d.Pairs = append(d.Pairs, directive.KV{Key: constant.DirectiveFind, Value: find})
		if reason := sidecarUnresolvedReason(inf, d, line); reason != "" {
			skips = append(skips, skip(i, reason))
			continue
		}
		fresh = append(fresh, sidecarEntry{directive: d, target: i})
	}
	if len(fresh) > 1 {
		for _, e := range fresh {
			skips = append(
				skips,
				skip(e.target, "multiple trackable lines, so a find locator would be ambiguous"),
			)
		}
		return nil, skips
	}

	// A find is unambiguous only against the whole file, so an entry that
	// clears the count above can still collide with a line that is not
	// trackable at all: a manifest comment naming the very key the entry
	// tracks. Resolving each locator the way a run does keeps the contract that
	// annotate never writes an entry lint would reject.
	kept := fresh[:0]
	for _, e := range fresh {
		if reason := sidecarLocatorReason(locator, e.directive, e.target); reason != "" {
			skips = append(skips, skip(e.target, reason))
			continue
		}
		kept = append(kept, e)
	}
	fresh = kept

	path, data, found := loadSidecar(file.Path)
	generated, reason := appendSidecar(fresh, path, data, found)
	if reason != "" {
		skips = append(skips, AnnotateSkip{Line: -1, Reason: reason, Sidecar: path})
	}
	return generated, skips
}

// recognizeLeaf builds the explicit directive a JSON leaf earns, or reports ok
// false when the leaf names no trackable reference. It infers the source from
// the leaf (see [inferLeaf]), pairs the jq locator with a repository-anchored
// find, then validates exactly what run will do - the provider's resource
// builds and the find locates a version on the line - so a generated entry is
// one lint accepts.
func recognizeLeaf(line string, leaf sidecar.Leaf) (directive.Directive, string, bool) {
	inf, reason, ok := inferLeaf(leaf)
	if !ok {
		return directive.Directive{}, reason, false
	}
	d := explicitDirective(inf, leaf.JQ)
	if reason := sidecarUnresolvedReason(inf, d, line); reason != "" {
		return directive.Directive{}, reason, false
	}
	return d, "", true
}

// recognizedLeaf reports whether a JSON leaf looks like an annotate candidate
// before checking whether its line is opted out.
func recognizedLeaf(leaf sidecar.Leaf) bool {
	_, reason, ok := inferLeaf(leaf)
	return ok || reason != ""
}

// inferLeaf resolves the provider and parameters a JSON leaf names by feeding
// [match.Infer] a synthesized YAML line (the form the image:/uses: auto-routes
// read). Object leaves use their real key; array leaves have no key, so only a
// tag- or digest-shaped value is tried as an image reference.
func inferLeaf(leaf sidecar.Leaf) (match.Inference, string, bool) {
	syntheticLine, ok := inferenceLine(leaf)
	if !ok {
		return match.Inference{}, "", false
	}
	inf, ok := syntheticInferenceTable.Infer([]string{syntheticLine}, 0)
	if !ok {
		return match.Inference{}, "", false
	}
	if reason := inf.Missing(); reason != "" {
		return match.Inference{}, reason, false
	}
	return inf, "", true
}

func inferenceLine(leaf sidecar.Leaf) (string, bool) {
	if leaf.Key != "" {
		return " " + leaf.Key + ": " + leaf.Value, true
	}
	if !strings.Contains(leaf.Value, ":") &&
		!strings.Contains(leaf.Value, constant.DockerDigestMarker) {
		return "", false
	}
	return " image: " + leaf.Value, true
}

// sourceKeyPairs builds the source-identifying key prefix every annotation
// carries: the provider, the registry and host when inferred, and the
// repository.
func sourceKeyPairs(inf match.Inference) []directive.KV {
	pairs := []directive.KV{{Key: constant.DirectiveProvider, Value: inf.Provider}}
	if inf.Registry != "" {
		pairs = append(pairs, directive.KV{Key: constant.DirectiveRegistry, Value: inf.Registry})
	}
	if inf.Host != "" {
		pairs = append(pairs, directive.KV{Key: constant.DirectiveHost, Value: inf.Host})
	}
	pairs = append(pairs, directive.KV{Key: constant.DirectiveRepository, Value: inf.Repository})
	if inf.TagPrefix != "" {
		pairs = append(pairs, directive.KV{Key: constant.RuleTagPrefix, Value: inf.TagPrefix})
	}
	return pairs
}

// explicitDirective builds the sidecar entry for an inferred reference: the
// resolved provider and its parameters written explicitly (a sidecar entry has
// no line adjacency to re-infer from at bind time), the jq locator that pins it
// to its line, and - for a docker image - a repository-anchored find. The find
// both disambiguates the version where a registry port adds a second
// number-shaped token and makes drift loud: if the image is later changed, the
// find no longer matches and run errors instead of tracking the wrong
// repository. RenderYAML imposes canonical key order, so the field order here
// is immaterial.
func explicitDirective(inf match.Inference, jqExpr string) directive.Directive {
	pairs := sourceKeyPairs(inf)
	pairs = append(pairs, directive.KV{Key: constant.DirectiveJQ, Value: jqExpr})
	if inf.Provider == constant.ProviderDocker {
		pairs = append(pairs, directive.KV{Key: constant.DirectiveFind, Value: imageFind(inf)})
	}
	return directive.Directive{Pairs: pairs}
}

// imageFind builds the repository-anchored find for a docker image leaf:
// `<registry>/<repository>:<version>`, the form the image reference takes on
// the line, with the version as the placeholder the rewriter rewrites.
func imageFind(inf match.Inference) string {
	prefix := inf.Repository
	if inf.Registry != "" {
		prefix = inf.Registry + "/" + inf.Repository
	}
	return prefix + ":" + versionPlaceholder
}

// sidecarUnresolvedReason reports why a generated entry would not actually
// resolve, running the same offline checks lint and run perform. An empty
// reason means the entry is safe to emit.
func sidecarUnresolvedReason(inf match.Inference, d directive.Directive, line string) string {
	return infer.Unresolved(inf.Provider, d, line, func() (match.Rewriter, error) {
		return sidecarRewriter(inf, d, line)
	})
}

// sidecarLocatorReason reports why a generated entry's locator would not select
// the line it was built for, or "" when it lands exactly there. The locator is
// resolved with the same code a run uses, which is what keeps the contract that
// annotate never writes an entry lint would reject: a find is unambiguous only
// against the whole file, so a second line merely mentioning the tracked key -
// prose in a manifest, a duplicated pin - is caught here rather than at the
// next lint.
func sidecarLocatorReason(locator *sidecar.Locator, d directive.Directive, target int) string {
	line, err := locator.Locate(d)
	switch {
	case err != nil:
		return err.Error()
	case line != target:
		return "find locator selects another line, so it would track the wrong version"
	}
	return ""
}

// sidecarRewriter mirrors the run pipeline's generated-sidecar rewriter choice.
func sidecarRewriter(
	inf match.Inference,
	d directive.Directive,
	line string,
) (match.Rewriter, error) {
	if find, has := d.Get(constant.DirectiveFind); has {
		if inf.Provider == constant.ProviderDocker &&
			strings.Contains(line, constant.DockerDigestMarker) {
			return match.NewGuarded(find, match.NewDockerPin())
		}
		return match.NewFindReplace(find, "")
	}
	return match.For(match.Context{Line: line, Provider: inf.Provider}), nil
}

// appendSidecar lays the fresh entries after an existing sidecar's bytes (or
// writes a new document when none exists), preserving every existing entry and
// any comments verbatim - the default annotate contract never rewrites what is
// already there. A structurally broken existing sidecar (one that is not a YAML
// list) is left untouched, since appending to it would compound the corruption;
// lint owns that diagnostic.
func appendSidecar(
	fresh []sidecarEntry,
	path string,
	data []byte,
	found bool,
) (*AnnotateSidecar, string) {
	if len(fresh) == 0 {
		return nil, ""
	}
	if found {
		if _, err := sidecar.Entries(data); err != nil {
			return nil, err.Error() // not a valid list: leave the broken sidecar for lint to surface
		}
	}
	chunk, err := renderEntries(fresh)
	if err != nil {
		return nil, err.Error()
	}
	content := string(chunk)
	if found {
		prefix := string(data)
		if prefix != "" && !strings.HasSuffix(prefix, "\n") {
			prefix += "\n"
		}
		content = prefix + content
	} else {
		content = sidecarModeline() + content
	}
	return &AnnotateSidecar{Path: path, Content: content, Entries: entryChanges(fresh)}, ""
}

// forceSidecar repairs drift by round-tripping the existing sidecar's parsed
// tree: an entry whose line still names a recognized reference has its source
// keys re-derived (its locator and selection rules preserved), every other
// entry - and every comment - is kept verbatim, and the fresh entries are
// appended. A structurally broken existing sidecar (not a YAML list) is left
// untouched for lint, exactly as the non-force path - force repairs drift, it
// never clobbers. It returns nil when nothing drifted and nothing is new, so
// force stays a no-op on an already-correct sidecar.
func forceSidecar(
	file scan.File,
	leaves []sidecar.Leaf,
	fresh []sidecarEntry,
	path string,
	data []byte,
) (*AnnotateSidecar, string) {
	if _, err := sidecar.Entries(data); err != nil {
		return nil, err.Error() // not a valid list: leave the broken sidecar for lint, never clobber it under force
	}
	byLine := make(map[int]sidecar.Leaf, len(leaves))
	for _, leaf := range leaves {
		byLine[leaf.Line] = leaf
	}

	var updated []SidecarEntryChange
	refresh := func(line int, existing directive.Directive) (directive.Directive, bool) {
		leaf, ok := byLine[line]
		if !ok {
			return directive.Directive{}, false
		}
		inf, _, ok := inferLeaf(leaf)
		if !ok || !sourceDrifted(existing, inf) {
			return directive.Directive{}, false
		}
		id, url := resourceFor(infer.Directive(inf))
		updated = append(
			updated,
			SidecarEntryChange{
				Target:      line,
				Provider:    inf.Provider,
				Resource:    id,
				ResourceURL: url,
				Existing:    true,
			},
		)
		return refreshSource(existing, inf), true
	}

	directives := xslices.Map(fresh, func(e sidecarEntry) directive.Directive {
		return e.directive
	})
	content, err := sidecar.Refresh(data, file.Lines, providerKeys, refresh, directives)
	if err != nil || (len(updated) == 0 && len(fresh) == 0) {
		if err != nil {
			return nil, err.Error()
		}
		return nil, ""
	}

	changes := slices.Concat(updated, entryChanges(fresh))
	return &AnnotateSidecar{Path: path, Content: string(content), Entries: changes}, ""
}

// sourceDrifted reports whether an existing entry's source keys disagree with
// what the line now infers - the signal force should re-derive them. The host
// and product are compared only when the line infers one, mirroring
// [inferenceOwns]: an explicit value inference does not supply is deliberate,
// not drift.
func sourceDrifted(existing directive.Directive, inf match.Inference) bool {
	provider, _ := existing.Get(constant.DirectiveProvider)
	repository, _ := existing.Get(constant.DirectiveRepository)
	registry, _ := existing.Get(constant.DirectiveRegistry)
	host, _ := existing.Get(constant.DirectiveHost)
	product, _ := existing.Get(constant.DirectiveProduct)
	source, _ := existing.Get(constant.DirectiveSource)
	tagPrefix, _ := existing.Get(constant.RuleTagPrefix)
	return provider != inf.Provider || repository != inf.Repository ||
		registry != inf.Registry ||
		(inf.Host != "" && host != inf.Host) ||
		(inf.Product != "" && product != inf.Product) ||
		(inf.Source != "" && source != inf.Source) ||
		(inf.TagPrefix != "" && tagPrefix != inf.TagPrefix)
}

// refreshSource re-derives an entry's source keys from the line while
// preserving its locator and selection rules: the provider, repository, and
// registry are replaced, every other key (the jq/find locator, constraint,
// include, ...) is kept in its written order. The locator is preserved
// deliberately - it still resolves to the line, so only the drifted source
// needs repair.
func refreshSource(existing directive.Directive, inf match.Inference) directive.Directive {
	pairs := sourceKeyPairs(inf)
	for _, kv := range existing.Pairs {
		if inferenceOwns(kv.Key, inf) {
			continue // re-derived above
		}
		pairs = append(pairs, kv) // keep the locator and every selection rule
	}
	return directive.Directive{Pairs: pairs}
}

// renderEntries serializes sidecar entries to canonical YAML list bytes.
func renderEntries(entries []sidecarEntry) ([]byte, error) {
	directives := xslices.Map(entries, func(e sidecarEntry) directive.Directive {
		return e.directive
	})
	return sidecar.Render(directives, providerKeys)
}

// entryChanges builds a fresh-entry change record per entry.
func entryChanges(entries []sidecarEntry) []SidecarEntryChange {
	changes := xslices.Map(entries, func(e sidecarEntry) SidecarEntryChange {
		provider, _ := e.directive.Get(constant.DirectiveProvider)
		id, url := resourceFor(e.directive)
		return SidecarEntryChange{
			Target:      e.target,
			Provider:    provider,
			Resource:    id,
			ResourceURL: url,
			Existing:    false,
		}
	})
	return changes
}

// loadSidecar finds the sidecar governing target: the first existing candidate
// name (.yaml before .yml) with its bytes, or - when none exists - the
// preferred .yaml name with found false, the path a fresh sidecar is created
// at.
func loadSidecar(target string) (string, []byte, bool) {
	names := sidecar.Names(target)
	for _, name := range names {
		if data, err := os.ReadFile(name); err == nil {
			return name, data, true
		}
	}
	return names[0], nil, false
}
