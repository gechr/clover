package pipeline

import (
	"context"
	"fmt"

	"github.com/gechr/clover/internal/constant"
	"github.com/gechr/clover/internal/exec"
	"github.com/gechr/clover/internal/forge"
	"github.com/gechr/clover/internal/provider"
	"github.com/gechr/clover/internal/rule"
	xslices "github.com/gechr/x/slices"
	xsync "github.com/gechr/x/sync"
)

// validate checks each marker offline, then asks the executor - running no-op
// tasks - to flag dangling or cyclic follow edges. The no-ops always succeed,
// so the executor never cascades one marker's failure into another's: each
// result carries the marker's own intrinsic problem, and only genuine graph
// faults add a skip on top.
func (p *plan) validate(ctx context.Context) {
	// Each marker's offline check writes only its own result slot and reads
	// immutable shared state (the provider registry, its marker, its file
	// lines), so the checks run concurrently, bounded by the worker count.
	xsync.Parallel(p.workers, len(p.markers), func(i int) {
		p.results[i].Err = p.check(i)
	})

	tasks := xslices.Map(p.markers, func(m Marker) exec.Task {
		return exec.Task{
			ID:        m.ID,
			From:      m.From,
			Label:     bareID(m.ID),
			FromLabel: bareID(m.From),
			Run:       func(context.Context) error { return nil },
		}
	})
	for i, r := range exec.Execute(ctx, tasks, p.workers) {
		if r.Skipped && p.results[i].Err == nil {
			p.results[i].Skipped = true
			p.results[i].Reason = r.Reason
		}
	}

	// A follower degraded alongside its manufactured id is a skip, not a
	// failure: the pairing was Clover's inference, so its retreat must not fail
	// a lint the user did nothing to earn.
	for i, reason := range p.idVerdicts.Skips {
		if p.results[i].Err == nil {
			p.results[i].Skipped = true
			p.results[i].Reason = reason
		}
	}
}

// check validates marker i without any network access, returning the first
// problem it finds or nil when the marker is well-formed.
func (p *plan) check(i int) error {
	m := p.markers[i]
	if err := checkKeys(m); err != nil {
		return err
	}
	// A written duplicate id fails every publisher: which one a follower binds
	// to is unknowable, and resolving either would guess.
	if err := p.idVerdicts.Errs[i]; err != nil {
		return err
	}
	if m.TargetErr != nil {
		return m.TargetErr
	}
	if m.Directive.Has(constant.DirectiveTrack) {
		return p.checkTrack(i, m)
	}
	if m.IsFollower() {
		return p.checkFollower(i, m)
	}
	return p.checkProducer(i, m)
}

// checkKeys rejects a marker carrying a key outside the common vocabulary and
// its resolved provider's own keys - a typo or a stale annotation from another
// tool. It is the one validation both lint and run apply up front, so an
// unknown key is caught (logged, its line left untouched) rather than surviving
// as inert configuration that silently changes nothing. A producer whose
// provider does not resolve is deferred entirely - without the provider's keys
// its own keys (repository, chart, …) would look unknown, so the dedicated
// provider check reports the real fault. A follower carries only common keys,
// so it still gates, and it may not carry one that selects a version.
func checkKeys(m Marker) error {
	var providerKeys []string
	if m.IsFollower() {
		if err := checkFollowerKeys(m); err != nil {
			return err
		}
	} else {
		prov, ok := provider.Get(m.Provider)
		if !ok {
			return nil // provider does not resolve; the provider check reports it
		}
		providerKeys = provider.KeyNames(prov)
	}
	if m.Sidecar {
		return m.Directive.CheckKeysSidecar(providerKeys)
	}
	return m.Directive.CheckKeys(providerKeys)
}

// followerConflicts are the keys a from= follower may not carry: each governs
// which version an upstream lookup selects, and a follower looks nothing up. It
// takes the version its producer selected, so the key would be silently inert.
var followerConflicts = []string{
	constant.RuleConstraint,
	constant.RuleInclude,
	constant.RuleExclude,
	constant.RuleAsset,
	constant.RuleBehind,
	constant.RuleCooldown,
	constant.RulePrerelease,
	constant.RuleDowngrade,
	constant.RuleTagPrefix,
}

// checkFollowerKeys rejects a version-selection key on a follower. Without a
// from= the marker is more likely a producer missing its provider, so the
// checks for that report it instead.
func checkFollowerKeys(m Marker) error {
	if m.From == "" {
		return nil
	}
	for _, key := range followerConflicts {
		if m.Directive.Has(key) {
			return fmt.Errorf(
				"%q cannot be used with %q - it selects a version, so set it on the producer",
				key,
				constant.DirectiveFrom,
			)
		}
	}
	return nil
}

