package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

// moduleFolders is go list's template for the folder of each package of
// the module's own, after the module's root, a tab between.
const moduleFolders = `{{if .Module}}{{if .Module.Main}}{{.Module.Dir}}{{"\t"}}{{.Dir}}{{end}}{{end}}`

// moduleDirs are the folders, from the module's root, of the module's own
// packages that go list with args lists, on Linux or macOS, the OSes devvm
// is built for, whose files can each import a package the other's don't.
func moduleDirs(ctx context.Context, e env, args ...string) (map[string]bool, error) {
	dirs := map[string]bool{}
	for _, goos := range []string{"linux", "darwin"} {
		out, err := e.GoList(ctx, goos, append([]string{"-f", moduleFolders}, args...)...)
		if err != nil {
			return nil, err
		}
		for _, l := range strings.Split(out, "\n") {
			if l == "" {
				continue
			}
			root, dir, ok := strings.Cut(l, "\t")
			if !ok || dir == "" {
				continue // a test's generated main package, which has no folder
			}
			rel, err := filepath.Rel(root, dir)
			if err != nil || strings.HasPrefix(rel, "..") {
				return nil, fmt.Errorf("go list: %s isn't in the module's folder %s", dir, root)
			}
			dirs[filepath.ToSlash(rel)] = true
		}
	}
	return dirs, nil
}
