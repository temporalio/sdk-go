package main

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"go.temporal.io/sdk/internal/cmd/publisher/pure"
)

// repo represents the original checkout that owns temporary worktrees.
type repo struct {
	eff      effects
	repoRoot string
}

func newRepo(eff effects) (repo, error) {
	root, err := repoRoot()
	if err != nil {
		return repo{}, err
	}
	return repo{eff: eff, repoRoot: root}, nil
}

func listContribModules(eff effects, root string) ([]pure.Module, error) {
	output, err := eff.runCommand(root, "git", "ls-tree", "-r", "--name-only", "-z", "HEAD", "--", "contrib/")
	if err != nil {
		return nil, fmt.Errorf("list contrib module files in %s at HEAD: %w", root, err)
	}
	paths := strings.Split(strings.TrimSuffix(output, "\x00"), "\x00")
	return pure.ContribModules(paths), nil
}

type modulePathspecOptions struct {
	includeGoMod  bool
	includeGoSum  bool
	includeReadme bool
	includeTests  bool
}

func modulePathspecs(module pure.Module, contribModules []pure.Module, opts modulePathspecOptions) []string {
	dir := module.Dir
	if module.Name() == "sdk" {
		dir = "."
	}

	pathspecs := []string{dir + "/"}
	if !opts.includeGoMod {
		pathspecs = append(pathspecs, ":(exclude,glob)"+path.Join(dir, "**", "go.mod"))
	}
	if !opts.includeGoSum {
		pathspecs = append(pathspecs, ":(exclude,glob)"+path.Join(dir, "**", "go.sum"))
	}
	if !opts.includeReadme {
		pathspecs = append(pathspecs, ":(exclude,glob)"+path.Join(dir, "**", "README.md"))
	}
	if !opts.includeTests {
		pathspecs = append(pathspecs,
			":(exclude,glob)"+path.Join(dir, "**", "*_test.go"),
			":(exclude,glob)"+path.Join(dir, "**", "test", "**"),
			":(exclude,glob)"+path.Join(dir, "**", "testdata", "**"),
		)
	}
	// Nested contrib modules are released independently.
	for _, nested := range contribModules {
		if module.Name() == "sdk" || strings.HasPrefix(nested.Dir, dir+"/") {
			pathspecs = append(pathspecs, ":(exclude,literal)"+nested.Dir+"/")
		}
	}

	return pathspecs
}

// repoRoot locates the git repo that contains this script.
func repoRoot() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("could not locate publisher source file")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "../../..")), nil
}

// Git/GitHub operations

// checkReleaseTagsAvailable returns an error if a draft or published GitHub
// release already uses one of the requested module tags.
func (r *repo) checkReleaseTagsAvailable(modules []pure.VersionedModule) error {
	wanted := make(map[string]bool, len(modules))
	for _, module := range modules {
		wanted[module.Module.Tag(module.Version)] = true
	}
	output, err := r.eff.runCommand(r.repoRoot, "gh", "api", "repos/{owner}/{repo}/releases?per_page=100",
		"--paginate", "--jq", ".[] | [.tag_name, .html_url] | @tsv")
	if err != nil {
		return fmt.Errorf("list GitHub releases: %w", err)
	}
	for line := range strings.Lines(output) {
		tag, url, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if !ok {
			return fmt.Errorf("invalid GitHub release listing: %q", line)
		}
		if wanted[tag] {
			return fmt.Errorf("GitHub release already exists for %s, delete it and try again: %s", tag, url)
		}
	}
	return nil
}

func (r *repo) moduleChanged(module pure.Module, baseCommit string, contribModules []pure.Module) (bool, error) {
	args := []string{"diff", "--name-only", "--no-renames", baseCommit, "HEAD", "--"}
	args = append(args, modulePathspecs(module, contribModules, modulePathspecOptions{})...)
	output, err := r.eff.runCommand(r.repoRoot, "git", args...)
	if err != nil {
		return false, fmt.Errorf("check changes for %s since %s: %w", module.Name(), baseCommit, err)
	}
	return strings.TrimSpace(output) != "", nil
}

func (r *repo) fetchOrigin() error {
	_, err := r.eff.runCommand(r.repoRoot, "git", "fetch", "--tags", "origin")
	if err != nil {
		return fmt.Errorf("fetch origin: %w", err)
	}
	return nil
}

func (r *repo) resolveCommit(ref string) (string, error) {
	commit, err := r.eff.runCommand(r.repoRoot, "git", "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve commit %q: %w", ref, err)
	}
	return strings.TrimSpace(commit), nil
}

func (r *repo) createWorktree(commit string) (*worktree, error) {
	root, err := r.eff.mkdirTemp("", "prepare-go-release-")
	if err != nil {
		return nil, fmt.Errorf("create temporary worktree: %w", err)
	}
	_, err = r.eff.runCommand(r.repoRoot, "git", "worktree", "add", "--detach", root, commit)
	if err != nil {
		return nil, fmt.Errorf("create worktree: %w", err)
	}
	return &worktree{
		eff:          r.eff,
		repo:         r,
		worktreeRoot: root,
	}, nil
}

func (r *repo) createWorktreeAndBranch(commit, branch string) (*worktree, error) {
	root, err := r.eff.mkdirTemp("", "prepare-go-release-")
	if err != nil {
		return nil, fmt.Errorf("create temporary worktree: %w", err)
	}
	_, err = r.eff.runCommand(r.repoRoot, "git", "worktree", "add", "-b", branch, root, commit)
	if err != nil {
		return nil, fmt.Errorf("create worktree: %w", err)
	}
	return &worktree{
		eff:          r.eff,
		repo:         r,
		worktreeRoot: root,
		branch:       branch,
	}, nil
}

func (r *repo) removeWorktree(root string) error {
	_, err := r.eff.runCommand(r.repoRoot, "git", "worktree", "remove", "--force", root)
	if err != nil {
		return fmt.Errorf("remove worktree: %w", err)
	}
	return nil
}

func (r *repo) deleteLocalBranch(branch string) error {
	_, err := r.eff.runCommand(r.repoRoot, "git", "branch", "-D", "--", branch)
	if err != nil {
		return fmt.Errorf("delete local branch %s: %w", branch, err)
	}
	return nil
}