// trackConflicts are the keys a track= marker may not also carry: the selection
// knobs (no candidate set exists to filter or order), the follower keys (track
// resolves an upstream, it does not project one), the value=sha256 resolver
// keys, and find/replace (track owns its floating-ref locator).
var trackConflicts = []string{
	constant.RuleConstraint,
	constant.RuleInclude,
	constant.RuleExclude,
	constant.RuleAsset,
	constant.RuleBehind,
	constant.RulePrerelease,
	constant.RuleDowngrade,
	constant.RuleTagPrefix,
	constant.DirectiveFrom,
	constant.DirectiveSelect,
	constant.DirectiveValue,
	constant.DirectivePattern,
	constant.DirectiveSha256Source,
	constant.DirectiveSha256URL,
	constant.DirectiveFind,
	constant.DirectiveReplace,
}

// trackPreconditions checks the invariants a track= marker must satisfy
// regardless of provider: it needs an explicit provider (an omitted one means
// follow, but track resolves rather than follows), a ref name or the * infer
// sentinel, and none of the selection, follower, or checksum keys it is
// mutually exclusive with. It is pure, so both lint and the resolve path
// enforce it.
func trackPreconditions(m Marker) error {
	if m.IsFollower() {
		return fmt.Errorf(
			"%q needs an explicit %q",
			constant.DirectiveTrack, constant.DirectiveProvider,
		)
	}
	if ref, _ := m.Directive.Get(constant.DirectiveTrack); ref == "" {
		return fmt.Errorf(
			"%q needs a ref name or %s to infer it",
			constant.DirectiveTrack, constant.TrackInfer,
		)
	}
	for _, key := range trackConflicts {
		if m.Directive.Has(key) {
			return fmt.Errorf("%q cannot be used with %q", constant.DirectiveTrack, key)
		}
	}
	return nil
}

// checkTrack validates a track= marker offline: its provider-agnostic
// preconditions, plus an explicit provider whose floating-ref pin the line
// carries and which can resolve that pin's secure value.
func (p *plan) checkTrack(i int, m Marker) error {
	if err := trackPreconditions(m); err != nil {
		return err
	}

	prov, err := lookupProvider(m.Provider)
	if err != nil {
		return err
	}
	resource, resourceErr := prov.Resource(m.Directive)
	if resourceErr != nil {
		return resourceErr
	}
	p.results[i].Resource, p.results[i].ResourceURL = identifyResource(prov, resource)
	_, located, err := p.locate(m)
	if err != nil {
		return err
	}
	return trackCapable(prov, m.Provider, located.NeedsDigest())
}

// trackCapable reports whether prov can resolve the secure value the located
// pin needs: a content digest (Digester) for a tracked tag, or a branch-head
// commit (Committer) for a tracked branch.
func trackCapable(prov provider.Provider, name string, needsDigest bool) error {
	if needsDigest {
		if _, ok := prov.(provider.Digester); !ok {
			return fmt.Errorf("provider %q cannot resolve a digest for a tracked tag", name)
		}
		return nil
	}
	if _, ok := prov.(provider.Committer); !ok {
		return fmt.Errorf("provider %q cannot resolve a commit for a tracked branch", name)
	}
	return nil
}

// checkProducer verifies a producer names a known provider, builds a valid
// resource, locates an unambiguous version on its target line, compiles its
// rule, and projects no side value - every step the run does before the one
// thing it skips, the network.
func (p *plan) checkProducer(i int, m Marker) error {
	if err := checkProducerValue(m); err != nil {
		return err
	}
	prov, err := lookupProvider(m.Provider)
	if err != nil {
		return err
	}
	resource, err := prov.Resource(m.Directive)
	if err != nil {
		return err
	}
	p.results[i].Resource, p.results[i].ResourceURL = identifyResource(prov, resource)

	_, located, err := p.locate(m)
	if err != nil {
		return err
	}
	if _, err := rule.Compile(m.Directive, located.Semver()); err != nil {
		return err
	}
	return nil
}

