// SPDX-License-Identifier: AGPL-3.0-only

package convergence

import (
	"os"
	"path/filepath"
	"testing"
)

func writeGitFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A linked worktree on a branch keeps HEAD in .git/worktrees/<name>, but its
// branch ref lives in the main repository's git dir (named by commondir),
// loose or only in packed-refs. The revision must resolve there instead of
// failing with ".git/worktrees/<name>/packed-refs: no such file".
func TestRepositoryRevisionResolvesLinkedWorktreeBranch(t *testing.T) {
	const loose = "1111111111111111111111111111111111111111"
	const packed = "2222222222222222222222222222222222222222"
	for _, tc := range []struct {
		name, want string
		setup      func(t *testing.T, commonGit string)
	}{
		{"packed-refs", packed, func(t *testing.T, g string) {
			writeGitFile(t, filepath.Join(g, "packed-refs"), "# pack-refs with: peeled fully-peeled sorted\n"+packed+" refs/heads/feature\n")
		}},
		{"loose ref", loose, func(t *testing.T, g string) {
			writeGitFile(t, filepath.Join(g, "refs", "heads", "feature"), loose+"\n")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			main := t.TempDir()
			commonGit := filepath.Join(main, ".git")
			wtGit := filepath.Join(commonGit, "worktrees", "wt")
			writeGitFile(t, filepath.Join(wtGit, "HEAD"), "ref: refs/heads/feature\n")
			writeGitFile(t, filepath.Join(wtGit, "commondir"), "../..\n")
			tc.setup(t, commonGit)
			wt := filepath.Join(t.TempDir(), "wt")
			writeGitFile(t, filepath.Join(wt, ".git"), "gitdir: "+wtGit+"\n")

			got, err := repositoryRevision(wt)
			if err != nil {
				t.Fatalf("repositoryRevision: %v", err)
			}
			if got != tc.want {
				t.Fatalf("repositoryRevision = %q, want %q", got, tc.want)
			}
		})
	}
}
