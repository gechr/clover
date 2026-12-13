package match

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/gechr/clover/internal/constant"
	"github.com/gechr/clover/internal/model"
	"github.com/gechr/clover/internal/pattern"
	"github.com/gechr/clover/internal/version"
)

// init asserts the built-in route table's two structural invariants: every
// route glob compiles, the guarantee matchPath relies on (every glob constant
// in this file appears as a route guard, so checking the table covers them
// all), and a route that dispatches a provider also carries an inference.
//
// The second is the one a new route is liable to break. A provider-bearing
// route with no infer compiles cleanly and dispatches correctly for an explicit
// provider, but [Table.Infer] skips it, so the shape silently stops being
// auto-detected - a failure with no error to trace.
//
// It deliberately does not hold in reverse. A route with an inference but no
// provider guard is detection-only, which is what a shape whose provider is not
// fixed needs: a pre-commit rev resolves to whichever forge its repo: URL
// names, so no single provider could guard it. Such a route constrains nothing
// extra in [For], and the rewriter it dispatches is reached through the guards
// it does declare. It also enforces the table's two positional invariants,
// which were previously carried by comments. A property that holds only because
// of where a route sits is invisible to any test of that route alone, and a
// comment describing it expires the moment someone inserts above it - which is
// how a follower's dispatch came to be shadowed by a route added far away.
func init() {
	seenUnvalued, seenCatchAll := false, false
	for _, r := range routes {
		if r.when.path != "" && !doublestar.ValidatePattern(r.when.path) {
			panic(fmt.Sprintf("match: invalid built-in route glob %q", r.when.path))
		}
		if r.when.provider != "" && r.infer == nil {
			panic(fmt.Sprintf(
				"match: route dispatching provider %q has no inference, so the shape "+
					"it matches would silently stop being auto-detected",
				r.when.provider,
			))
		}

		// A follower is identified only by its value, so any route above one
		// can shadow it by matching the follower's own target line. Keeping
		// every value-gated route first makes that impossible rather than
		// unlikely.
		if r.when.value == "" {
			seenUnvalued = true
		} else if seenUnvalued {
			panic(fmt.Sprintf(
				"match: the value=%q route must precede every route that does not "+
					"gate on a value, or a follower's target line can be claimed "+
					"by one of them",
				r.when.value,
			))
		}

		// The catch-all matches everything, so anything after it is
		// unreachable - dead code that looks live.
		if seenCatchAll {
			panic("match: a route follows the empty-condition catch-all, so it can never match")
		}
		seenCatchAll = r.when == conditions{}
	}
	if !seenCatchAll {
		panic("match: the route table must end with the empty-condition catch-all")
	}
}

// Rewriter locates the version a target line carries. Implementations range
// from the shape-based [Smart] rewriter to format-specific ones. Locate is
// offline and pure, so lint runs it to validate a marker without resolving
// anything; the [Location] it returns renders the line once a candidate is
// resolved.
type Rewriter interface {
	// Locate extracts the version currently on the line, erroring when the
	// rewriter cannot act on it (no target, ambiguous, or malformed).
	Locate(line string) (Location, error)
}

// Location is what a Rewriter found on a target line: the common anchors the
// pipeline reads (Current, Semver, NeedsDigest) plus the ability to render
// itself for a resolved candidate. Each rewriter returns its own
// implementation, so the renderer-specific state (spans, captures) stays
// private to the rewriter that produced it rather than piling into a shared
// struct.
type Location interface {
	// Current is the version text currently on the line, recorded as the old
	// value.
	Current() string
	// Semver is the parsed core of the current version, nil when unparseable.
	// It anchors selection.
	Semver() *version.Version
	// NeedsDigest reports whether rendering will rewrite a content digest, so
	// the pipeline knows to resolve one for the candidate.
	NeedsDigest() bool
	// Render rewrites the line for the resolved candidate, returning the new
	// line and whether it changed. It errors rather than reporting a silent
	// no-op when the candidate lacks a field it needs or the located span no
	// longer fits.
	Render(line string, candidate model.Candidate) (string, bool, error)
}

// SecurePin is the optional capability of a [Location] whose target pins a
// secure value beside the version - an action commit SHA or an image content
// digest. Pinned reports the value currently on the line, so a run can
// cross-check it against the value the resolved tag reports and catch a
// committed pin that no longer matches upstream.
type SecurePin interface {
	Pinned() string
}

// Renderer is the optional capability of a [Location] that can report the exact
// version text it will write for a candidate, which may differ from the
// candidate's raw version once restyled (a stripped variant, a re-precisioned
// or re-prefixed core). The pipeline resolves a digest for this text rather
// than the raw candidate, so a pinned image's digest always describes the tag
// written. It also marks the target as restyling, so selection drops any
// candidate that is not version-shaped (see [Shaped]) - restyling cannot write
// one faithfully.
type Renderer interface {
	Rendered(candidate model.Candidate) string
}

// anchored carries the Current/Semver anchors every Location exposes; a
// concrete located embeds it, adds its own spans, and overrides Render (and
// NeedsDigest when it rewrites a digest).
type anchored struct {
	raw    string
	semver *version.Version
}

func (a anchored) Current() string          { return a.raw }
func (a anchored) Semver() *version.Version { return a.semver }
func (a anchored) NeedsDigest() bool        { return false }

// Context is what the dispatch table routes on: the file, the target line, the
// marker's provider, and the follower value kind.
type Context struct {
	Path     string
	Line     string
	Provider string
	Value    string
}

// conditions guards a route; every set field must match (AND). path uses a
// doublestar (**-aware) glob - the right dialect for file paths, where ** spans
// directories - while lineMatch reuses the token pattern engine for the target
// line's content. Both are optional; an empty field matches any.
type conditions struct {
	path      string
	lineMatch *pattern.Pattern
	provider  string
	value     string
}

func (c conditions) match(ctx Context) bool {
	switch {
	case c.path != "" && !matchPath(c.path, ctx.Path):
		return false
	case c.lineMatch != nil && !c.lineMatch.Matches(ctx.Line):
		return false
	case c.provider != "" && c.provider != ctx.Provider:
		return false
	case c.value != "" && c.value != ctx.Value:
		return false
	default:
		return true
	}
}