// checkProducerValue rejects a side value on a marker that resolves an upstream
// of its own, which only a follower can project.
//
// It is a guard against a silent wrong write, not a limitation being enforced
// for its own sake. A digest or commit is rendered by the hash rewriter, which
// splices the candidate's version text, and only [followerCandidate] retypes
// that text as the projected value. So `provider=docker … value=sha256` over a
// 64-character digest resolved the newest tag and wrote *the tag* into the
// digest field - a line that still parses, still looks pinned, and pins
// nothing.
//
// The fix is `from=`, not a second implementation: the guarantee a side value
// carries - refreshed only when the version it belongs to actually changed, so
// a re-published artifact cannot move a pin on its own - is the
// producer/follower edge itself. A marker resolving its own upstream has no
// prior version to hold against and could not honour it.
func checkProducerValue(m Marker) error {
	if m.Value == "" || m.Value == constant.ValueVersion {
		return nil
	}
	return fmt.Errorf(
		"%q %s needs %q naming the producer it belongs to - only a follower projects a side value",
		constant.DirectiveValue,
		m.Value,
		constant.DirectiveFrom,
	)
}

// checkFollower verifies a follower names a producer to follow, requests a
// supported value, and has a target line to rewrite.
func (p *plan) checkFollower(i int, m Marker) error {
	if m.From == "" {
		return fmt.Errorf(
			"a follower needs %q naming the producer to follow",
			constant.DirectiveFrom,
		)
	}
	p.results[i].Resource, p.results[i].ResourceURL = p.followedResource(m)
	switch m.Value {
	case "", constant.ValueVersion, constant.ValueCommit:
	case constant.ValueSha256:
		if err := checkSha256(m); err != nil {
			return err
		}
		if err := p.checkAssetSource(m); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown value %q", m.Value)
	}

	if _, _, err := p.locate(m); err != nil {
		return err
	}
	return nil
}

// checkAssetSource rejects a value=sha256 follower that needs the producer's
// release assets when that producer is a forge reading tags. A tag carries no
// assets, so the follower would match pattern= against an empty list and fail
// at run time with no hint why. Only a published checksums file, fetched from a
// sha256-url under the auto or checksums source, does without assets; digest,
// download and verify read the asset itself whatever the URL. A chain is judged
// by its terminal producer, whose candidate every hop republishes; one that
// cannot be walked is left to the follow-edge checks to report.
func (p *plan) checkAssetSource(m Marker) error {
	if m.Value != constant.ValueSha256 {
		return nil
	}
	mode, _ := m.Directive.Get(constant.DirectiveSha256Source)
	fileCapable := mode == "" || mode == constant.Sha256Auto || mode == constant.Sha256Checksums
	if fileCapable && m.Directive.Has(constant.DirectiveSha256URL) {
		return nil
	}
	src, ok := terminalMarker(m, p.soleMarkerByID)
	if !ok || !forge.Provider(src.Provider) {
		return nil
	}
	// An invalid source is the producer's own error, reported on its line.
	if source, err := forge.Source(src.Provider, src.Directive); err == nil &&
		source == forge.SourceTags {
		return assetSourceError(fileCapable)
	}
	return nil
}

// assetSourceError says a sha256 follower's producer reads tags, offering a
// sha256-url as the alternative only where one can stand in for the assets.
func assetSourceError(fileCapable bool) error {
	remedy := fmt.Sprintf("set %s=%s on the producer", forge.KeySource, forge.SourceReleases)
	if fileCapable {
		remedy += fmt.Sprintf(", or give %q", constant.DirectiveSha256URL)
	}
	return fmt.Errorf(
		"%q %s needs release assets, but its producer reads tags, which carry none - %s",
		constant.DirectiveValue,
		constant.ValueSha256,
		remedy,
	)
}

// checkSha256 validates a value=sha256 follower offline: the source must be
// known, and the marker must give a way to pick an asset (pattern) or a
// checksums URL.
func checkSha256(m Marker) error {
	switch v, _ := m.Directive.Get(constant.DirectiveSha256Source); v {
	case "", constant.Sha256Auto, constant.Sha256Digest,
		constant.Sha256Checksums, constant.Sha256Download, constant.Sha256Verify:
	default:
		return fmt.Errorf("unknown %q value %q", constant.DirectiveSha256Source, v)
	}

	_, hasURL := m.Directive.Get(constant.DirectiveSha256URL)
	_, hasPattern := m.Directive.Get(constant.DirectivePattern)
	if !hasURL && !hasPattern {
		return fmt.Errorf(
			"%q %s needs %q (to select an asset) or %q",
			constant.DirectiveValue,
			constant.ValueSha256,
			constant.DirectivePattern,
			constant.DirectiveSha256URL,
		)
	}
	return nil
}
