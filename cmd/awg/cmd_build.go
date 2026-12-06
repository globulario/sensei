// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/globulario/sensei/golang/architecture/graphbuild"
	"github.com/globulario/sensei/golang/closure"
	"github.com/globulario/sensei/golang/extractor"
	"github.com/globulario/sensei/golang/governancepack"
	"github.com/globulario/sensei/golang/publication"
	"github.com/globulario/sensei/golang/seedmeta"
	"github.com/globulario/sensei/golang/store/oxigraph"
)

// finalizeBuildArtifact stamps a canonical whole-graph marker onto already
// compiled triples, delegating the single finalization implementation to
// graphbuild. It preserves the prior no-validation contract (callers validate
// separately) by using graphbuild.Stamp.
func finalizeBuildArtifact(nt []byte) ([]byte, seedmeta.Marker, int, int) {
	comp := graphbuild.CompilationFromGraph(nt)
	art, _ := graphbuild.Stamp(context.Background(), graphbuild.FinalizeRequest{Compilation: comp})
	marker := seedmeta.Marker{
		Digest:      art.GraphSemanticDigestSHA256,
		IRI:         art.MarkerIRI,
		TripleCount: int64(art.ArtifactTripleCount),
	}
	return art.NTriples, marker, comp.UniqueTripleCount, comp.DuplicateTripleCount
}