// matchPath reports whether path matches the doublestar glob. Only the built-in
// globs reach it, each validated once at init, so the per-call validation is
// skipped.
func matchPath(glob, path string) bool {
	return doublestar.MatchUnvalidated(glob, path)
}

// route pairs a guard with the rewriter to use when it matches, and with the
// inference that reads the shape's provider parameters. A route with no infer
// names no provider to auto-detect: the smart catch-all and the follower routes
// are dispatch-only, reached by an explicit provider or value rather than by
// recognizing a shape.
type route struct {
	when     conditions
	infer    inferFunc
	rewriter Rewriter
}

// miseGlob matches the mise configuration files whose [tools] entries pin the
// versions the mise routes recognize: mise.toml and .mise.toml, their .local
// and environment variants (mise.local.toml, mise.<env>.toml), the directory
// forms (mise/config.toml, .mise/config.toml, .config/mise/config.toml,
// .config/mise.toml), and .config/mise/conf.d fragments.
const miseGlob = "**/{{.mise,mise}{,.*}.toml,{.mise,mise}/config.toml,.config/mise/conf.d/*.toml}"

// toolVersionsGlob matches asdf's .tool-versions files, which mise reads with
// the same tool names as its own configuration.
const toolVersionsGlob = "**/.tool-versions"

// dockerfileGlob matches both the prefix naming convention (Dockerfile,
// Dockerfile.dev, Containerfile) and the suffix convention (app.Dockerfile).
const dockerfileGlob = "**/{Dockerfile,Containerfile,*.Dockerfile,*.Containerfile}*"

// MiseFile reports whether path is a file mise reads tool pins from (its own
// configuration or asdf's .tool-versions), where a bare single-number pin (node
// = "24") means major precision rather than a calendar tag, so selection may
// relax its scheme guard.
func MiseFile(path string) bool {
	return matchPath(miseGlob, path) || matchPath(toolVersionsGlob, path)
}

// goGlob matches Go module and workspace files, whose go and toolchain
// directives share a syntax and both pin the toolchain.
const goGlob = "**/go.{mod,work}"

// pythonVersionGlob matches pyenv's .python-version files, whose whole line is
// the pinned interpreter version. The file has no comment syntax, so a marker
// for it lives in a sidecar or is synthesized by run --infer.
const pythonVersionGlob = "**/.python-version"

// PythonVersionFile reports whether path is a pyenv .python-version file, the
// comment-less plain-text target annotate proposes a sidecar for.
func PythonVersionFile(path string) bool {
	return matchPath(pythonVersionGlob, path)
}

// swiftVersionGlob matches swiftly's .swift-version files, whose whole line is
// the pinned toolchain version. The file has no comment syntax, so a marker for
// it lives in a sidecar or is synthesized by run --infer.
const swiftVersionGlob = "**/.swift-version"

// SwiftVersionFile reports whether path is a swiftly .swift-version file, the
// comment-less plain-text target annotate proposes a sidecar for.
func SwiftVersionFile(path string) bool {
	return matchPath(swiftVersionGlob, path)
}

// packageSwiftGlob matches a SwiftPM manifest, whose swift-tools-version
// declaration floors the toolchain the package builds with. The exact base name
// is deliberate: a version-specific Package@swift-5.9.swift exists to serve an
// older toolchain, so bumping its declaration defeats the manifest's purpose.
const packageSwiftGlob = "**/Package.swift"

// PackageSwiftFile reports whether path is a SwiftPM manifest. The declaration
// has to stay at the top of the file - SwiftPM below 6.0 rejects one that is
// not the first line - so a directive comment cannot sit above it and annotate
// proposes a sidecar instead.
func PackageSwiftFile(path string) bool {
	return matchPath(packageSwiftGlob, path)
}

// CommentPin reports whether path's tracked shape is itself a comment. The
// --infer scan otherwise skips a wholly commented line, since a version inside
// one is a commented-out field or prose rather than a live pin; a SwiftPM
// manifest declares its tools version in a comment, so the route table - which
// claims that one line and nothing else in the file - is the gate instead.
func CommentPin(path string) bool {
	return PackageSwiftFile(path)
}

// packageSwiftLabel matches a manifest's tools-version key up to the version it
// declares: case-folded as SwiftPM folds it, and tolerant of the optional
// spaces it accepts around the colon.
const packageSwiftLabel = `(?i)^\s*\/\/\s*swift-tools-version\s*:\s*`

// packageSwiftDeclaration matches the declaration line, shared by the route
// that claims it and the inference that keeps to the topmost one.
var packageSwiftDeclaration = mustPattern("/" + packageSwiftLabel + `\d/`)

// inferToolsVersion claims a manifest's tools-version declaration, which is the
// topmost one: SwiftPM reads the declaration at the top of the file, so a later
// line spelling the same key is prose about the pin rather than the pin itself.
func inferToolsVersion(s subject) Inference {
	for i := range s.target {
		if packageSwiftDeclaration.Matches(s.lines[i]) {
			return Inference{}
		}
	}
	return Inference{Provider: constant.ProviderSwift}
}

// packageSwiftFind anchors a generated sidecar entry on the tools-version
// declaration, since a manifest pins its dependencies by version too and the
// bare placeholder the whole-line pins use would match more than one line.
//
// It is a regex rather than a glob because the label is case-insensitive
// upstream while a glob compiles to a case-sensitive matcher: a mixed-case
// declaration the route claims would otherwise be one annotate could recognize
// and never locate. Capture group 1 is the version, which the rewriter restyles
// in place, so the line keeps the precision it is written with.
const packageSwiftFind = "/" + packageSwiftLabel + `(\d+(?:\.\d+){0,2})/`

// SidecarFind reports the find locator a generated sidecar entry for path must
// name its target line with, and false when the target holds no version-shaped
// line other than the tracked one, so the bare <version> placeholder suffices.
func SidecarFind(path string) (string, bool) {
	if PackageSwiftFile(path) {
		return packageSwiftFind, true
	}
	return "", false
}

