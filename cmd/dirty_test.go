package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	gogit "github.com/go-git/go-git/v5"
)

// captureStderr returns what fn writes to stderr.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = orig }()
	fn()
	w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// setupDirtyRepo returns a releasable repo with a remote, in which the given
// tracked file is modified, and optionally staged.
func setupDirtyRepo(t *testing.T, file string, staged bool) (*gogit.Repository, string) {
	t.Helper()
	for _, name := range []string{"CI", "GITLAB_TOKEN", "CI_SERVER_URL", "CI_PROJECT_ID", "CI_PROJECT_PATH", "GITHUB_TOKEN"} {
		t.Setenv(name, "")
	}
	repo, dir := setupRepoWithRemote(t)
	addFile(t, dir, "src.go", "// fix")
	commitAll(t, repo, dir, "fix: something")

	path := filepath.Join(dir, file)
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(content, "\n<!-- local -->\n"...), 0644); err != nil {
		t.Fatal(err)
	}
	if staged {
		w, err := repo.Worktree()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Add(file); err != nil {
			t.Fatal(err)
		}
	}
	return repo, dir
}

func TestRunDirtyTreePolicy(t *testing.T) {
	tests := []struct {
		name    string
		file    string
		staged  bool
		ci      string
		args    []string
		blocked bool
	}{
		{"local unstaged", "src.go", false, "", nil, true},
		{"local tag-only", "src.go", false, "", []string{"--tag-only"}, true},
		{"CI=false counts as local", "src.go", false, "false", nil, true},
		{"CI unstaged", "src.go", false, "true", nil, false},
		{"CI=1 unstaged", "src.go", false, "1", nil, false},
		{"CI staged", "src.go", true, "true", nil, true},
		{"CI rewritten file", "pom.xml", false, "true", nil, true},
		{"CI rewritten file, unclean path", "pom.xml", false, "true", []string{"--pom", "./pom.xml"}, true},
		{"CI tag-only staged", "src.go", true, "true", []string{"--tag-only"}, false},
		{"CI tag-only rewritten file", "pom.xml", false, "true", []string{"--tag-only"}, false},
		{"CI strict", "src.go", false, "true", []string{"--strict"}, true},
		{"CI strict tag-only", "src.go", false, "true", []string{"--strict", "--tag-only"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, dir := setupDirtyRepo(t, tt.file, tt.staged)
			t.Setenv("CI", tt.ci)

			var err error
			stderr := captureStderr(t, func() {
				err = execCmd(t, append([]string{"--branch", "release/1.2", "--repo", dir}, tt.args...)...)
			})
			if !strings.Contains(stderr, tt.file) {
				t.Errorf("output does not name %s:\n%s", tt.file, stderr)
			}
			_, tagErr := repo.Tag("1.2.0")
			if tt.blocked {
				if err == nil || !strings.Contains(err.Error(), "uncommitted changes") {
					t.Fatalf("expected an uncommitted changes error, got: %v", err)
				}
				if tagErr == nil {
					t.Error("tag created despite the blocked release")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tagErr != nil {
				t.Errorf("tag not created: %v", tagErr)
			}
		})
	}
}

func TestRunDirtyTreeInCIDoesNotLeak(t *testing.T) {
	repo, dir := setupDirtyRepo(t, "src.go", false)
	t.Setenv("CI", "true")
	if err := execCmd(t, "--branch", "release/1.2", "--repo", dir); err != nil {
		t.Fatal(err)
	}

	head, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}
	commit, err := repo.CommitObject(head.Hash())
	if err != nil {
		t.Fatal(err)
	}
	stats, err := commit.Stats()
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, s := range stats {
		files = append(files, s.Name)
	}
	slices.Sort(files)
	if want := []string{"CHANGELOG.md", "pom.xml"}; !slices.Equal(files, want) {
		t.Errorf("release commit contains %v, want %v", files, want)
	}
}

// A pipeline's first job runs both commands without any extra flag to compute
// the next version: a dirty tree must not break it, whatever the file, even
// when the CI variable does not reach the process.
func TestRunCheckThenDryRunOnDirtyTree(t *testing.T) {
	for _, ci := range []string{"", "true"} {
		for _, file := range []string{"src.go", "pom.xml"} {
			for _, staged := range []bool{false, true} {
				t.Run(fmt.Sprintf("CI=%s/%s/staged=%t", ci, file, staged), func(t *testing.T) {
					_, dir := setupDirtyRepo(t, file, staged)
					t.Setenv("CI", ci)

					var err error
					stderr := captureStderr(t, func() {
						err = execCmd(t, "--check", "--branch", "release/1.2", "--repo", dir)
					})
					if err != nil {
						t.Fatalf("--check: %v", err)
					}
					if !strings.Contains(stderr, "uncommitted changes: "+file) {
						t.Errorf("--check does not name %s:\n%s", file, stderr)
					}
					wantBlocked := ci == "" || staged || file == "pom.xml"
					if got := strings.Contains(stderr, "would be blocked by: "+file); got != wantBlocked {
						t.Errorf("blocked-release warning = %t, want %t:\n%s", got, wantBlocked, stderr)
					}
					if err := execCmd(t, "--verbose", "--dry-run", "--branch", "release/1.2", "--repo", dir); err != nil {
						t.Fatalf("--dry-run: %v", err)
					}
				})
			}
		}
	}
}

func TestRunCheckStrictDirtyTree(t *testing.T) {
	_, dir := setupDirtyRepo(t, "src.go", false)
	t.Setenv("CI", "true")
	if err := execCmd(t, "--check", "--strict", "--branch", "release/1.2", "--repo", dir); err == nil {
		t.Fatal("expected --check --strict to fail on a dirty tree")
	}
}

func TestRunCheckCorruptIndex(t *testing.T) {
	_, dir := setupDirtyRepo(t, "src.go", false)
	if err := os.WriteFile(filepath.Join(dir, ".git", "index"), []byte("garbage"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := execCmd(t, "--check", "--branch", "release/1.2", "--repo", dir); err == nil {
		t.Fatal("expected --check to fail when the working tree cannot be read")
	}
}

func TestFileListIsCapped(t *testing.T) {
	files := make([]string, 23)
	for i := range files {
		files[i] = fmt.Sprintf("f%02d", i)
	}
	got := fileList(files)
	if !strings.HasSuffix(got, "f19 (and 3 more)") {
		t.Errorf("fileList = %q", got)
	}
}

func TestLogHeaderSingleV(t *testing.T) {
	for _, ver := range []string{"v1.2.3", "1.2.3"} {
		if got := captureStderr(t, func() { logHeader(ver) }); !strings.Contains(got, " v1.2.3") || strings.Contains(got, "vv") {
			t.Errorf("logHeader(%q) = %q", ver, got)
		}
	}
}
