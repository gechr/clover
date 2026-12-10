package provider

import (
	"context"
	"image/color"
	"io"

	"github.com/gechr/clover/internal/directive"
	"github.com/gechr/clover/internal/model"
	xslices "github.com/gechr/x/slices"
)

// Resource is a provider-specific, validated descriptor built from a directive.
// Each provider creates and consumes its own concrete type; to the rest of
// clover it is opaque, so a single registry can hold heterogeneous providers.
type Resource any

// Key is one directive key a provider accepts. Keys are returned in the
// provider's canonical order and drive both validation (required keys) and the
// middle zone of the directive's canonical key ordering in format mode.
type Key struct {
	Name     string
	Required bool
}

// KeyNames returns the names of the directive keys a provider accepts, in its
// canonical order.
func KeyNames(p Provider) []string {
	return xslices.Map(p.Keys(), func(key Key) string {
		return key.Name
	})
}

// Provider adapts one upstream source of versions. Resource validates a
// directive into a descriptor once; Discover is the single network method,
// returning rich candidates with whatever metadata the API gave for free.
//
// Everything beyond this contract is an optional capability, expressed as a
// further interface discovered by type assertion: [RecencyOrderer], [Anchorer],
// [Dater], [Digester], [AssetDownloader], [Linker], [Identifier], [Committer],
// [BranchChecker], [AttestationVerifier], and [Authenticator]. A provider
// implements only the capabilities its upstream supports, and the pipeline
// degrades gracefully where one is absent.
type Provider interface {
	// Name is the provider's identifier, as written in a directive's provider=.
	Name() string
	// Color is the provider's brand color, used to tint its provider= value in
	// logs. dark selects the dark-terminal variant, chosen for legibility on
	// that background - the light variant renders when the terminal is light.
	Color(dark bool) color.Color
	// Keys reports the directive keys the provider accepts, in canonical order.
	Keys() []Key
	// Resource builds and validates the provider's descriptor from a directive,
	// erroring on missing required keys.
	Resource(d directive.Directive) (Resource, error)
	// Describe returns a human-readable label for a resource.
	Describe(r Resource) string
	// Discover lists the candidate versions for a resource. The pipeline shares
	// one returned slice across every marker naming the same effective lookup,
	// so the candidates and their nested metadata are immutable once returned.
	Discover(ctx context.Context, r Resource) ([]model.Candidate, error)
}

// RecencyOrderer is an optional capability marking a provider whose Discover
// lists candidates newest-first, so a shallow lookup always holds the latest
// version. clover then suppresses the blanket truncation hint - the newest is
// never missed - and instead suggests --deep only when a constrained marker
// resolves to no candidate while more pages remained. A lexically ordered
// source (an OCI tags list) does not implement it, keeping the blanket hint
// that a newer version may sit on an unread page.
type RecencyOrderer interface {
	// RecencyOrdered marks the provider's listing as newest-first; the method
	// body is empty, its presence is the signal.
	RecencyOrdered()
}

// Anchorer is an optional capability for a provider whose resolved value is the
// value already on the target line, not one discovered upstream. clover skips
// discovery and selection for an anchored provider, publishing the located
// value under the marker's id so followers and side values stay in step, and
// leaves the line itself untouched. The manual provider uses it to declare a
// human-owned root.
type Anchorer interface {
	// Anchor marks the provider as line-anchored; the method body is empty, its
	// presence is the signal.
	Anchor()
}

// BareMajorer is an optional capability marking a provider whose versions are
// always semver-shaped, never calendar stamps. A bare single-number version on
// a target line is ambiguous - 20 could be a major-precision pin or a calendar
// tag - and selection's scheme guard defaults to reading it as a calendar tag,
// so a dotted candidate may not replace it. For a provider that never publishes
// one, that reading is simply wrong: `node-version: 20` in a workflow means the
// latest 20.x, and without this capability it matches no candidate at all.
//
// It is a property of the upstream's versioning scheme, not of the file, which
// is why it lives here rather than beside the file-shape rule that grants the
// same treatment to a mise tool pin (where a bare number carries that meaning
// whatever provider resolves it).
//
// Being provider-global, it can only be true of a single-publisher upstream
// whose whole listing shares one scheme - a toolchain's own download index. A
// multi-publisher namespace can never claim it, however conventional its
// packages are: PyPI carries calendar versions (certifi 2024.2.2, pytz 2024.1)
// beside semver ones, so a true here would let a dotted candidate replace a
// genuine calendar tag. Forge tags and OCI tags are per-repository schemes and
// fail for the same reason. Making a bare pin resolve for one calver-free
// package of such a registry needs a per-marker directive key, which this
// capability could never express.
type BareMajorer interface {
	// BareMajor marks a bare single-number pin as major-precision; the method
	// body is empty, its presence is the signal.
	BareMajor()
}