// nodeVersionGlob matches the .node-version and .nvmrc files whose whole line
// is the pinned runtime version. Neither has a comment syntax, so a marker for
// one lives in a sidecar or is synthesized by run --infer.
const nodeVersionGlob = "**/{.node-version,.nvmrc}"

// NodeVersionFile reports whether path is a .node-version or .nvmrc file, the
// comment-less plain-text target annotate proposes a sidecar for.
func NodeVersionFile(path string) bool {
	return matchPath(nodeVersionGlob, path)
}

// pyprojectGlob matches Python project files, whose target-version key pins the
// interpreter a tool targets.
const pyprojectGlob = "**/pyproject.toml"

// rustToolchainGlob matches rust-toolchain.toml files, whose channel key pins
// the toolchain.
const rustToolchainGlob = "**/rust-toolchain.toml"

// rustToolchainBareGlob matches the legacy bare rust-toolchain file, whose
// whole line is the pinned toolchain version. It holds only the version itself,
// with no room for a comment, so a marker for it lives in a sidecar or is
// synthesized by run --infer.
const rustToolchainBareGlob = "**/rust-toolchain"

// RustToolchainFile reports whether path is a legacy bare rust-toolchain file,
// the comment-less plain-text target annotate proposes a sidecar for.
func RustToolchainFile(path string) bool {
	return matchPath(rustToolchainBareGlob, path)
}

// cargoGlob matches Cargo manifests, whose rust-version key floors the
// toolchain a crate requires.
const cargoGlob = "**/Cargo.toml"

// helmChartGlob matches a Helm chart's Chart.yaml, whose dependencies entries
// each pin a subchart across sibling name, repository, and version fields.
const helmChartGlob = "**/Chart.yaml"

// workflowGlob matches any YAML document, the scope of the setup-action version
// inputs. It is not narrowed to .github/workflows: a composite action's
// action.yml passes the same inputs to the same actions, and a reusable
// workflow may live anywhere a caller references it.
const workflowGlob = "**/*.{yml,yaml}"

// preCommitGlob matches a pre-commit configuration, whose repos entries each
// pin a hook repository across sibling repo and rev fields. Only the default
// filename is matched: pre-commit reads any file passed to --config, but a rev:
// elsewhere in a repository is not a hook pin.
const preCommitGlob = "**/.pre-commit-config.{yaml,yml}"

// terraformGlob matches Terraform configuration files, whose required_version
// constraint pins the toolchain.
const terraformGlob = "**/*.tf"

// tofuGlob matches OpenTofu configuration files. The .tofu extension is the one
// unambiguous OpenTofu signal, since .tf contents are identical for both
// toolchains.
const tofuGlob = "**/*.tofu"

// hashicorpProducts are the mise tool names that double as HashiCorp product
// slugs on releases.hashicorp.com, alternated into the mise route's pattern.
var hashicorpProducts = []string{
	"boundary",
	"consul",
	"nomad",
	"packer",
	"terraform",
	"vagrant",
	"vault",
	"waypoint",
}