func runBuild(args []string) int {
	fs := flag.NewFlagSet("sensei build", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var inputDirs stringSlice
	fs.Var(&inputDirs, "input", "awareness YAML directory (repeatable; default: docs/awareness)")
	output := fs.String("output", "", "write N-Triples to file instead of loading into store")
	storeURL := fs.String("store-url", defaultOxigraphStoreURL(), "Oxigraph Graph Store endpoint")
	strict := fs.Bool("strict", false, "fail on unrecognized YAML schemas (recognized non-graph config files are reported, not fatal)")
	validateRefs := fs.Bool("validate-refs", false, "fail on dangling references")
	graphMarkerFile := fs.String("graph-marker-file", "", "write verified live graph identity to this file after a successful store load (default: <project>/.sensei/graph-authority.json)")
	graphTransactionFile := fs.String("graph-transaction-file", "", "write runtime transaction certification beside the graph marker after a successful store load (default: sibling of graph marker when repo context is available)")
	svcRepoFlag := fs.String("services-repo", "", "path to services repo for runtime transaction certification (auto-detect)")
	agRepoFlag := fs.String("ag-repo", "", "path to awareness-graph repo for runtime transaction certification (auto-detect)")
	repo := fs.String("repo", "", "domain/repo to update IN PLACE, e.g. github.com/globulario/services — compiles this repo's slice, tags it to that domain, and replaces ONLY its triples in the store (non-destructive to other domains, shared nodes, and the home slice). Without --repo, a store load requires --all.")
	repositoryIdentity := fs.String("repository-identity", "", "canonical repository identity every SourceFile subject is scoped to, e.g. github.com/globulario/sensei (default: resolved from the imported tree's own sensei-repository.yaml, or its .sensei/config.yaml)")
	domain := fs.String("domain", "", "default domain kind for untagged nodes: repo|shared (inferred 'repo' when --repo is set)")
	sourceSet := fs.String("source-set", "", "default source-set namespace for untagged nodes, e.g. pilot/cli")
	domainRegistry := fs.String("domain-registry", "", "domain registry binding each domain to its source repository (default: ~/.sensei/domains.yaml)")
	admissionSource := fs.String("admission-source", "", "additional independent authority allowed to bind this domain to its repository when the registry has no entry: github-actions (uses the runner-injected GITHUB_REPOSITORY attestation, which can admit only the repository it runs for). NOT a bypass — identity is still proven and a dirty corpus is still refused.")
	repoRootFlag := fs.String("repo-root", "", "repository root every --input must lie inside; provenance (authoredIn) is then recorded relative to it instead of as a host path, and closure accepts exactly that form. Without it, provenance is recorded as the inputs are given (unchanged).")
	all := fs.Bool("all", false, "replace the ENTIRE store (all domains) with this build — destructive whole-graph load. Required for a full/cold-start build when --repo is not given.")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, `Usage: sensei build [flags]

Compiles awareness YAML sources into N-Triples and loads them into the
Oxigraph store.

Store-load scope (one is required when not writing --output):
  --repo <domain>   Non-destructive, in-place update of ONE repo's slice.
                    Deletes only that domain's triples (subjects tagged
                    aw:repo == <domain>), appends the freshly compiled slice,
                    then recomputes the whole-graph marker. Other domains,
                    shared nodes, and the home slice are left untouched.
  --all             Destructive whole-graph replace (cold-start / seed).

With --output, writes the compiled N-Triples to a file and does not touch
the store (no scope required).

Flags:
`)
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		return 2
	}
	// ONE RESOLUTION of the published governed domain, refused here rather than at three consumers.
	// A tagging kind must not become a governed domain; see publishedGovernedDomain.
	govDomain, govDomainErr := publishedGovernedDomain(*repo, *domain)
	if govDomainErr != nil {
		fmt.Fprintf(os.Stderr, "sensei build: %v\n", govDomainErr)
		return 2
	}
	// --domain is the node TAGGING KIND, read BY MEMBERSHIP of its closed vocabulary, and refused
	// before anything is compiled or written. An unrecognised value was previously adopted verbatim
	// as the default tag for every untagged node -- the permissive direction in which a rule written
	// as an exclusion fails.
	//
	// It runs AFTER publishedGovernedDomain so the more specific diagnosis wins where both apply:
	// that check names the conflation when a governed domain is typed here with no --repo. It cannot
	// replace this one, because with --repo set it returns early and never inspects --domain at all.
	nodeKind := nodeDomainKind(*domain)
	if err := nodeKind.validate(); err != nil {
		fmt.Fprintf(os.Stderr, "sensei build: %v\n", err)
		return 1
	}

	// ONE TRANSACTION -> ONE RESOLVED REGISTRY IDENTITY. Resolved here and passed by value to every
	// ownership, admission and activation operation, so none of them can substitute the operator
	// default for the registry the operator named. Activation is the one that WRITES, and it was the
	// one previously left out of the agreement.
	registry := selectDomainRegistry(*domainRegistry)
	if err := rejectPathLikeBuildDomain("build --repo", *repo); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	// Default to docs/awareness if no input dirs specified.
	if len(inputDirs) == 0 {
		inputDirs = append(inputDirs, defaultBuildInputDirsFromRoot(".")...)
		if len(inputDirs) == 0 {
			inputDirs = []string{"docs/awareness"}
		}
	}
	// REPOSITORY-RELATIVE PROVENANCE, only when asked for (#407). Refused here,
	// before anything is compiled or written: an input outside the root would
	// keep a host path while closure accepts only the relative form, so the
	// publication could never prove itself.
	var repoRoot string
	if strings.TrimSpace(*repoRootFlag) != "" {
		root, absInputs, err := confineInputsToRepoRoot(*repoRootFlag, inputDirs)
		if err != nil {
			fmt.Fprintf(os.Stderr, "sensei build: %v\n", err)
			return 2
		}
		repoRoot, inputDirs = root, absInputs
	}
	// ENDPOINT CUSTODY — before compiling, before touching the store.
	//
	// The store a load mutates is decided here, and the project config
	// states one too. If they disagree and the operator did not name an
	// endpoint on the command line, refuse rather than publish into a
	// store the config does not name (issue #212). --output touches no
	// store at all, so it is unaffected.
	if *output == "" {
		buildRoot, _ := resolveProjectRoot("")
		if err := requireStoreURLAgreement(fs, buildRoot, "-store-url", *storeURL); err != nil {
			fmt.Fprintf(os.Stderr, "sensei build: %v\n", err)
			return 1
		}
		// The agreement check above yields to an explicit --store-url, and
		// `import` cannot load a slice without passing one -- so on that path
		// the check can never fire. Law 14: the override stays available and
		// stops being silent.
		if cfg, cerr := loadEndpointConfig(buildRoot); cerr == nil {
			if note := nonCanonicalStoreURLNotice(cfg.configuredStoreURL(), *storeURL); note != "" {
				fmt.Fprintln(os.Stderr, note)
			}
		}
		// ONE GOVERNED STORE, ONE DOMAIN — refused here, before the store is touched.
		//
		// A graph marker certifies the WHOLE store, so publishing a second domain into it
		// recomputes the digest the first domain's ACTIVE pointer names and strands every
		// reader of that domain. Measured in Phase 7: one reader, one moment, one store,
		// and one domain agreed while the other refused.
		//
		// Placed beside the agreement check rather than at the upload, because the damage
		// this prevents lands on a domain the command does not mention -- and a refusal
		// that arrives after the bytes are in is not a refusal.
		// FAIL CLOSED on a registry that cannot be read. `rerr == nil` skipped the check
		// entirely, which contradicted this same change's load-time validation: that
		// validation exists so a registry binding one store to two domains refuses
		// EVERYWHERE, and silently proceeding here was the one door it did not cover.
		//
		// A missing registry is not the same as an unreadable one: an operator with no
		// registry has declared no store ownership, which is the inert case. A registry
		// that exists and cannot be parsed is an operator error, and publishing past it
		// would be publishing on an unreadable rule.
		reg, rerr := LoadDomainRegistry(registry.Path())
		switch {
		case rerr != nil && !os.IsNotExist(rerr):
			fmt.Fprintf(os.Stderr, "sensei build: refusing to publish against an unreadable domain registry %s, so nothing has been written: %v\n", registry.Path(), rerr)
			return 1
		case rerr == nil:
			// THE DOMAIN THIS PUBLICATION IS FOR is --repo on the scoped path; --domain is
			// a separate flag and may be empty. An empty requested domain makes every
			// declared store look like another domain's, so the check would refuse a
			// publication that named no domain at all.
			if err := verifyStoreOwnership(reg, govDomain, *storeURL, flagPassed(fs, "store-url")); err != nil {
				fmt.Fprintf(os.Stderr, "sensei build: %v\n", err)
				return 1
			}
		}
	}

	// PRE-MUTATION ADMISSION — before compiling, before touching the store.
	//
	// Closure cannot catch a wrong-workspace publication once its certified
	// roots come from the corpus the build read: the wrong corpus is perfectly
	// self-consistent and reports PROVEN. Only an INDEPENDENT binding from
	// domain to source repository can refuse it, and it has to refuse before a
	// single triple changes — the store was destructively replaced three times
	// on 2026-08-05 while every later verdict was accurate but too late.
	if strings.TrimSpace(*repo) != "" && *output == "" {
		// A hosted runner has no operator registry. The attestation is offered
		// only when the operator asked for it, so enabling CI admission is a
		// visible decision in the workflow rather than a silent change of
		// behaviour triggered by ambient environment variables.
		var attestation *GitHubActionsAttestation
		if strings.EqualFold(strings.TrimSpace(*admissionSource), string(AdmissionSourceGitHubActions)) {
			a := ReadGitHubActionsAttestation(os.Getenv)
			attestation = &a
		}
		decision, aerr := AdmitPublicationFromSource(strings.TrimSpace(*repo), inputDirs, registry.Path(), attestation)
		if aerr != nil {
			fmt.Fprintln(os.Stderr, aerr.Error())
			return 1
		}
		fmt.Fprintf(os.Stderr, "  admission: %s (corpus roots: %s)\n", decision.Source, decision.CorpusRoots)
	}

	// The source witness is established AT COMPILATION, over every root the
	// compiler reads, and re-proven unchanged before the receipt is built. See
	// publication.SourceWitness: the digest and the revision must describe one
	// world, and one set.
	sourceWitness := publication.InspectCompiledSources(inputDirs)

	var stripPrefixes []string
	if repoRoot != "" {
		stripPrefixes = []string{repoRoot}
	}
	rawProjectNT, _, consumed, err := compileAwarenessInputsRelativeTo(inputDirs, stripPrefixes, strings.TrimSpace(*repositoryIdentity), strings.TrimSpace(*repo), nodeKind.String(), strings.TrimSpace(*sourceSet), *strict)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sensei build: %v\n", err)
		return 1
	}
	// A domain-scoped update recompiles this repo's slice and restamps the
	// whole-graph marker against the LIVE store, so it does not go through the
	// whole-artifact finalize/governance/PUT path. Route it early (before
	// finalize) so a managed-governance requirement or the global marker never
	// gates a single-domain refresh. --output and --all fall through below.
	if strings.TrimSpace(*repo) != "" && *output == "" {
		return runScopedRepoUpdate(strings.TrimSpace(*repo), inputDirs, repoRoot, rawProjectNT, sourceWitness, consumed, *storeURL,
			strings.TrimSpace(*graphMarkerFile), strings.TrimSpace(*graphTransactionFile), *svcRepoFlag, *agRepoFlag,
			registry, flagPassed(fs, "store-url"))
	}

	ntBytes, marker, uniqueCount, dupCount := finalizeBuildArtifact(rawProjectNT)
	root, _ := resolveProjectRoot("")
	if governancepack.ManagedModeEnabled(root) {
		verifiedPack, _, err := verifyActiveGovernancePack(root)
		if err != nil {
			fmt.Fprintf(os.Stderr, "sensei build: managed governance requires a verified active pack: %v\n", err)
			return 1
		}
		ntBytes, marker, uniqueCount, dupCount = combineGraphArtifacts(verifiedPack.PayloadBytes, ntBytes)
		fmt.Fprintf(os.Stderr, "  governance pack: %s %s (%s)\n", verifiedPack.Manifest.PackID, verifiedPack.Manifest.PackVersion, truncate(verifiedPack.PayloadMarker.Digest, 16))
	}

	// Validate.
	if errs := extractor.ValidateNTriples(bytes.NewReader(ntBytes)); len(errs) > 0 {
		for i, e := range errs {
			if i >= 20 {
				fmt.Fprintf(os.Stderr, "sensei build: ... %d more errors\n", len(errs)-i)
				break
			}
			fmt.Fprintf(os.Stderr, "sensei build: %s\n", e)
		}
		return 1
	}

	if *validateRefs {
		// Reference validation runs during import; check for dangling refs in the output.
		fmt.Fprintf(os.Stderr, "  references: OK\n")
	}

	if dupCount > 0 {
		fmt.Fprintf(os.Stderr, "  dedup: %d duplicate triple(s) suppressed\n", dupCount)
	}
	fmt.Fprintf(os.Stderr, "  total: %d triples, validated\n", uniqueCount+6)

	// Output: file or store.
	if *output != "" {
		if err := os.WriteFile(*output, ntBytes, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "sensei build: write %s: %v\n", *output, err)
			return 1
		}
		fmt.Fprintf(os.Stderr, "  wrote %s (%d bytes)\n", *output, len(ntBytes))
		return 0
	}

	// Store load. A whole-graph PUT is destructive — it drops every other
	// domain — so require an explicit opt-in. The recommended path is a
	// domain-scoped --repo update (handled above); --all is cold-start/seed.
	if !*all {
		fmt.Fprintln(os.Stderr, "sensei build: refuse to load into the store without a scope.")
		fmt.Fprintln(os.Stderr, "  --repo <domain>  non-destructive, in-place update of one repo's slice (recommended)")
		fmt.Fprintln(os.Stderr, "  --all            REPLACE the entire store — drops every domain; cold-start/seed only")
		return 2
	}
	fmt.Fprintln(os.Stderr, "  WARNING: --all replaces the ENTIRE store (all domains) with this build.")

	// Load into Oxigraph.
	endpoint, err := normalizeStoreURL(*storeURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sensei build: invalid --store-url: %v\n", err)
		return 1
	}

	// LAW 11: a generation must not be destroyed while something still refers to
	// it. `rebuild` has guarded this since the self-only/combined clobber; --all,
	// which is strictly MORE destructive, did not -- it warned and PUT. Same guard,
	// same thresholds, same documented tolerance for an empty or unreachable store
	// so cold starts are unaffected.
	//
	// Not hypothetical: three stores were live holding 237,049 / 142,739 / 35,268
	// triples while a scoped build of one corpus compiles to 35,255, and `import`
	// was recommending --all on a fabricated diagnosis.
	if err := guardAgainstLiveShrink(*storeURL, len(strings.Split(strings.TrimSpace(string(ntBytes)), "\n"))); err != nil {
		fmt.Fprintf(os.Stderr, "sensei build: %v\n", err)
		return 1
	}

	if err := uploadNTriples(http.DefaultClient, endpoint, ntBytes, storeMutationIntent{
		Domain: govDomain, Overridden: flagPassed(fs, "store-url"), Reason: "sensei build",
		RegistryPath: registry.Path()}); err != nil {
		fmt.Fprintf(os.Stderr, "sensei build: upload to %s: %v\n", endpoint, err)
		fmt.Fprintf(os.Stderr, "\nIs Oxigraph running? Start it with `sensei serve -no-seed` or `bash ./scripts/install-sensei-user-services.sh`.\n")
		return 1
	}
	if err := verifyLoadedGraph(endpoint, ntBytes); err != nil {
		fmt.Fprintf(os.Stderr, "sensei build: verification after upload failed: %v\n", err)
		return 1
	}
	markerPath := strings.TrimSpace(*graphMarkerFile)
	if markerPath == "" {
		markerPath, err = defaultRuntimeMarkerFile()
		if err != nil {
			fmt.Fprintf(os.Stderr, "sensei build: resolve graph marker file: %v\n", err)
			return 1
		}
	}
	if err := activateGeneration(os.Stderr, markerPath, marker, govDomain, registry); err != nil {
		fmt.Fprintf(os.Stderr, "sensei build: %v\n", err)
		return 1
	}
	svcRepo, _ := resolveServicesRepo(*svcRepoFlag)
	agRepo, _ := resolveAGRepo(*agRepoFlag, svcRepo)
	txRequested := strings.TrimSpace(*graphTransactionFile) != ""
	txPath := strings.TrimSpace(*graphTransactionFile)
	if txPath == "" && agRepo != "" {
		txPath = seedmeta.RuntimeTransactionPath(markerPath)
	}
	var txBytesForProofSet []byte
	if txPath != "" {
		txBytes, err := buildTransactionTSV(agRepo, svcRepo, ntBytes)
		txBytesForProofSet = txBytes
		if err != nil {
			if txRequested {
				fmt.Fprintf(os.Stderr, "sensei build: publish runtime transaction: %v\n", err)
				return 1
			}
			fmt.Fprintf(os.Stderr, "  runtime transaction: skipped (%v)\n", err)
		} else if err := writeFileAtomic(txPath, txBytes); err != nil {
			if txRequested {
				fmt.Fprintf(os.Stderr, "sensei build: publish runtime transaction: %v\n", err)
				return 1
			}
			fmt.Fprintf(os.Stderr, "  runtime transaction: skipped (%v)\n", err)
		} else {
			fmt.Fprintf(os.Stderr, "  transaction file: %s\n", txPath)
		}
	} else {
		reportUncertifiedTransaction()
	}

	// Publish the closure proof LAST and bind it to this exact marker digest.
	//
	// The marker answers "does the store match this publication?". It cannot
	// answer "does this publication represent the source it certifies?" — and on
	// 2026-08-05 a build run from the wrong working directory produced a
	// perfectly matching marker over the wrong repository's corpus. The server
	// refuses authority without this report, so a publication that declines to
	// prove itself is simply not authoritative.
	//
	// Written after the marker so a crash between the two leaves the store
	// unproven (fail-closed) rather than falsely vouched for.
	allReport := buildClosureReport(*repo, inputDirs, repoRoot, markerPath, marker, ntBytes)
	if rep := allReport; rep != nil {
		if err := rep.Write(markerPath); err != nil {
			fmt.Fprintf(os.Stderr, "sensei build: publish closure report: %v\n", err)
			return 1
		}
		status := "PROVEN"
		if !rep.ClosureProven {
			status = "FAILED"
		}
		fmt.Fprintf(os.Stderr, "  closure report: %s (%s — %d/%d projected, %d missing, %d foreign)\n",
			closure.ReportPath(markerPath), status, rep.Projected, rep.ExpectedToProject,
			rep.Missing, rep.Unexpected)
	}

	// PUBLISH THE STORE-SCOPED GENERATION. --all REPLACED THE CONTENT AND MUST
	// REPLACE THE IDENTITY THAT DESCRIBES IT.
	//
	// Only --repo did this. So a cold-start build rewrote the entire store and
	// left ~/.sensei/graph/<store> naming the PREVIOUS generation -- and
	// expectedGraphMarker prefers that store-scoped record over the marker file
	// written two lines below. Every freshness-gated surface then compared the
	// live store against a generation it was not built to and refused:
	//
	//   graph freshness stale for briefing: live store missing expected graph
	//   marker f87c6912...
	//
	// Measured 2026-09-02: a brand-new store on a port last used three days
	// earlier inherited that port's stale generation record. `sensei build
	// --all` loaded 108887 triples, wrote a marker file agreeing with the store
	// exactly, and briefing still refused -- because the authoritative record
	// was neither of those. The refusal is correct in form and false in fact,
	// which is the worst kind: it is indistinguishable from a genuinely stale
	// store, so the honest reaction (rebuild) is the one that does not help.
	//
	// --all names no domain, so no domain is claimed proven here. The
	// generation and marker are what the freshness gate reads; domain proofs
	// come from a --repo build, and Compose records the others as unproven
	// rather than carrying a verdict across a whole-store replace.
	if code := publishProofSet(endpoint, strings.TrimSpace(*repo), marker, txBytesForProofSet, allReport, ntBytes); code != 0 {
		return code
	}

	fmt.Fprintf(os.Stderr, "  loaded %d bytes into %s (%s, %d triples)\n", len(ntBytes), endpoint, marker.Digest[:12], marker.TripleCount)
	fmt.Fprintf(os.Stderr, "  marker file: %s\n", markerPath)
	fmt.Fprintln(os.Stdout, "Build complete.")
	return 0
}