// Dater is an optional capability marking a provider whose listing can carry
// publication dates for at least some resources, so a cooldown may apply. A
// provider that never dates any candidate omits it, letting clover skip
// discovery under an in-force cooldown rather than fetch a listing it could
// never age. A provider that dates only some resources (github/gitea tags,
// docker/helm OCI paths) still implements it and leans on the post-discovery
// date check for the undated resources.
type Dater interface {
	// Dated marks the listing as potentially dated; the method body is empty,
	// its presence is the signal.
	Dated()
}

// Digester is an optional capability for providers that can resolve a version's
// content digest (e.g. an OCI image's manifest digest), for secure-pin
// rewriting. clover resolves it only for the chosen candidate of a
// digest-pinned marker.
type Digester interface {
	Digest(ctx context.Context, r Resource, tag string) (string, error)
}

// AssetDownloader is an optional capability for providers that can stream a
// release asset's content through their authenticated channel, reaching assets
// a plain GET of the public URL cannot (a private repository). clover uses it
// when a sha256 follower must read an asset's bytes - a download-and-hash or a
// sibling checksums file; absent, the asset's public URL is fetched directly.
type AssetDownloader interface {
	DownloadAsset(ctx context.Context, r Resource, asset model.Asset) (io.ReadCloser, error)
}

// Linker is an optional capability for providers that can build a web URL for a
// resolved candidate (e.g. a GitHub release/tag page). clover hyperlinks the
// reported version when the provider implements it; absent, the value logs as
// plain text. An empty return means no meaningful URL, so the value is not
// linked.
type Linker interface {
	URL(r Resource, c model.Candidate) string
}

// Identifier is an optional capability for providers that can name the resource
// they track. Identify returns a compact identifier (e.g. "actions/checkout",
// "docker.io/library/nginx", "clap") and a URL to its upstream landing page.
// The report logs it as resource=<id>, hyperlinked to the URL. An empty URL
// logs the id as plain text, an empty id omits the field.
type Identifier interface {
	Identify(r Resource) (id, url string)
}

// Committer is an optional capability for providers that can resolve a specific
// tag's commit SHA - the peeled commit for an annotated tag. clover uses it
// under --verify to deep-check an action pin against the tag it claims,
// including tags off the discovered page or about to be bumped.
type Committer interface {
	Commit(ctx context.Context, r Resource, tag string) (string, error)
}

// Branch is a repository branch: its name and the commit at its tip.
type Branch struct {
	Name string
	Tip  string
}

// BranchChecker is an optional capability for verifying a commit's branch
// provenance under --verify: resolving the default branch, listing branches to
// match an allowed-branch pattern, and testing whether a commit is reachable
// from a branch. It guards against a tag that points at an off-trunk commit.
type BranchChecker interface {
	DefaultBranch(ctx context.Context, r Resource) (string, error)
	Branches(ctx context.Context, r Resource) ([]Branch, error)
	Reachable(ctx context.Context, r Resource, branch, commit string) (bool, error)
}

// AttestationPolicy constrains the signing certificate accepted for a digest's
// Sigstore attestation.
type AttestationPolicy struct {
	Identity string
	Issuer   string
}

// AttestationVerifier is an optional capability for providers that can verify a
// digest's provenance attestation against a signer identity.
type AttestationVerifier interface {
	VerifyAttestation(
		ctx context.Context,
		r Resource,
		digest string,
		policy AttestationPolicy,
	) (bool, error)
}

// CredentialChecker is an optional capability for providers that can report
// whether a credential applies to a resource. The default verification tier
// gates on it, so an anonymous rate limit is never spent on verification the
// user did not ask for.
type CredentialChecker interface {
	Credentialed(r Resource) bool
}

// Authenticator is an optional capability for providers that need credentials.
// clover type-asserts for it during the authenticate phase; a provider without
// it is treated as needing no authentication.
type Authenticator interface {
	// Authenticate loads and verifies credentials, without blocking on a
	// prompt.
	Authenticate(ctx context.Context) error
	// AuthHint returns an actionable message describing how to authenticate
	// when Authenticate fails.
	AuthHint() string
}