// routes is the ordered, first-match-wins dispatch table. Smart is the
// empty-condition catch-all and must stay last. It is a curated built-in list,
// not user configuration (yet).
var routes = []route{
	{
		// A follower projecting a commit or sha256 onto its own line; the hash
		// rewriter swaps the existing hex token.
		//
		// The followers dispatch first, and that ordering is the guard. A
		// follower is identified by its value, which no other route conditions
		// on, so nothing below can be shadowed by putting them here - while a
		// follower placed lower is shadowed by any route whose guards its
		// context happens to satisfy. That is not hypothetical: a
		// detection-only route matching a bare hex token in the same file would
		// claim a follower's own target line. Auto-detection is unaffected
		// either way, since [Table.Infer] skips routes carrying no inference.
		when:     conditions{value: constant.ValueCommit},
		rewriter: NewCommitHash(),
	},
	{
		when:     conditions{value: constant.ValueSha256},
		rewriter: NewHash(),
	},
	{
		// A digest-pinned workflow container job: uses:
		// docker://img:tag@sha256:… . The docker:// scheme marks the reference
		// as an image, so it must precede the action uses: routes.
		when: conditions{
			path: "**/*.{yml,yaml}",
			lineMatch: mustPattern(
				"* uses: *" + dockerScheme + "*" + constant.DockerDigestMarker + "*",
			),
			provider: constant.ProviderDocker,
		},
		infer:    inferImage,
		rewriter: NewDockerPin(),
	},
	{
		// A tag-only workflow container job: uses: docker://img:tag.
		when: conditions{
			path:      "**/*.{yml,yaml}",
			lineMatch: mustPattern("* uses: *" + dockerScheme + "*"),
			provider:  constant.ProviderDocker,
		},
		infer:    inferImage,
		rewriter: NewDockerTag(),
	},
	{
		// A SHA-pinned GitHub Actions reference: uses: owner/repo@<40-hex> #
		// vX.Y.Z, updated SHA + version comment in lockstep. Scoped to YAML,
		// the only place a real uses: lives, so annotate never fires on an
		// example in Markdown prose. The whitespace around uses: anchors it to
		// a list key, not a substring like reuses:.
		when: conditions{
			path:      "**/*.{yml,yaml}",
			lineMatch: mustPattern(`/\s+uses:\s+.+@[0-9a-fA-F]{40}\b/`),
			provider:  constant.ProviderGithub,
		},
		infer:    inferAction,
		rewriter: NewActionPin(),
	},
	{
		// A tag-pinned GitHub Actions reference: uses: owner/repo@vX.Y.Z. The
		// action-tag rewriter converts it to the secure pin format (@<sha> with
		// a # version comment) rather than bumping the tag in place - clover is
		// secure by default. Must follow the SHA-pinned route, which claims the
		// pins whose version lives in the trailing comment.
		when: conditions{
			path:      "**/*.{yml,yaml}",
			lineMatch: mustPattern(`/\s+uses:\s+\S+@v?\d/`),
			provider:  constant.ProviderGithub,
		},
		infer:    inferAction,
		rewriter: NewActionTag(),
	},
	{
		// A digest-pinned Dockerfile FROM; the @sha256 makes it a secure pin,
		// so the docker-pin rewriter updates tag and digest together. Must
		// precede the tag-only FROM route.
		when: conditions{
			path:      dockerfileGlob,
			lineMatch: mustPattern("FROM *" + constant.DockerDigestMarker + "*"),
			provider:  constant.ProviderDocker,
		},
		infer:    inferImage,
		rewriter: NewDockerPin(),
	},
	{
		// A digest-pinned compose/Kubernetes image: mapping.
		when: conditions{
			path:      "**/*.{yml,yaml}",
			lineMatch: mustPattern("* image: *" + constant.DockerDigestMarker + "*"),
			provider:  constant.ProviderDocker,
		},
		infer:    inferImage,
		rewriter: NewDockerPin(),
	},
	{
		// A tag-only Dockerfile FROM instruction; the docker-tag rewriter
		// anchors on the image reference so a registry :port or account id is
		// never mistaken for the version.
		when: conditions{
			path:      dockerfileGlob,
			lineMatch: mustPattern("FROM *"),
			provider:  constant.ProviderDocker,
		},
		infer:    inferImage,
		rewriter: NewDockerTag(),
	},
	{
		// A tag-only compose/Kubernetes image: mapping. The leading and
		// trailing spaces in the pattern avoid matching keys like customimage:.
		when: conditions{
			path:      "**/*.{yml,yaml}",
			lineMatch: mustPattern("* image: *"),
			provider:  constant.ProviderDocker,
		},
		infer:    inferImage,
		rewriter: NewDockerTag(),
	},
	{
		// A GitLab CI/CD component include: component:
		// <host>/<project>/<name>@<version>. The version is the only
		// version-shaped token on the line, so the smart rewriter bumps it in
		// place.
		when: conditions{
			path:      "**/*.{yml,yaml}",
			lineMatch: mustPattern("* component: *@*"),
			provider:  constant.ProviderGitlab,
		},
		infer:    inferComponent,
		rewriter: NewSmart(),
	},
	{
		// The frozen form `pre-commit autoupdate --freeze` writes: the rev is a
		// commit SHA and its tag lives in a trailing comment. It is the secure
		// spelling of the pin below - immutable where a tag can be moved - so
		// it is matched first and rewritten as a unit, SHA and comment
		// together.
		//
		// Rewriting one needs the commit a resolved tag points at, which only
		// the github provider supplies, so the inference declines any other
		// forge - annotating a marker that could never resolve is the alarm
		// nobody can act on. An explicitly annotated frozen rev elsewhere still
		// fails loudly at render, naming the missing commit, since that noise
		// was opted into.
		when: conditions{
			path:      preCommitGlob,
			lineMatch: mustPattern(`/^\s*rev\s*:\s*["']?[0-9a-fA-F]{40}\b/`),
		},
		infer:    inferFrozenRev,
		rewriter: NewPreCommitPin(),
	},
	{
		// A pre-commit hook repository's pin, e.g. `rev: v5.0.0`. The forge is
		// whichever the entry's sibling repo: URL names, so the route declares
		// no provider and leaves that to its inference.
		//
		// The pattern requires a dotted numeric rev, so a commit SHA - which
		// holds no dot - can never match. The frozen route above claims those
		// first, and this exclusion is the standing guard behind it: were a
		// frozen rev to reach the smart rewriter, the comment's version would
		// be the line's only version-shaped token, so it would be bumped alone
		// and the SHA - the part that actually selects the code - left behind.
		when: conditions{
			path:      preCommitGlob,
			lineMatch: mustPattern(`/^\s*rev\s*:\s*["']?v?\d+(\.\d+)+/`),
		},
		infer:    inferPreCommitRev,
		rewriter: NewSmart(),
	},
	{
		// The version input of a toolchain setup action: `go-version: '1.24.0'`
		// under actions/setup-go. The input name alone identifies the
		// toolchain - no action is so widely mirrored that another meaning is
		// plausible - so the enclosing step's uses: is not consulted. That also
		// lets the same pin resolve where it is written as a workflow-level
		// env: value or a CI variable, which is the same fact spelled
		// elsewhere.
		when: conditions{
			path:      workflowGlob,
			lineMatch: setupInput("go-version"),
			provider:  constant.ProviderGo,
		},
		infer:    refuseInMatrix(provides(constant.ProviderGo)),
		rewriter: NewSmart(),
	},
	{
		// actions/setup-node. A bare major (node-version: 22) is the common
		// spelling and resolves through the node provider's BareMajorer.
		when: conditions{
			path:      workflowGlob,
			lineMatch: setupInput("node-version"),
			provider:  constant.ProviderNode,
		},
		infer:    refuseInMatrix(provides(constant.ProviderNode)),
		rewriter: NewSmart(),
	},
	{
		// actions/setup-python.
		when: conditions{
			path:      workflowGlob,
			lineMatch: setupInput("python-version"),
			provider:  constant.ProviderPython,
		},
		infer:    refuseInMatrix(provides(constant.ProviderPython)),
		rewriter: NewSmart(),
	},
	{
		// swift-actions/setup-swift.
		when: conditions{
			path:      workflowGlob,
			lineMatch: setupInput("swift-version"),
			provider:  constant.ProviderSwift,
		},
		infer:    refuseInMatrix(provides(constant.ProviderSwift)),
		rewriter: NewSmart(),
	},
	{
		// hashicorp/setup-terraform, whose input is underscored rather than
		// hyphenated. The product is terraform itself, as for a
		// required_version constraint.
		when: conditions{
			path:      workflowGlob,
			lineMatch: setupInput("terraform_version"),
			provider:  constant.ProviderHashicorp,
		},
		infer:    refuseInMatrix(inferTerraformToolchain),
		rewriter: NewSmart(),
	},
	{
		// A Dockerfile build argument naming a tool: ARG GO_VERSION=1.24.0, or
		// the same as an ENV in either the = or the legacy space-separated
		// spelling. The tool the name places decides the provider, so the route
		// declares none and leaves that to its inference, which declines a name
		// it cannot place.
		when: conditions{
			path: dockerfileGlob,
			lineMatch: mustPattern(
				`/^\s*(ARG|ENV)\s+[A-Z][A-Z0-9_]*_VERSION\s*[=\s]\s*["']?v?\d/`,
			),
		},
		infer:    inferVersionVariable,
		rewriter: NewSmart(),
	},
	{
		// The same variable as a YAML mapping value: a workflow env: entry or a
		// GitLab CI variables: entry. Nested only, so a top-level key is not
		// read as a variable, and refused inside a matrix like any other pin
		// there.
		when: conditions{
			path:      workflowGlob,
			lineMatch: mustPattern(`/^\s+[A-Z][A-Z0-9_]*_VERSION\s*:\s*["']?v?\d/`),
		},
		infer:    refuseInMatrix(inferVersionVariable),
		rewriter: NewSmart(),
	},
	{
		// The checksum variable beside one of those: ARG GO_SHA256=<64 hex>, in
		// any of the suffix spellings. The value is what the route gates on, so
		// a name-shaped guess never reaches a line holding something else, and
		// the inference pairs the line with the sibling version variable it
		// follows.
		//
		// The rewriter is Smart, not Hash, even though the line holds a hash.
		// Every legitimate path here carries value=sha256 and is claimed by the
		// follower routes at the top of this table, and [Table.Infer] never
		// reads the rewriter at all - so the only marker this field decides is
		// an explicit provider pointed at a sum line, which is always a
		// mistake. Smart locating nothing there is the point: Hash would locate
		// the hex and splice the resolved version over it, turning that mistake
		// into a silently corrupted pin.
		when: conditions{
			path: dockerfileGlob,
			lineMatch: mustPattern(
				`/^\s*(ARG|ENV)\s+[A-Z][A-Z0-9_]*?_` + checksumVarSuffixes +
					`\s*[=\s]\s*["']?` + sha256Hex + `\b/`,
			),
		},
		infer:    inferChecksumVariable,
		rewriter: NewSmart(),
	},
	{
		// The same variable as a YAML mapping value, nested like the version
		// half.
		when: conditions{
			path: workflowGlob,
			lineMatch: mustPattern(
				`/^\s+[A-Z][A-Z0-9_]*?_` + checksumVarSuffixes +
					`\s*:\s*["']?` + sha256Hex + `\b/`,
			),
		},
		infer:    refuseInMatrix(inferChecksumVariable),
		rewriter: NewSmart(),
	},
	{
		// A mise tool pinning a HashiCorp product: terraform = "1.9.8". The
		// tool name doubles as the product slug on releases.hashicorp.com.
		when: conditions{
			path: miseGlob,
			lineMatch: mustPattern(
				`/^\s*"?(` + strings.Join(hashicorpProducts, "|") + `)"?\s*=\s*"/`,
			),
			provider: constant.ProviderHashicorp,
		},
		infer:    inferMiseHashicorp(miseKey),
		rewriter: NewSmart(),
	},
	{
		// The same HashiCorp product pinned in .tool-versions: terraform 1.9.8.
		when: conditions{
			path: toolVersionsGlob,
			lineMatch: mustPattern(
				`/^\s*(` + strings.Join(hashicorpProducts, "|") + `)\s+\S/`,
			),
			provider: constant.ProviderHashicorp,
		},
		infer:    inferMiseHashicorp(toolVersionsKey),
		rewriter: NewSmart(),
	},
	{
		// A mise Node.js runtime pin: node = "24.18.0". nodejs is mise's
		// builtin alias for the asdf plugin name.
		when: conditions{
			path:      miseGlob,
			lineMatch: mustPattern(`/^\s*"?(node|nodejs)"?\s*=\s*"/`),
			provider:  constant.ProviderNode,
		},
		infer:    provides(constant.ProviderNode),
		rewriter: NewSmart(),
	},
	{
		// The same runtime pinned in .tool-versions: nodejs 24.18.0.
		when: conditions{
			path:      toolVersionsGlob,
			lineMatch: mustPattern(`/^\s*(node|nodejs)\s+\S/`),
			provider:  constant.ProviderNode,
		},
		infer:    provides(constant.ProviderNode),
		rewriter: NewSmart(),
	},
	{
		// A .node-version or .nvmrc pin: the whole line is the version
		// (24.18.0, v24.18.0). Only a bare numeric pin routes - an alias
		// (lts/*, node, stable) carries no version on the line to track.
		when: conditions{
			path:      nodeVersionGlob,
			lineMatch: mustPattern(`/^v?\d+(\.\d+)*\s*$/`),
			provider:  constant.ProviderNode,
		},
		infer:    provides(constant.ProviderNode),
		rewriter: NewSmart(),
	},
	{
		// A mise Go toolchain pin: go = "1.26.5". The go provider resolves it
		// from go.dev, so this precedes the general GitHub-tool route that
		// would otherwise claim it. golang is mise's builtin alias for the asdf
		// plugin name.
		when: conditions{
			path:      miseGlob,
			lineMatch: mustPattern(`/^\s*"?(go|golang)"?\s*=\s*"/`),
			provider:  constant.ProviderGo,
		},
		infer:    provides(constant.ProviderGo),
		rewriter: NewSmart(),
	},
	{
		// The same toolchain pinned in .tool-versions: golang 1.26.5.
		when: conditions{
			path:      toolVersionsGlob,
			lineMatch: mustPattern(`/^\s*(go|golang)\s+\S/`),
			provider:  constant.ProviderGo,
		},
		infer:    provides(constant.ProviderGo),
		rewriter: NewSmart(),
	},
	{
		// A mise Python runtime pin: python = "3.14.5". The python provider
		// resolves it from python.org, so this precedes the general GitHub-tool
		// route.
		when: conditions{
			path:      miseGlob,
			lineMatch: mustPattern(`/^\s*"?python"?\s*=\s*"/`),
			provider:  constant.ProviderPython,
		},
		infer:    provides(constant.ProviderPython),
		rewriter: NewSmart(),
	},
	{
		// The same runtime pinned in .tool-versions: python 3.14.5.
		when: conditions{
			path:      toolVersionsGlob,
			lineMatch: mustPattern(`/^\s*python\s+\S/`),
			provider:  constant.ProviderPython,
		},
		infer:    provides(constant.ProviderPython),
		rewriter: NewSmart(),
	},
	{
		// pyenv's .python-version: the whole line is the version (3.14.6). An
		// implementation-prefixed pin (pypy3.10-7.3.12) does not start with a
		// digit, so only bare CPython pins route.
		when: conditions{
			path:      pythonVersionGlob,
			lineMatch: mustPattern(`/^\d/`),
			provider:  constant.ProviderPython,
		},
		infer:    provides(constant.ProviderPython),
		rewriter: NewSmart(),
	},
	{
		// A mise Swift toolchain pin: swift = "6.3.3". The swift provider
		// resolves it from swift.org, so this precedes the general GitHub-tool
		// route.
		when: conditions{
			path:      miseGlob,
			lineMatch: mustPattern(`/^\s*"?swift"?\s*=\s*"/`),
			provider:  constant.ProviderSwift,
		},
		infer:    provides(constant.ProviderSwift),
		rewriter: NewSmart(),
	},
	{
		// The same toolchain pinned in .tool-versions: swift 6.3.3.
		when: conditions{
			path:      toolVersionsGlob,
			lineMatch: mustPattern(`/^\s*swift\s+\S/`),
			provider:  constant.ProviderSwift,
		},
		infer:    provides(constant.ProviderSwift),
		rewriter: NewSmart(),
	},
	{
		// swiftly's .swift-version: the whole line is the version (6.3.3). A
		// snapshot pin (6.1-snapshot, main-snapshot-2026-06-29) is a moving
		// development build with no release to track, so only a bare version
		// routes.
		when: conditions{
			path:      swiftVersionGlob,
			lineMatch: mustPattern(`/^\d+(\.\d+)*\s*$/`),
			provider:  constant.ProviderSwift,
		},
		infer:    provides(constant.ProviderSwift),
		rewriter: NewSmart(),
	},
	{
		// The tools-version declaration SwiftPM requires at the top of a
		// manifest: // swift-tools-version: 6.0. The key holds no digits, so
		// the declared version is the line's only version-shaped token and the
		// smart rewriter anchors on it, preserving the component count a floor
		// is spelled with - a two-part 6.0 bumps to 6.3, never to 6.3.3.
		when: conditions{
			path:      packageSwiftGlob,
			lineMatch: packageSwiftDeclaration,
			provider:  constant.ProviderSwift,
		},
		infer:    inferToolsVersion,
		rewriter: NewSmart(),
	},
	{
		// A mise Zig toolchain pin: zig = "0.15.2". The zig provider resolves
		// it from ziglang.org, so this precedes the general GitHub-tool route.
		when: conditions{
			path:      miseGlob,
			lineMatch: mustPattern(`/^\s*"?zig"?\s*=\s*"/`),
			provider:  constant.ProviderZig,
		},
		infer:    provides(constant.ProviderZig),
		rewriter: NewSmart(),
	},
	{
		// The same toolchain pinned in .tool-versions: zig 0.15.2.
		when: conditions{
			path:      toolVersionsGlob,
			lineMatch: mustPattern(`/^\s*zig\s+\S/`),
			provider:  constant.ProviderZig,
		},
		infer:    provides(constant.ProviderZig),
		rewriter: NewSmart(),
	},
	{
		// A mise Rust toolchain pin: rust = "1.97.0". The rust provider
		// resolves it from static.rust-lang.org, so this precedes the general
		// GitHub-tool route that would otherwise claim it.
		when: conditions{
			path:      miseGlob,
			lineMatch: mustPattern(`/^\s*"?rust"?\s*=\s*"/`),
			provider:  constant.ProviderRust,
		},
		infer:    provides(constant.ProviderRust),
		rewriter: NewSmart(),
	},
	{
		// The same toolchain pinned in .tool-versions: rust 1.97.0.
		when: conditions{
			path:      toolVersionsGlob,
			lineMatch: mustPattern(`/^\s*rust\s+\S/`),
			provider:  constant.ProviderRust,
		},
		infer:    provides(constant.ProviderRust),
		rewriter: NewSmart(),
	},
	{
		// A pinned toolchain channel in rust-toolchain.toml: channel =
		// "1.97.0". Only a version-shaped pin routes here - a named channel
		// (stable, beta, nightly-2026-07-11) has no version on the line to
		// track.
		when: conditions{
			path:      rustToolchainGlob,
			lineMatch: mustPattern(`/^\s*channel\s*=\s*["']\d/`),
			provider:  constant.ProviderRust,
		},
		infer:    provides(constant.ProviderRust),
		rewriter: NewSmart(),
	},
	{
		// A legacy bare rust-toolchain file: the whole line is the version
		// (1.97.0). Only a version-shaped pin routes here - a named channel
		// (stable, nightly-2026-07-11) has no version on the line to track.
		when: conditions{
			path:      rustToolchainBareGlob,
			lineMatch: mustPattern(`/^\d+(\.\d+)*\s*$/`),
			provider:  constant.ProviderRust,
		},
		infer:    provides(constant.ProviderRust),
		rewriter: NewSmart(),
	},
	{
		// A rust-version floor in Cargo.toml: rust-version = "1.70". Like a
		// requires-python floor, the smart rewriter bumps the version in place,
		// preserving its precision - "1.70" advances only when a new minor line
		// ships.
		when: conditions{
			path:      cargoGlob,
			lineMatch: mustPattern(`/^\s*rust-version\s*=\s*['"]/`),
			provider:  constant.ProviderRust,
		},
		infer:    provides(constant.ProviderRust),
		rewriter: NewSmart(),
	},
	{
		// A compact Python target in pyproject.toml: target-version = "py314"
		// (ruff, black, mypy). The pyXY form is not version-shaped, so a
		// dedicated rewriter parses and re-renders it.
		when: conditions{
			path:      pyprojectGlob,
			lineMatch: mustPattern(`/target-version\s*=\s*['"]py\d/`),
			provider:  constant.ProviderPython,
		},
		infer:    provides(constant.ProviderPython),
		rewriter: NewPythonTag(),
	},
	{
		// A requires-python floor in pyproject.toml: requires-python =
		// ">=3.14". The version inside the constraint is the only
		// version-shaped token, so the smart rewriter bumps it in place,
		// preserving the operator and precision - ">=3.14" advances only when a
		// new minor line ships. A range like ">=3.10,<4" carries two tokens, so
		// the offline gate rejects it as ambiguous rather than guessing which
		// bound to bump.
		when: conditions{
			path:      pyprojectGlob,
			lineMatch: mustPattern(`/^\s*requires-python\s*=\s*['"]/`),
			provider:  constant.ProviderPython,
		},
		infer:    provides(constant.ProviderPython),
		rewriter: NewSmart(),
	},
	{
		// A quoted PEP 508 dependency specifier in pyproject.toml - an entry of
		// a dependencies, requires, or dependency-group array, e.g.
		// "uv_build>=0.8.24". The requirement rewriter anchors on the
		// specifier's own pinned version, tolerating an environment marker
		// after it, and rejects what it cannot bump faithfully: a line listing
		// several specifiers, a range, a local +tag. Only pin and floor
		// comparators route here - bumping an exclusion (!=) or a cap (<, <=,
		// >) would invert its meaning, so those lines are never claimed.
		when: conditions{
			path: pyprojectGlob,
			lineMatch: mustPattern(
				`/["'][A-Za-z0-9][A-Za-z0-9._-]*\s*(\[[^\]]*\])?\s*(===|==|~=|>=)/`,
			),
			provider: constant.ProviderPypi,
		},
		infer:    inferRequirement,
		rewriter: NewRequirement(),
	},
	{
		// A mise github: or ubi: backend tool: "github:owner/repo" = "v1.2.3".
		// Both back onto GitHub releases, so the github provider tracks them.
		when: conditions{
			path:      miseGlob,
			lineMatch: mustPattern(`/^\s*"(github|ubi):[^"]+"\s*=\s*"/`),
			provider:  constant.ProviderGithub,
		},
		infer:    inferMiseGithub(miseKey),
		rewriter: NewSmart(),
	},
	{
		// The same backend tool pinned in .tool-versions, unquoted:
		// ubi:owner/repo 1.2.3.
		when: conditions{
			path:      toolVersionsGlob,
			lineMatch: mustPattern(`/^\s*(github|ubi):\S+\s+\S/`),
			provider:  constant.ProviderGithub,
		},
		infer:    inferMiseGithub(toolVersionsKey),
		rewriter: NewSmart(),
	},
	{
		// A well-known mise tool released on GitHub: tofu = "1.8.5" tracks
		// opentofu/opentofu. The names come from the curated miseGithubTools
		// map and the generated mise registry map.
		when: conditions{
			path:      miseGlob,
			lineMatch: mustPattern(`/^\s*"?(` + alternation(ToolNames()) + `)"?\s*=\s*"/`),
			provider:  constant.ProviderGithub,
		},
		infer:    inferMiseGithub(miseKey),
		rewriter: NewSmart(),
	},
	{
		// The same well-known tool pinned in .tool-versions: tofu 1.8.5.
		when: conditions{
			path:      toolVersionsGlob,
			lineMatch: mustPattern(`/^\s*(` + alternation(ToolNames()) + `)\s+\S/`),
			provider:  constant.ProviderGithub,
		},
		infer:    inferMiseGithub(toolVersionsKey),
		rewriter: NewSmart(),
	},
	{
		// A mise tool whose only backend is a pipx: package, tracked on PyPI:
		// ansible = "1.2.3" installs pipx:ansible. The names come from the
		// generated misePypiTools map.
		when: conditions{
			path:      miseGlob,
			lineMatch: mustPattern(`/^\s*"?(` + alternation(pypiToolNames()) + `)"?\s*=\s*"/`),
			provider:  constant.ProviderPypi,
		},
		infer:    inferMisePackage(constant.ProviderPypi, miseKey),
		rewriter: NewSmart(),
	},
	{
		// The same pipx tool pinned in .tool-versions: ansible 1.2.3.
		when: conditions{
			path:      toolVersionsGlob,
			lineMatch: mustPattern(`/^\s*(` + alternation(pypiToolNames()) + `)\s+\S/`),
			provider:  constant.ProviderPypi,
		},
		infer:    inferMisePackage(constant.ProviderPypi, toolVersionsKey),
		rewriter: NewSmart(),
	},
	{
		// A mise tool whose only backend is an npm: package: prettier = "3.3.3"
		// installs npm:prettier. The names come from the generated miseNpmTools
		// map.
		when: conditions{
			path:      miseGlob,
			lineMatch: mustPattern(`/^\s*"?(` + alternation(npmToolNames()) + `)"?\s*=\s*"/`),
			provider:  constant.ProviderNpm,
		},
		infer:    inferMisePackage(constant.ProviderNpm, miseKey),
		rewriter: NewSmart(),
	},
	{
		// The same npm tool pinned in .tool-versions: prettier 3.3.3.
		when: conditions{
			path:      toolVersionsGlob,
			lineMatch: mustPattern(`/^\s*(` + alternation(npmToolNames()) + `)\s+\S/`),
			provider:  constant.ProviderNpm,
		},
		infer:    inferMisePackage(constant.ProviderNpm, toolVersionsKey),
		rewriter: NewSmart(),
	},
	{
		// A mise tool whose only backend is a cargo: crate: tool = "1.2.3"
		// installs the crate the generated miseCratesTools map records for that
		// name.
		when: conditions{
			path:      miseGlob,
			lineMatch: mustPattern(`/^\s*"?(` + alternation(cratesToolNames()) + `)"?\s*=\s*"/`),
			provider:  constant.ProviderCrates,
		},
		infer:    inferMisePackage(constant.ProviderCrates, miseKey),
		rewriter: NewSmart(),
	},
	{
		// The same cargo tool pinned in .tool-versions: tool 1.2.3.
		when: conditions{
			path:      toolVersionsGlob,
			lineMatch: mustPattern(`/^\s*(` + alternation(cratesToolNames()) + `)\s+\S/`),
			provider:  constant.ProviderCrates,
		},
		infer:    inferMisePackage(constant.ProviderCrates, toolVersionsKey),
		rewriter: NewSmart(),
	},
	{
		// A Terraform required_version constraint: required_version = "~>
		// 1.11.0". The version inside the constraint string is the only
		// version-shaped token, so the smart rewriter bumps it in place,
		// preserving the operator and precision around it.
		when: conditions{
			path:      terraformGlob,
			lineMatch: mustPattern(`/^\s*required_version\s*=\s*"/`),
			provider:  constant.ProviderHashicorp,
		},
		infer:    inferTerraformToolchain,
		rewriter: NewSmart(),
	},
	{
		// A required_providers version constraint: version = "~> 6.39". The
		// source address lives on a sibling line of the entry, so inference
		// parses the enclosing block (see terraformSource); a version attribute
		// outside required_providers infers no source and is skipped.
		when: conditions{
			path:      terraformGlob,
			lineMatch: mustPattern(`/^\s*version\s*=\s*"/`),
			provider:  constant.ProviderTerraform,
		},
		infer:    inferRegistrySource(constant.ProviderTerraform),
		rewriter: NewSmart(),
	},
	{
		// An OpenTofu required_version constraint in a .tofu file. OpenTofu
		// releases live on GitHub, not releases.hashicorp.com, so the github
		// provider tracks them.
		when: conditions{
			path:      tofuGlob,
			lineMatch: mustPattern(`/^\s*required_version\s*=\s*"/`),
			provider:  constant.ProviderGithub,
		},
		infer:    inferTofuToolchain,
		rewriter: NewSmart(),
	},
	{
		// A required_providers version constraint in a .tofu file resolves
		// against the OpenTofu registry.
		when: conditions{
			path:      tofuGlob,
			lineMatch: mustPattern(`/^\s*version\s*=\s*"/`),
			provider:  constant.ProviderOpentofu,
		},
		infer:    inferRegistrySource(constant.ProviderOpentofu),
		rewriter: NewSmart(),
	},
	{
		// A Helm chart dependency in Chart.yaml: the version scalar of a
		// dependencies entry, whose sibling name and repository fields supply
		// the chart and registry (see helmDependency). The chart's own
		// top-level version sits at column zero, so the leading-whitespace
		// guard excludes it.
		when: conditions{
			path:      helmChartGlob,
			lineMatch: mustPattern(`/^\s+version\s*:/`),
			provider:  constant.ProviderHelm,
		},
		infer:    inferHelmDependency,
		rewriter: NewSmart(),
	},
	{
		// The go directive in go.mod or go.work: go 1.23.2. The go provider
		// resolves the toolchain from the go.dev download index, stripping the
		// goX.Y.Z prefix to clean semver.
		when: conditions{
			path:      goGlob,
			lineMatch: mustPattern(`/^go\s+\d/`),
			provider:  constant.ProviderGo,
		},
		infer:    provides(constant.ProviderGo),
		rewriter: NewSmart(),
	},
	{
		// The toolchain directive in go.mod or go.work: toolchain go1.26.5. The
		// version is glued to its go prefix, which the shape scanner rejects as
		// mid-word, so a find pattern anchors on the literal prefix and
		// captures the version.
		when: conditions{
			path:      goGlob,
			lineMatch: mustPattern(`/^toolchain\s+go\d/`),
			provider:  constant.ProviderGo,
		},
		infer:    provides(constant.ProviderGo),
		rewriter: mustFindReplace("go<version>"),
	},
	{rewriter: NewSmart()},
}