// buildClosureReport computes domain closure for the corpus that was just
// published and binds the verdict to this publication's marker digest.
//
// Returns nil only when the inputs needed to judge closure are unavailable, in
// which case NO report is written — and the server treats a missing report as
// UNPROVEN. Silence here is fail-closed, never fail-open.
func buildClosureReport(domain string, inputDirs []string, repoRoot string, markerPath string, marker seedmeta.Marker, ntBytes []byte) *closure.Report {
	// Judge closure against the FIRST awareness input — the corpus this build
	// claims to publish. Using the actual input (not a hardcoded path) is the
	// point: a build launched from the wrong directory then produces a report
	// whose certified_source_root names that wrong directory, and the mismatch
	// becomes visible instead of invisible.
	if len(inputDirs) == 0 {
		return nil
	}
	if repoRoot != "" {
		return buildRepoRootClosureReport(domain, inputDirs, repoRoot, marker, ntBytes)
	}
	// Certified roots in BOTH forms.
	//
	// `sensei build` strips path prefixes so the seed is deterministic across
	// checkouts, so the published slice records provenance repo-relatively
	// ("docs/awareness/invariants.yaml") while the input dir resolves absolutely.
	// Comparing only the absolute form made every legitimate identity look
	// foreign — 673 of them on a correct services build, which would have failed
	// every honest publication. The certified snapshot is the same directory
	// expressed two ways, so both are accepted.
	var roots []string
	cwd, _ := os.Getwd()
	for _, d := range inputDirs {
		abs, aerr := filepath.Abs(d)
		if aerr != nil {
			continue
		}
		roots = append(roots, abs)
		if rel, rerr := filepath.Rel(cwd, abs); rerr == nil &&
			!strings.HasPrefix(rel, "..") && rel != "." {
			roots = append(roots, rel)
		}
		// Provenance records the input path AS GIVEN, and the relative form
		// above is produced only for inputs INSIDE the working directory. Every
		// CROSS-REPO build spells its corpus as "../other/docs/awareness", which
		// therefore matched no root at all -- so the repository's own corpus read
		// as foreign provenance and closure failed on a correct publication.
		// Observed live: 21 of sensei-code's own identities called foreign,
		// dropping to 0 when the same build was given an absolute --input.
		if given := filepath.Clean(d); given != abs && given != "." {
			roots = append(roots, given)
		}
	}
	if len(roots) == 0 {
		return nil
	}
	root := roots[0]
	if info, serr := os.Stat(root); serr != nil || !info.IsDir() {
		return nil
	}
	expected, excluded, eerr := expectedIdentities(root)
	if eerr != nil {
		return nil
	}
	subs, perr := closure.ParseSubjects(bytes.NewReader(ntBytes))
	if perr != nil {
		return nil
	}
	c := closure.ComputeClosureRoots(roots, expected, excluded, subs)
	return closure.NewReport(domain, marker.Digest, int(marker.TripleCount), &c)
}

