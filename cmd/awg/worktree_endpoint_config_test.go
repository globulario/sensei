package main

// The state directory (.sensei/) is gitignored and therefore per-checkout. A
// linked git worktree has none of its own, so every endpoint read from one fell
// through to netcfg's built-in default (:10120) and failed with "connection
// refused" while the same repository's configured server (:10121, named in the
// MAIN checkout's .sensei/config.yaml) was healthy. Observed in agent worktrees,
// where `sensei briefing --file` and the edit hooks could not reach any graph.

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func newRepoWithCommit(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	root := t.TempDir()
	gitRun(t, root, "init", "-q")
	if err := os.MkdirAll(filepath.Join(root, "docs", "awareness"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "docs", "awareness", "x.yaml"), []byte("x: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".sensei/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, root, "add", "-A")
	gitRun(t, root, "commit", "-q", "-m", "init")
	return root
}

func TestALinkedWorktreeResolvesTheMainCheckoutsEndpointConfig(t *testing.T) {
	main := newRepoWithCommit(t)
	if err := os.MkdirAll(filepath.Join(main, ".sensei"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeProjectConfig(t, main, "localhost:10121")

	wt := filepath.Join(t.TempDir(), "wt")
	gitRun(t, main, "worktree", "add", "-q", wt)
	if _, err := os.Stat(filepath.Join(wt, ".sensei")); !os.IsNotExist(err) {
		t.Fatalf("precondition: the worktree must have no state dir of its own (err=%v)", err)
	}

	got := resolveServiceAddr(addrFlagSet(t, false, ""), wt, "localhost:10120")
	if got != "localhost:10121" {
		t.Errorf("resolved %q from a linked worktree, want the main checkout's configured localhost:10121", got)
	}
	// Resolution must not write anything into the worktree.
	if _, err := os.Stat(filepath.Join(wt, ".sensei")); !os.IsNotExist(err) {
		t.Errorf("resolution created a state dir in the worktree (err=%v)", err)
	}

	// The worktree's own config, when present, still wins.
	if err := os.MkdirAll(filepath.Join(wt, ".sensei"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeProjectConfig(t, wt, "localhost:10199")
	if got := resolveServiceAddr(addrFlagSet(t, false, ""), wt, "localhost:10120"); got != "localhost:10199" {
		t.Errorf("resolved %q, want the worktree's own configured localhost:10199", got)
	}
}

func TestANormalCheckoutWithoutConfigStillFallsBackToTheDefault(t *testing.T) {
	repo := newRepoWithCommit(t)
	if got := mainWorktreeEquivalent(repo); got != "" {
		t.Errorf("mainWorktreeEquivalent(main checkout) = %q, want \"\"", got)
	}
	if got := endpointConfigPath(repo); got != filepath.Join(repo, ".sensei", "config.yaml") {
		t.Errorf("endpointConfigPath = %q, want the checkout's own path", got)
	}
	if got := resolveServiceAddr(addrFlagSet(t, false, ""), repo, "localhost:10120"); got != "localhost:10120" {
		t.Errorf("resolved %q, want the built-in default for a checkout with no config", got)
	}
	// Not a git checkout at all: unchanged too.
	plain := t.TempDir()
	if got := mainWorktreeEquivalent(plain); got != "" {
		t.Errorf("mainWorktreeEquivalent(non-git dir) = %q, want \"\"", got)
	}
}