// setupInput builds the line pattern matching a workflow step's version input,
// e.g. `go-version: '1.24.0'` passed to actions/setup-go. The key is matched
// exactly, so the sibling input naming a file to read the version from
// (go-version-file) is never claimed.
//
// The value must begin with a digit, optionally quoted or v-prefixed, which is
// what keeps the pattern to genuine pins. It excludes an expression (${{
// matrix.go }}), a key whose value is a block on the following lines, and - the
// one that matters - a flow list (python-version: ['3.13', '3.14']). A list is
// a test matrix rather than a toolchain pin: its entries are the versions a
// project supports, so the oldest is deliberate and bumping it would silently
// drop support. A single-entry list would otherwise carry exactly one
// version-shaped token and be indistinguishable from a pin.
//
// The leading whitespace anchors the key to a nested mapping - an input under
// with:, or a CI variable - so a top-level key of the same name in an unrelated
// document is not a step input.
func setupInput(key string) *pattern.Pattern {
	return mustPattern(`/^\s+` + regexp.QuoteMeta(key) + `\s*:\s*["']?v?\d/`)
}

// alternation joins mise tool names into a well-known-tool route's regex
// alternation, each name quoted so a dot in a tool name stays literal. The
// github route passes the GitHub-released names ([ToolNames]); each ecosystem
// route passes its own map's names. The name sets are disjoint, so a tool
// matches exactly one route. An empty list yields a group that matches nothing,
// so a route whose generated map is empty stays inert rather than collapsing to
// `()` and matching stray lines.
func alternation(names []string) string {
	if len(names) == 0 {
		return `[^\s\S]`
	}
	for i, name := range names {
		names[i] = regexp.QuoteMeta(name)
	}
	return strings.Join(names, "|")
}

// mustPattern compiles a built-in route pattern, panicking on a malformed one
// since the patterns are constant literals that cannot fail at runtime.
func mustPattern(raw string) *pattern.Pattern {
	p, err := pattern.Compile(raw)
	if err != nil {
		panic(fmt.Sprintf("match: invalid built-in route pattern %q: %v", raw, err))
	}
	return p
}

// mustFindReplace compiles a built-in route's match-only find rewriter,
// panicking on a malformed pattern since the patterns are constant literals
// that cannot fail at runtime.
func mustFindReplace(find string) FindReplace {
	fr, err := NewFindReplace(find, "")
	if err != nil {
		panic(fmt.Sprintf("match: invalid built-in route find %q: %v", find, err))
	}
	return fr
}

// For selects the rewriter for a target line, walking the routes
// first-match-wins and falling back to the smart rewriter.
func For(ctx Context) Rewriter {
	for _, r := range routes {
		if r.when.match(ctx) {
			return r.rewriter
		}
	}
	return NewSmart()
}