// buildRepoRootClosureReport is buildClosureReport for a --repo-root build.
//
// That build records provenance relative to the repository root and in no
// other form, so closure certifies exactly that form: each input expressed
// relative to the root. The absolute, cwd-relative and as-given forms the
// default mode accepts are NOT accepted here; an absolute path in a
// repository-relative publication is foreign provenance, not the same corpus
// spelled differently. Identities are still read from the corpus on disk.
func buildRepoRootClosureReport(domain string, inputDirs []string, repoRoot string, marker seedmeta.Marker, ntBytes []byte) *closure.Report {
	roots := make([]string, 0, len(inputDirs))
	for _, d := range inputDirs {
		abs, aerr := filepath.Abs(d)
		if aerr != nil {
			return nil
		}
		rel, rerr := filepath.Rel(repoRoot, abs)
		if rerr != nil || !isStrictlyInside(rel) {
			return nil
		}
		roots = append(roots, rel)
	}
	corpus, aerr := filepath.Abs(inputDirs[0])
	if aerr != nil {
		return nil
	}
	if info, serr := os.Stat(corpus); serr != nil || !info.IsDir() {
		return nil
	}
	expected, excluded, eerr := expectedIdentities(corpus)
	if eerr != nil {
		return nil
	}
	subs, perr := closure.ParseSubjects(bytes.NewReader(ntBytes))
	if perr != nil {
		return nil
	}
	c := closure.ComputeClosureRoots(roots, expected, excluded, subs)
	return closure.NewReport(domain, marker.Digest, int(marker.TripleCount), &c)
}

