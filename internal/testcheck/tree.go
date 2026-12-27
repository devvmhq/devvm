package main

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/devvmhq/devvm/internal/testcheck/testnames"
)

// treeAt is the test files and scripts of a commit, read without checking
// it out.
func treeAt(ctx context.Context, e env, commit string) (testnames.Tree, error) {
	out, err := e.Git(ctx, "archive", "--format=tar", commit)
	if err != nil {
		return nil, err
	}
	tree := testnames.Tree{}
	in := tar.NewReader(strings.NewReader(out))
	for {
		h, err := in.Next()
		if errors.Is(err, io.EOF) {
			return tree, nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading the files of %s: %w", commit, err)
		}
		if h.Typeflag != tar.TypeReg || !testnames.Wants(h.Name) {
			continue
		}
		text, err := io.ReadAll(in)
		if err != nil {
			return nil, fmt.Errorf("reading %s of %s: %w", h.Name, commit, err)
		}
		tree[h.Name] = string(text)
	}
}

// workingTree is the test files and scripts of the checkout as it stands:
// what git tracks and what it would add, committed or not. The checks judge
// it rather than HEAD, as the gate passes before the commit is made.
func workingTree(ctx context.Context, e env) (testnames.Tree, error) {
	out, err := e.Git(ctx, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	tree := testnames.Tree{}
	for p := range strings.SplitSeq(out, "\x00") {
		if !testnames.Wants(p) {
			continue
		}
		text, err := os.ReadFile(filepath.Join(e.Dir, p)) //nolint:gosec // the checkout's own file
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted, and not yet from git's index
		}
		if err != nil {
			return nil, err
		}
		tree[p] = string(text)
	}
	return tree, nil
}

// changedPaths are the paths that differ between base and the checkout as
// it stands, new files that aren't added yet included, a rename as both its
// paths.
func changedPaths(ctx context.Context, e env, base string) ([]string, error) {
	tracked, err := e.Git(ctx, "diff", "--name-only", "--no-renames", "-z", base, "--")
	if err != nil {
		return nil, err
	}
	added, err := e.Git(ctx, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	paths := slices.DeleteFunc(strings.Split(tracked+"\x00"+added, "\x00"), func(p string) bool { return p == "" })
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

// dirty reports whether the checkout differs from HEAD, a file that isn't
// added yet included.
func dirty(ctx context.Context, e env) (bool, error) {
	out, err := e.Git(ctx, "status", "--porcelain")
	return out != "", err
}
