// SPDX-License-Identifier: AGPL-3.0-only

package main

// Issue #407: `sensei import --store-url` published host-specific authoredIn
// ("/abs/host/path/docs/awareness/...") into the live store, because the build
// it invokes had no repository-relative mode. `sensei build --repo-root <dir>`
// is that mode: every input must lie inside the root, provenance is recorded
// relative to it, and closure judges exactly that form. A build without the
// flag is unchanged, byte for byte.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/globulario/sensei/golang/closure"
	"github.com/globulario/sensei/golang/seedmeta"
)

const authoredInPredicate = "<https://globular.io/awareness#authoredIn>"

// authoredInValues returns every authoredIn literal in nt.
func authoredInValues(nt []byte) []string {
	var out []string
	for _, line := range strings.Split(string(nt), "\n") {
		_, p, rest, ok := splitNTripleLine(line)
		if !ok || p != authoredInPredicate {
			continue
		}
		if v, ok := ntriplesLiteral(rest); ok {
			out = append(out, v)
		}
	}
	return out
}

// fakeScopedStore is an in-memory store that accepts a scoped publication and
// records the staged slice, the same protocol the scoped build tests fake.
func fakeScopedStore(t *testing.T, domain string) (*httptest.Server, *[]byte) {
	t.Helper()
	currentLive, _ := seedmeta.AppendMarker([]byte(
		"<https://example.test/other> <https://globular.io/awareness#repo> \"github.com/test/other\" .\n"))
	var staged []byte
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/store" && r.Method == http.MethodGet && r.URL.Query().Has("default"):
			w.Header().Set("Content-Type", "application/n-triples")
			_, _ = w.Write(currentLive)
		case r.URL.Path == "/store" && r.Method == http.MethodPut && r.URL.Query().Get("graph") != "":
			staged, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/store" && r.Method == http.MethodDelete && r.URL.Query().Get("graph") != "":
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/update":
			currentLive = append(retainScopedGraph(currentLive, domain), staged...)
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/query":
			body := readQueryBody(t, r)
			if strings.Contains(body, "ASK") {
				w.Header().Set("Content-Type", "application/sparql-results+json")
				_, _ = w.Write([]byte(`{"head":{},"boolean":true}`))
				return
			}
			writeVerificationQuery(t, w, currentLive, body)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(ts.Close)
	return ts, &staged
}

// (1) The defect itself, end to end through the real import command.
func TestImportStoreURLPublishesOnlyRepositoryRelativeAuthoredIn(t *testing.T) {
	checkout := freshRepo(t, freshDomain)
	freshRegistry(t)
	ts, staged := fakeScopedStore(t, freshDomain)
	marker := filepath.Join(t.TempDir(), "graph-authority.json")

	code, so, se := captureStdoutStderr(t, func() int {
		return runImport([]string{"--refresh", checkout, "--domain", freshDomain,
			"-depth", "basic", "--store-url", ts.URL + "/store?default",
			"--graph-marker-file", marker})
	})
	if code != 0 {
		t.Fatalf("import code=%d\n%s%s", code, so, se)
	}
	if len(*staged) == 0 {
		t.Fatalf("import published nothing to the store\n%s", se)
	}
	if bytes.Contains(*staged, []byte(checkout)) {
		t.Fatalf("the published slice names the host checkout %s", checkout)
	}
	values := authoredInValues(*staged)
	if len(values) == 0 {
		t.Fatal("the published slice carries no authoredIn provenance at all")
	}
	for _, v := range values {
		if filepath.IsAbs(v) || strings.HasPrefix(v, "..") {
			t.Fatalf("authoredIn %q is not repository-relative", v)
		}
	}
	// The closure report judges the form that was published.
	if !strings.Contains(se, "closure: PROVEN") {
		t.Fatalf("the import's publication did not prove closure:\n%s", se)
	}
}

// repoRootFixture is a clean committed checkout with a governed corpus, plus a
// registry admitting it, and the working directory moved OUTSIDE it so no
// cwd-relative form can make provenance look relative by accident.
func repoRootFixture(t *testing.T) (repo, awarenessDir, markerPath, registry string) {
	t.Helper()
	repo, awarenessDir, markerPath, _ = scopedBuildFixture(t)
	registry = writeFixtureRegistry(t, "github.com/test/scoped")
	t.Chdir(t.TempDir())
	return repo, awarenessDir, markerPath, registry
}