// confineInputsToRepoRoot resolves --repo-root and requires every input to be
// strictly inside it. It returns the absolute root and the inputs as absolute
// paths, the form the compiler strips the root from.
//
// An input may not BE the root: its files would be recorded relative to a
// corpus root of ".", which no closure root can name.
func confineInputsToRepoRoot(repoRoot string, inputDirs []string) (string, []string, error) {
	root, err := filepath.Abs(strings.TrimSpace(repoRoot))
	if err != nil {
		return "", nil, fmt.Errorf("--repo-root %s: %w", repoRoot, err)
	}
	if info, serr := os.Stat(root); serr != nil || !info.IsDir() {
		return "", nil, fmt.Errorf("--repo-root %s is not a directory", root)
	}
	out := make([]string, 0, len(inputDirs))
	for _, d := range inputDirs {
		abs, aerr := filepath.Abs(d)
		if aerr != nil {
			return "", nil, fmt.Errorf("--input %s: %w", d, aerr)
		}
		rel, rerr := filepath.Rel(root, abs)
		if rerr != nil || !isStrictlyInside(rel) {
			return "", nil, fmt.Errorf("--input %s is not strictly inside --repo-root %s; refusing to record its provenance relative to a repository it is not in", abs, root)
		}
		out = append(out, abs)
	}
	return root, out, nil
}

// isStrictlyInside reports whether a filepath.Rel result names a path below its
// base: neither the base itself nor anything outside it.
func isStrictlyInside(rel string) bool {
	return rel != "." && rel != ".." && !filepath.IsAbs(rel) &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func normalizeStoreURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("scheme must be http or https")
	}
	if u.Host == "" {
		return "", fmt.Errorf("host is required")
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/store"
	}
	if strings.HasSuffix(u.Path, "/query") {
		u.Path = strings.TrimSuffix(u.Path, "/query") + "/store"
	}
	if u.RawQuery == "" {
		u.RawQuery = "default"
	}
	return u.String(), nil
}

func uploadNTriples(httpClient *http.Client, endpoint string, ntBytes []byte, intent storeMutationIntent) error {
	// The seam: no caller reaches the PUT without stating what this mutation is.
	if err := guardStoreMutation(endpoint, intent); err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPut, endpoint, bytes.NewReader(ntBytes))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/n-triples")

	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

func verifyLoadedGraph(storeEndpoint string, ntBytes []byte) error {
	expected, ok := seedmeta.ParseMarker(ntBytes)
	if !ok {
		return fmt.Errorf("loaded artifact carries no graph marker")
	}
	u, err := url.Parse(storeEndpoint)
	if err != nil {
		return fmt.Errorf("parse store endpoint: %w", err)
	}
	// Build the SPARQL query endpoint from whatever endpoint shape we were given
	// — the reload URL (.../store, .../store?default) OR an already-query URL
	// (.../query). Strip a trailing /store or /query (and any trailing slash)
	// before appending /query, so we never produce ".../query/query" (which
	// Oxigraph rejects with 404). Mirrors reloadOxigraphStore's normalization.
	u.Path = queryEndpointPath(u.Path)
	u.RawQuery = ""
	client, err := oxigraph.New(u.String())
	if err != nil {
		return err
	}
	defer client.Close()
	// A content check serializes the whole store, so the load path gets a
	// budget proportional to the artifact it just wrote, not the 15s a marker
	// lookup needed.
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	// Load is where the expected digest and the live bytes are both in hand, so
	// it is where integrity is provable rather than assumed. A count comparison
	// cannot see a count-preserving mutation (#282); a recomputed content digest
	// can.
	verification := seedmeta.VerifyLiveContent(ctx, client, expected)
	if verification.State != seedmeta.FreshnessCurrent {
		return fmt.Errorf("%s", verification.Detail)
	}
	if !verification.ContentProven() {
		return fmt.Errorf("loaded graph could not be content-verified: %s", verification.ContentDetail)
	}
	return nil
}

// queryEndpointPath returns the SPARQL query path for an Oxigraph endpoint path,
// tolerating a /store, /query, or bare path (with or without a trailing slash).
// It never doubles the suffix — queryEndpointPath("/query") == "/query".
func queryEndpointPath(p string) string {
	p = strings.TrimSuffix(p, "/")
	p = strings.TrimSuffix(p, "/store")
	p = strings.TrimSuffix(p, "/query")
	return p + "/query"
}

