/*
Copyright 2026 Chainguard, Inc.
SPDX-License-Identifier: Apache-2.0
*/

// Package scripts tests the release workflow's shell helpers against real git
// repositories.
package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const tag = "v1.2.3"

// git runs git in dir with a fixed identity and returns its trimmed output.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// fixture is a remote with a reviewed main commit and an unreviewed commit on
// a branch named after the release tag, plus a clone checked out, detached,
// at the reviewed commit the way the release job's first checkout is.
type fixture struct {
	remote, clone        string
	reviewed, unreviewed string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	root := t.TempDir()
	work := filepath.Join(root, "work")
	remote := filepath.Join(root, "remote.git")
	clone := filepath.Join(root, "clone")

	git(t, root, "init", "--quiet", "--initial-branch=main", work)
	git(t, work, "commit", "--quiet", "--allow-empty", "-m", "reviewed")
	reviewed := git(t, work, "rev-parse", "HEAD")
	git(t, work, "checkout", "--quiet", "-b", tag)
	git(t, work, "commit", "--quiet", "--allow-empty", "-m", "unreviewed")
	unreviewed := git(t, work, "rev-parse", "HEAD")
	git(t, root, "clone", "--quiet", "--bare", work, remote)

	git(t, root, "clone", "--quiet", "--no-tags", remote, clone)
	git(t, clone, "checkout", "--quiet", "--detach", reviewed)
	return fixture{remote: remote, clone: clone, reviewed: reviewed, unreviewed: unreviewed}
}

// tagRemote points refs/tags/<tag> on the remote at commit, as the tag action
// does through the API after the job's first checkout.
func (f fixture) tagRemote(t *testing.T, commit string) {
	t.Helper()
	git(t, f.remote, "update-ref", "refs/tags/"+tag, commit)
}

// verify runs the script in the clone and reports its error and output.
func (f fixture) verify(t *testing.T, args ...string) (string, error) {
	t.Helper()
	script, err := filepath.Abs("verify-release-tag.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{script}, args...)...)
	cmd.Dir = f.clone
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestVerifyReleaseTag(t *testing.T) {
	for _, tc := range []struct {
		name string
		// setup arranges the remote and clone; it returns the commit the
		// workflow was triggered on.
		setup func(t *testing.T, f fixture) string
		ok    bool
	}{{
		// The tag action just created the tag on the reviewed commit, and a
		// same-name branch points at unreviewed code.
		name: "new tag at the workflow commit",
		setup: func(t *testing.T, f fixture) string {
			f.tagRemote(t, f.reviewed)
			return f.reviewed
		},
		ok: true,
	}, {
		// A retry: the tag already exists and an earlier fetch copied it.
		name: "existing tag at the workflow commit",
		setup: func(t *testing.T, f fixture) string {
			f.tagRemote(t, f.reviewed)
			git(t, f.clone, "fetch", "--quiet", "origin", "+refs/tags/*:refs/tags/*")
			return f.reviewed
		},
		ok: true,
	}, {
		name: "tag at another commit",
		setup: func(t *testing.T, f fixture) string {
			f.tagRemote(t, f.unreviewed)
			return f.reviewed
		},
	}, {
		// A stale local tag at the workflow commit must not hide a remote tag
		// that points elsewhere.
		name: "stale local tag, remote tag at another commit",
		setup: func(t *testing.T, f fixture) string {
			git(t, f.clone, "tag", tag, f.reviewed)
			f.tagRemote(t, f.unreviewed)
			return f.reviewed
		},
	}, {
		// Only the same-name branch exists: a bare-name checkout would have
		// built it.
		name: "branch but no tag",
		setup: func(t *testing.T, f fixture) string {
			return f.reviewed
		},
	}, {
		name: "worktree not at the workflow commit",
		setup: func(t *testing.T, f fixture) string {
			f.tagRemote(t, f.reviewed)
			git(t, f.clone, "checkout", "--quiet", "--detach", f.unreviewed)
			return f.reviewed
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			expected := tc.setup(t, f)
			out, err := f.verify(t, tag, expected)
			if tc.ok != (err == nil) {
				t.Fatalf("verify ok = %t, want %t\n%s", err == nil, tc.ok, out)
			}
			// Whatever the outcome, the script never moves the worktree.
			if head := git(t, f.clone, "rev-parse", "HEAD"); tc.ok && head != f.reviewed {
				t.Errorf("HEAD = %s after verify, want the reviewed commit %s", head, f.reviewed)
			}
		})
	}
}

func TestVerifyReleaseTagRefusesBadArguments(t *testing.T) {
	f := newFixture(t)
	f.tagRemote(t, f.reviewed)
	for _, args := range [][]string{
		{},
		{"main", f.reviewed},
		{"refs/tags/" + tag, f.reviewed},
		{tag, f.reviewed[:12]},
		{tag, ""},
	} {
		if out, err := f.verify(t, args...); err == nil {
			t.Errorf("verify %q succeeded, want an error\n%s", args, out)
		}
	}
}