// (4) A --repo-root scoped publication records relative provenance and its
// closure report judges that form: PROVEN, with no foreign provenance.
func TestBuildRepoRootPublishesRelativeProvenanceAndProvesClosure(t *testing.T) {
	const domain = "github.com/test/scoped"
	repo, awarenessDir, markerPath, registry := repoRootFixture(t)
	ts, staged := fakeScopedStore(t, domain)

	code, _, se := captureStdoutStderr(t, func() int {
		return runBuild([]string{"-input", awarenessDir, "-repo-root", repo, "-repo", domain,
			"-domain-registry", registry, "-store-url", ts.URL + "/store?default",
			"-graph-marker-file", markerPath})
	})
	if code != 0 {
		t.Fatalf("build code=%d\n%s", code, se)
	}
	if bytes.Contains(*staged, []byte(repo)) {
		t.Fatalf("a --repo-root publication names the host path %s", repo)
	}
	values := authoredInValues(*staged)
	if len(values) == 0 {
		t.Fatal("no authoredIn provenance published")
	}
	for _, v := range values {
		if strings.HasPrefix(v, "generated:") {
			continue // a synthetic provenance tag, not a path
		}
		if !strings.HasPrefix(v, "docs/awareness/") {
			t.Fatalf("authoredIn %q is not relative to the repository root", v)
		}
	}
	raw, err := os.ReadFile(closure.ReportPath(markerPath))
	if err != nil {
		t.Fatalf("no closure report: %v\n%s", err, se)
	}
	var rep closure.Report
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatal(err)
	}
	if !rep.ClosureProven || rep.Unexpected != 0 || rep.Projected == 0 {
		t.Fatalf("closure for a --repo-root build: proven=%v projected=%d foreign=%d\n%s",
			rep.ClosureProven, rep.Projected, rep.Unexpected, raw)
	}
	if rep.CertifiedSourceRoot != "docs/awareness" {
		t.Fatalf("certified source root %q, want the repository-relative corpus", rep.CertifiedSourceRoot)
	}
	// The receipt still claims the exact revision: consumed-file proof reads
	// the filesystem, not the published provenance.
	if !strings.Contains(se, "source revision: ") || strings.Contains(se, "NOT EXACT") {
		t.Fatalf("receipt lost its exact revision under --repo-root:\n%s", se)
	}
}

// Closure under --repo-root accepts EXACTLY the relative form: absolute
// provenance for the same corpus is foreign, not tolerated.
func TestRepoRootClosureRefusesAbsoluteProvenance(t *testing.T) {
	repo, awarenessDir, _, _ := repoRootFixture(t)
	absNT, _, _, err := compileAwarenessInputs([]string{awarenessDir}, "", "github.com/test/scoped", "repo", "", false)
	if err != nil {
		t.Fatal(err)
	}
	m, _ := seedmeta.ParseMarker(absNT)
	rep := buildClosureReport("github.com/test/scoped", []string{awarenessDir}, repo, filepath.Join(t.TempDir(), "graph-authority.json"), m, absNT)
	if rep == nil {
		t.Fatal("no closure report")
	}
	if rep.ClosureProven || rep.Unexpected == 0 {
		t.Fatalf("absolute provenance was accepted under --repo-root: proven=%v foreign=%d", rep.ClosureProven, rep.Unexpected)
	}
}

// (2) An input outside the declared root is refused before anything is compiled
// or written.
func TestBuildRepoRootRefusesAnInputOutsideTheRoot(t *testing.T) {
	repo, awarenessDir, _, _ := repoRootFixture(t)
	other := t.TempDir()
	out := filepath.Join(t.TempDir(), "out.nt")
	for name, root := range map[string]string{
		"input outside the root":                   other,
		"root is a string prefix, not an ancestor": filepath.Join(repo, "docs", "aware"),
		"input is the root itself":                 awarenessDir,
	} {
		t.Run(name, func(t *testing.T) {
			code, _, se := captureStdoutStderr(t, func() int {
				return runBuild([]string{"-input", awarenessDir, "-repo-root", root, "-output", out})
			})
			if code == 0 {
				t.Fatalf("an input outside --repo-root %s was built", root)
			}
			if !strings.Contains(se, "--repo-root") {
				t.Fatalf("refusal does not name --repo-root:\n%s", se)
			}
			if _, err := os.Stat(out); !os.IsNotExist(err) {
				t.Fatal("output was written despite the refusal")
			}
		})
	}
}

// (3) Without --repo-root nothing changes: an absolute-input build emits the
// same bytes the unchanged compile path produces, host paths included.
func TestBuildWithoutRepoRootIsByteIdenticalForAbsoluteInputs(t *testing.T) {
	_, awarenessDir, _, _ := repoRootFixture(t)
	out := filepath.Join(t.TempDir(), "out.nt")
	if code, _, se := captureStdoutStderr(t, func() int {
		return runBuild([]string{"-input", awarenessDir, "-output", out})
	}); code != 0 {
		t.Fatalf("build code=%d\n%s", code, se)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	raw, _, _, err := compileAwarenessInputsRelativeTo([]string{awarenessDir}, nil, "", "", "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	want, _, _, _ := finalizeBuildArtifact(raw)
	if !bytes.Equal(got, want) {
		t.Fatal("a build without --repo-root no longer matches the legacy compile path byte for byte")
	}
	paths := 0
	for _, v := range authoredInValues(got) {
		if strings.HasPrefix(v, "generated:") {
			continue // a synthetic provenance tag, not a path
		}
		paths++
		if !strings.HasPrefix(v, awarenessDir+string(filepath.Separator)) {
			t.Fatalf("legacy build provenance changed form: %q", v)
		}
	}
	if paths == 0 {
		t.Fatal("the legacy build carries no path provenance to compare")
	}
}