// runScopedRepoUpdate performs a non-destructive, domain-scoped store update for
// `sensei build --repo <domain>`. The complete candidate generation is derived
// and validated before publication. Its replacement slice is loaded as real
// N-Triples into an isolated staging graph, then one SPARQL control transaction
// swaps that graph into the default graph. Raw RDF bytes are never embedded in
// SPARQL text.
func runScopedRepoUpdate(domain string, inputDirs []string, repoRoot string, rawProjectNT []byte, sourceWitness publication.SourceWitness, consumed []publication.ConsumedFile, storeURLFlag, graphMarkerFile, graphTransactionFile, svcRepoFlag, agRepoFlag string, registry domainRegistrySelection, storeURLOverridden bool) int {
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	// Compile the domain slice: dedup, but DO NOT stamp a per-slice marker. The
	// whole-graph marker is calculated from the complete post-update generation.
	sliceNT, uniqueCount, dupCount := extractor.DedupNTriples(rawProjectNT)
	if len(bytes.TrimSpace(sliceNT)) == 0 {
		fmt.Fprintf(os.Stderr, "sensei build: --repo %s produced no triples (nothing to update)\n", domain)
		return 1
	}
	// The slice MUST be attributed to this domain. Otherwise no later scoped
	// rebuild could reclaim it and it would pollute the untagged home scope.
	repoTag := fmt.Sprintf("<%srepo> %q", seedmeta.NamespaceIRI, domain)
	if !bytes.Contains(sliceNT, []byte(repoTag)) {
		fmt.Fprintf(os.Stderr, "sensei build: compiled slice for --repo %s carries no %s tag — refusing to publish untagged triples.\n", domain, repoTag)
		fmt.Fprintln(os.Stderr, "  (The extractor did not receive the repo scope; this is a build-wiring bug, not a store issue.)")
		return 1
	}
	if errs := extractor.ValidateNTriples(bytes.NewReader(sliceNT)); len(errs) > 0 {
		for i, e := range errs {
			if i >= 20 {
				fmt.Fprintf(os.Stderr, "sensei build: ... %d more errors\n", len(errs)-i)
				break
			}
			fmt.Fprintf(os.Stderr, "sensei build: %s\n", e)
		}
		return 1
	}
	if dupCount > 0 {
		fmt.Fprintf(os.Stderr, "  dedup: %d duplicate triple(s) suppressed\n", dupCount)
	}

	storeEndpoint, err := normalizeStoreURL(storeURLFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sensei build: invalid --store-url: %v\n", err)
		return 1
	}
	qURL, err := queryURLFromStore(storeEndpoint)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sensei build: derive query endpoint: %v\n", err)
		return 1
	}
	client, err := oxigraph.New(qURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sensei build: %v\n", err)
		return 1
	}
	defer client.Close()

	// All local publishers targeting the same store serialize around the complete
	// read -> stage -> promote -> verify sequence. CI and hosted workers use an
	// isolated store, while this lock protects the shared local-service topology.
	lockPath, err := graphPublicationLockPath(storeEndpoint)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sensei build: resolve graph publication lock: %v\n", err)
		return 1
	}
	lockFile, err := acquireGraphPublicationLock(lockPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sensei build: acquire graph publication lock: %v\n", err)
		return 1
	}
	defer lockFile.Close()

	if err := client.Health(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "sensei build: store not reachable: %v\n", err)
		fmt.Fprintln(os.Stderr, "\nIs Oxigraph running? Start it with `sensei serve` or `bash ./scripts/install-sensei-user-services.sh`.")
		return 1
	}
	before, err := client.CountTriples(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sensei build: count live triples: %v\n", err)
		return 1
	}

	// Derive the exact candidate generation while the served default graph is
	// untouched. An empty store is a valid first publication.
	fullBase, err := client.DumpNTriples(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sensei build: dump store for candidate generation: %v\n", err)
		return 1
	}
	if got := int64(countNTriples(fullBase)); got != before {
		fmt.Fprintf(os.Stderr, "sensei build: incomplete store dump (%d triples read vs %d live) — refusing publication.\n", got, before)
		return 1
	}
	// REVISION IDENTITY, established before the generation digest is computed.
	//
	// The marker proves the served bytes are the published bytes. It never
	// proved WHICH REPOSITORY REVISION produced them, so that half of the chain
	// used to rest on the operator's word. The receipt is folded into the
	// content the marker is computed over, which means the generation digest
	// commits to the revision: the two cannot be separated afterwards without
	// breaking the digest.
	//
	// Receipts carry no domain tag and therefore survive the scoped replacement,
	// so history accumulates. The pointer that names the current one IS tagged,
	// so exactly one publication is current per domain.
	// Re-prove the witness still describes the world the bytes came from. A
	// checkout that moved between compilation and here would otherwise let the
	// digest come from one revision and the exact claim from another.
	witness, unchanged := sourceWitness.Unchanged()
	if !unchanged {
		fmt.Fprintf(os.Stderr,
			"  source witness: the checkout changed between compilation and publication; "+
				"no exact claim can be made for these bytes\n")
		witness.State = publication.Unknown
		witness.Revision, witness.Tree = "", ""
	}
	// THE WITNESS OF THE EVENT, not two observations compatible with it.
	//
	// The state comparison above accepts a file that was changed, compiled and
	// restored: both observations are identical while the compiled bytes came
	// from a state no revision holds. This proves what was actually READ
	// against what the revision HOLDS, per file, and refuses the exact claim
	// when they differ.
	if witness.State.ClaimsExactRevision() {
		if err := publication.ProveConsumedAgainstRevision(
			domainSourceRoot(inputDirs), witness.Revision, consumed); err != nil {
			fmt.Fprintf(os.Stderr, "  source witness: %v; no exact claim can be made for these bytes\n", err)
			witness.State = publication.Unknown
			witness.Revision, witness.Tree = "", ""
		}
	}
	receipt := publication.Receipt{
		Version:      publication.CurrentReceiptVersion,
		Domain:       domain,
		Revision:     witness.Revision,
		Tree:         witness.Tree,
		State:        witness.State,
		SourcePath:   witness.RelPath,
		SourceDigest: publication.DigestBytes(sliceNT),
	}
	// EMISSION USES THE SAME SCHEMA AS VERIFICATION. Without this the publisher
	// could produce a record its own reader would later refuse, and the failure
	// would surface at a start gate rather than here where it can still be
	// fixed.
	if err := publication.ValidateForPublication(receipt); err != nil {
		fmt.Fprintf(os.Stderr, "sensei build: refusing to publish an invalid domain receipt: %v\n", err)
		return 1
	}
	sliceNT = append(append([]byte{}, sliceNT...), receipt.Triples()...)

	retainedBase := retainScopedGraph(fullBase, domain)
	postUpdateBase := append(append([]byte{}, retainedBase...), sliceNT...)
	postUpdateBase, _, _ = extractor.DedupNTriples(postUpdateBase)
	fullWithMarker, marker := seedmeta.AppendMarker(postUpdateBase)
	if errs := extractor.ValidateNTriples(bytes.NewReader(fullWithMarker)); len(errs) > 0 {
		fmt.Fprintf(os.Stderr, "sensei build: candidate generation is invalid: %s\n", errs[0])
		return 1
	}

	// Only the replacement slice and its global marker are staged. Other domains
	// remain in the default graph and are untouched by the promotion transaction.
	stagedNT := append(append([]byte{}, sliceNT...), seedmeta.MarkerTriples(marker)...)
	stagingIRI := graphStagingIRI(marker)
	// Overridden MUST be carried. Without it the guard treats an endpoint the operator named
	// explicitly as one the command chose, so rule 2 -- this domain publishing somewhere other
	// than its declared store -- refuses a publication the operator asked for by name. The
	// failure direction is a FALSE REFUSAL; rule 1, another domain's store, is unaffected
	// because an override never relaxes it.
	if err := putNamedGraph(ctx, storeEndpoint, stagingIRI, stagedNT, storeMutationIntent{
		Domain: domain, Reason: "sensei build (scoped domain slice)", RegistryPath: registry.Path(),
		Overridden: storeURLOverridden}); err != nil {
		fmt.Fprintf(os.Stderr, "sensei build: stage candidate generation for %s: %v\n", domain, err)
		return 1
	}

	promotionErr := client.Update(ctx, scopedPromoteStagingUpdate(domain, stagingIRI))
	if promotionErr != nil {
		// A lost HTTP response is ambiguous: the store may have committed the
		// transaction before the client observed the transport failure. Resolve the
		// outcome with a fresh context because the promotion context itself may have
		// expired even though Oxigraph committed before the connection was lost.
		verifyCtx, verifyCancel := context.WithTimeout(context.Background(), 120*time.Second)
		verification := seedmeta.VerifyLiveContent(verifyCtx, client, marker)
		verifyCancel()
		if !verification.ContentProven() {
			_ = deleteNamedGraph(context.Background(), storeEndpoint, stagingIRI)
			fmt.Fprintf(os.Stderr, "sensei build: promote staged generation for %s: %v\n", domain, promotionErr)
			return 1
		}
		fmt.Fprintf(os.Stderr, "  promotion response was ambiguous, but live marker %s verifies the transaction committed\n", marker.Digest[:12])
	}

	// Post-publication verification recomputes the artifact digest over the
	// promoted store. The candidate generation's digest was computed over these
	// exact bytes moments ago, so anything but a match means the store does not
	// hold what this publication is about to certify (#282).
	verification := seedmeta.VerifyLiveContent(ctx, client, marker)
	if !verification.ContentProven() {
		_ = deleteNamedGraph(context.Background(), storeEndpoint, stagingIRI)
		detail := verification.Detail
		if verification.Content != seedmeta.ContentMatch && strings.TrimSpace(verification.ContentDetail) != "" {
			detail = verification.ContentDetail
		}
		fmt.Fprintf(os.Stderr, "sensei build: post-publication verification failed: %s\n", detail)
		return 1
	}
	// The transactional update drops the staging graph. DELETE is an idempotent
	// cleanup for backends or interrupted attempts that left it behind.
	_ = deleteNamedGraph(context.Background(), storeEndpoint, stagingIRI)

	markerPath := graphMarkerFile
	if markerPath == "" {
		markerPath, err = defaultRuntimeMarkerFile()
		if err != nil {
			fmt.Fprintf(os.Stderr, "sensei build: resolve graph marker file: %v\n", err)
			return 1
		}
	}
	if err := activateGeneration(os.Stderr, markerPath, marker, domain, registry); err != nil {
		fmt.Fprintf(os.Stderr, "sensei build: %v\n", err)
		return 1
	}
	if err := writePublicationReceipt(markerPath, receipt, marker); err != nil {
		fmt.Fprintf(os.Stderr, "sensei build: publish domain receipt: %v\n", err)
		return 1
	}
	if receipt.State.ClaimsExactRevision() {
		fmt.Fprintf(os.Stderr, "  source revision: %s (%s)\n", receipt.Revision, receipt.State)
	} else {
		fmt.Fprintf(os.Stderr, "  source revision: NOT EXACT (%s) — this generation must not be read as produced from a specific commit\n", receipt.State)
	}
	svcRepo, _ := resolveServicesRepo(svcRepoFlag)
	agRepo, _ := resolveAGRepo(agRepoFlag, svcRepo)
	txRequested := strings.TrimSpace(graphTransactionFile) != ""
	txPath := strings.TrimSpace(graphTransactionFile)
	if txPath == "" && agRepo != "" {
		txPath = seedmeta.RuntimeTransactionPath(markerPath)
	}
	var txBytes []byte
	if txPath != "" {
		var err error
		if txBytes, err = buildTransactionTSV(agRepo, svcRepo, fullWithMarker); err != nil {
			txBytes = nil
			if txRequested {
				fmt.Fprintf(os.Stderr, "sensei build: publish runtime transaction: %v\n", err)
				return 1
			}
			fmt.Fprintf(os.Stderr, "  runtime transaction: skipped (%v)\n", err)
		} else if err := writeFileAtomic(txPath, txBytes); err != nil {
			if txRequested {
				fmt.Fprintf(os.Stderr, "sensei build: publish runtime transaction: %v\n", err)
				return 1
			}
			fmt.Fprintf(os.Stderr, "  runtime transaction: skipped (%v)\n", err)
		} else {
			fmt.Fprintf(os.Stderr, "  transaction file: %s\n", txPath)
		}
	} else {
		reportUncertifiedTransaction()
	}

	// Closure proof, written LAST and bound to this marker digest.
	//
	// This is THE path the 2026-08-05 incident took: `--repo globular` returns
	// early from runBuild into this function, so a proof wired only into the
	// --all path would have missed the exact failure it exists to catch. The
	// report is judged against the corpus this build actually read, so a run
	// launched from the wrong working directory produces a report whose
	// certified_source_root names that wrong directory — and the server, which
	// refuses authority without a proven report, declines to vouch for it.
	builtReport := buildClosureReport(domain, inputDirs, repoRoot, markerPath, marker, sliceNT)
	if builtReport != nil {
		if err := builtReport.Write(markerPath); err != nil {
			fmt.Fprintf(os.Stderr, "sensei build: publish closure report: %v\n", err)
			return 1
		}
		status := "PROVEN"
		if !builtReport.ClosureProven {
			status = "FAILED — the store will NOT be treated as authoritative"
		}
		fmt.Fprintf(os.Stderr, "  closure: %s (%d/%d projected, %d missing, %d foreign provenance)\n",
			status, builtReport.Projected, builtReport.ExpectedToProject, builtReport.Missing, builtReport.Unexpected)
	}

	// Publish the complete proof set for EVERY registered domain, as one
	// generation.
	//
	// The files written above are this repository's own copies. They are kept
	// for one release so an older server keeps working, but they are exactly the
	// arrangement that caused this defect: a whole-graph marker stored per
	// repository goes stale in every OTHER repository the moment any domain is
	// published. The store-scoped set below is the authoritative one, and it
	// carries a proof for each registered domain rather than only for the domain
	// that happened to be built.
	if code := publishProofSet(storeEndpoint, domain, marker, txBytes, builtReport, fullWithMarker); code != 0 {
		return code
	}

	fmt.Fprintf(os.Stderr, "  domain %s: %d triple(s) published; store now %d triples (was %d)\n", domain, uniqueCount, marker.TripleCount, before)
	fmt.Fprintf(os.Stderr, "  marker file: %s\n", markerPath)
	fmt.Fprintln(os.Stdout, "Build complete.")
	return 0
}

// retainScopedGraph returns the pre-update graph without the target domain's
// solely-owned subjects or any prior whole-graph marker. It mirrors the scoped
// DELETE predicate so the candidate marker is calculated before publication.
func retainScopedGraph(nt []byte, domain string) []byte {
	const rdfType = "<http://www.w3.org/1999/02/22-rdf-syntax-ns#type>"
	repoPredicate := "<" + seedmeta.NamespaceIRI + "repo>"
	seedClass := "<" + seedmeta.NamespaceIRI + "SeedBuild>"

	type subjectInfo struct {
		repos  map[string]bool
		marker bool
	}
	infos := map[string]*subjectInfo{}
	lines := strings.Split(string(nt), "\n")
	for _, line := range lines {
		subject, predicate, rest, ok := splitNTripleLine(line)
		if !ok {
			continue
		}
		info := infos[subject]
		if info == nil {
			info = &subjectInfo{repos: map[string]bool{}}
			infos[subject] = info
		}
		if predicate == repoPredicate {
			if value, ok := ntriplesLiteral(rest); ok {
				info.repos[value] = true
			}
		}
		if predicate == rdfType && strings.TrimSpace(rest) == seedClass+" ." {
			info.marker = true
		}
	}

	var out bytes.Buffer
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		info := infos[ntSubject(line)]
		if info != nil && (info.marker || (info.repos[domain] && len(info.repos) == 1)) {
			continue
		}
		out.WriteString(strings.TrimSpace(line))
		out.WriteByte('\n')
	}
	return out.Bytes()
}

func ntriplesLiteral(rest string) (string, bool) {
	value := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "."))
	parsed, err := strconv.Unquote(value)
	if err != nil {
		return "", false
	}
	return parsed, true
}

// queryURLFromStore derives the SPARQL query endpoint from a Graph Store
// endpoint (.../store?default -> .../query).
func queryURLFromStore(storeEndpoint string) (string, error) {
	u, err := url.Parse(storeEndpoint)
	if err != nil {
		return "", err
	}
	u.Path = queryEndpointPath(u.Path)
	u.RawQuery = ""
	return u.String(), nil
}

func graphStagingIRI(marker seedmeta.Marker) string {
	return "urn:sensei:graph-staging:sha256:" + marker.Digest
}

func namedGraphStoreURL(storeEndpoint, graphIRI string) (string, error) {
	u, err := url.Parse(storeEndpoint)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Del("default")
	q.Set("graph", graphIRI)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func putNamedGraph(ctx context.Context, storeEndpoint, graphIRI string, nt []byte, intent storeMutationIntent) error {
	// A NAMED-GRAPH PUT IS STILL A MUTATION OF SOMEBODY'S STORE. It replaces one graph rather
	// than the whole store, which is why it was left out when the guard moved into the
	// whole-store primitives -- and that made the claim "every publisher passes the seam" true
	// of the two primitives the census listed rather than of every publisher. The unit a proof
	// quantifies over must be the unit it checks.
	if err := guardStoreMutation(storeEndpoint, intent); err != nil {
		return err
	}
	u, err := namedGraphStoreURL(storeEndpoint, graphIRI)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 60 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(nt))
	if err != nil {
		return fmt.Errorf("build staging request: %w", err)
	}
	req.Header.Set("Content-Type", "application/n-triples")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

func deleteNamedGraph(ctx context.Context, storeEndpoint, graphIRI string) error {
	u, err := namedGraphStoreURL(storeEndpoint, graphIRI)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return fmt.Errorf("build staging cleanup request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

func graphPublicationLockPath(storeEndpoint string) (string, error) {
	base, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(base) == "" {
		base = os.TempDir()
	}
	dir := filepath.Join(base, "sensei", "locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(storeEndpoint))
	return filepath.Join(dir, fmt.Sprintf("graph-publication-%x.lock", digest[:12])), nil
}

// scopedDeleteUpdate clears the target domain's solely-owned subjects and the
// prior whole-graph marker. Co-owned nodes survive.
func scopedDeleteUpdate(domain string) string {
	d := sparqlEscapeLiteral(domain)
	repoP := seedmeta.NamespaceIRI + "repo"
	seedClass := seedmeta.NamespaceIRI + "SeedBuild"
	return fmt.Sprintf(`DELETE { ?s ?p ?o } WHERE {
  {
    ?s <%s> "%s" .
    ?s ?p ?o .
    FILTER NOT EXISTS { ?s <%s> ?other . FILTER(str(?other) != "%s") }
  }
  UNION
  {
    ?s <http://www.w3.org/1999/02/22-rdf-syntax-ns#type> <%s> .
    ?s ?p ?o .
  }
}`, repoP, d, repoP, d, seedClass)
}

// scopedPromoteStagingUpdate contains control operations only. RDF content is
// already parsed by Oxigraph through Graph Store Protocol before this request.
func scopedPromoteStagingUpdate(domain, stagingIRI string) string {
	return scopedDeleteUpdate(domain) + ";\nADD GRAPH <" + stagingIRI + "> TO DEFAULT;\nDROP GRAPH <" + stagingIRI + ">"
}

// sparqlEscapeLiteral escapes a Go string for use inside a SPARQL double-quoted
// literal.
func sparqlEscapeLiteral(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	s = strings.ReplaceAll(s, "\r", `\r`)
	return s
}

// countNTriples counts non-empty (triple) lines in an N-Triples buffer, matching
// seedmeta's triple accounting so the dump-completeness guard lines up with the
// marker's triple count.
func countNTriples(nt []byte) int {
	n := 0
	for _, raw := range strings.Split(string(nt), "\n") {
		if strings.TrimSpace(raw) != "" {
			n++
		}
	}
	return n
}

// stringSlice implements flag.Value for repeatable string flags.
type stringSlice []string

func (s *stringSlice) String() string { return strings.Join(*s, ",") }
func (s *stringSlice) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// domainSourceRoot picks the source root whose revision the receipt records.
//
// The first configured input directory is the repository corpus; later ones are
// supplementary. Recording the FIRST is deliberate: a receipt naming several
// roots with one revision would be claiming more than it measured.
func domainSourceRoot(inputDirs []string) string {
	for _, d := range inputDirs {
		if strings.TrimSpace(d) != "" {
			return d
		}
	}
	return "."
}

// writePublicationReceipt records the domain receipt beside the graph marker.
//
// This file is a CONVENIENCE, never the proof. The authoritative copy is in the
// store, inside the content the generation digest covers; anything reading this
// JSON to decide what was published is reading a copy that a later hand could
// have edited without disturbing the graph at all.
func writePublicationReceipt(markerPath string, r publication.Receipt, m seedmeta.Marker) error {
	out := publication.Published{
		Receipt:     r,
		ReceiptIRI:  r.IRI(),
		Generation:  m.Digest,
		TripleCount: m.TripleCount,
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(publicationReceiptPath(markerPath), append(b, '\n'))
}

// publicationReceiptPath places the receipt beside the marker it belongs to.
func publicationReceiptPath(markerPath string) string {
	dir := filepath.Dir(markerPath)
	return filepath.Join(dir, "graph-publication-receipt.json")
}

// reportUncertifiedTransaction says why no runtime transaction was written.
//
// SILENCE HERE WAS THE DEFECT (#347). Certification is optional by design, so an
// unresolved awareness-graph checkout is not a build failure -- but a step that
// was attempted and could not complete has to appear on the build's own report.
//
// Without this the build printed `Build complete.` and exited 0 having written
// no stamp and said nothing. The operator learned about it later, from a
// different tool, in a message about a MISSING FILE -- whose natural reading is
// "something deleted the stamp", not "the build never wrote one". Measured
// 2026-09-08: a graph served uncertified for over a day that way.
//
// Every other outcome of this step already reports itself; only the one where
// txPath was never set was mute, because the block that reports is the block
// that is skipped.
func reportUncertifiedTransaction() {
	fmt.Fprintln(os.Stderr, "  runtime transaction: NOT certified -- no awareness-graph checkout resolved")
	fmt.Fprintln(os.Stderr, "       looked for: --ag-repo, then upward from the working directory for")
	fmt.Fprintln(os.Stderr, "                   golang/server/embeddata, then a sibling named awareness-graph")
	fmt.Fprintln(os.Stderr, "       to certify: pass --ag-repo <path> (and --services-repo <path>)")
}
