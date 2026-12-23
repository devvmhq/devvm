package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"

	"github.com/devvmhq/devvm/internal/hostgit"
)

// A repo's remotes, which devvm reads and writes itself, in the repo's
// own config (Repo.Config, EditConfig), as git remote would: never an
// included file's, nor your global config's.

// ErrRemoteName is AddRemote's error for a name git takes for no remote.
var ErrRemoteName = errors.New("not a remote's name")

// RemoteURLs are the URLs the repo's config gives the remote name, in
// order, as written (no url.*.insteadOf applied): none when it has none.
func (r *Repo) RemoteURLs(ctx context.Context, name string) ([]string, error) {
	if !RemoteName(name) {
		return nil, nil
	}
	cfg, err := r.Config()
	if err != nil {
		return nil, err
	}
	out, err := hostgit.ConfigOf(ctx, cfg, "--null", "--get-all", "remote."+name+".url")
	if exitCode(err) == 1 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var urls []string
	for u := range strings.SplitSeq(string(out), "\x00") {
		if u != "" {
			urls = append(urls, u)
		}
	}
	return urls, nil
}

// AllRemoteURLs are the URLs of each remote the repo's config has one
// for, by its name (RemoteName), in order, read at once.
func (r *Repo) AllRemoteURLs(ctx context.Context) (map[string][]string, error) {
	cfg, err := r.Config()
	if err != nil {
		return nil, err
	}
	out, err := hostgit.ConfigOf(ctx, cfg, "--null", "--get-regexp", `^remote\..*\.url$`)
	if exitCode(err) == 1 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	all := map[string][]string{}
	for rec := range strings.SplitSeq(string(out), "\x00") {
		key, url, _ := strings.Cut(rec, "\n")
		if name, ok := strings.CutSuffix(strings.TrimPrefix(key, "remote."), ".url"); ok && RemoteName(name) && url != "" {
			all[name] = append(all[name], url)
		}
	}
	return all, nil
}

// RemoteName reports whether git takes name as a remote's: one part of a
// ref's name (refs/remotes/NAME), with no dot, which a config key's
// subsection would split on for devvm's own reads.
func RemoteName(name string) bool {
	return name != "" && !strings.ContainsAny(name, "./") && RefName("refs/remotes/"+name+"/HEAD")
}

// AddRemote adds the remote name, fetching url's branches into
// refs/remotes/NAME/, as git remote add does, to the repo's config.
func (r *Repo) AddRemote(ctx context.Context, name, url string) error {
	if !RemoteName(name) || url == "" || strings.ContainsAny(url, "\x00\n") {
		return fmt.Errorf("%s: %w", name, ErrRemoteName)
	}
	return r.EditConfig(ctx, func(ctx context.Context, file string) error {
		if err := hostgit.Command(ctx, "config", "--file", file, "remote."+name+".url", url).Run(); err != nil {
			return err
		}
		return hostgit.Command(ctx, "config", "--file", file, "remote."+name+".fetch", "+refs/heads/*:refs/remotes/"+name+"/*").Run()
	})
}

// RemoveRemote removes the remote name, as git remote remove does: its
// section of the repo's config, each branch's upstream and push remote
// set to it, and its remote-tracking refs (refs/remotes/NAME/), symbolic
// ones included.
func (r *Repo) RemoveRemote(ctx context.Context, name string) error {
	if !RemoteName(name) {
		return fmt.Errorf("%s: %w", name, ErrRemoteName)
	}
	cfg, err := r.Config()
	if err != nil {
		return err
	}
	out, _ := hostgit.ConfigOf(ctx, cfg, "--null", "--get-regexp", `^branch\..*\.(remote|pushremote)$`)
	var unset [][]string
	for rec := range strings.SplitSeq(string(out), "\x00") {
		key, value, _ := strings.Cut(rec, "\n")
		if value != name {
			continue
		}
		unset = append(unset, []string{"--unset-all", key})
		if b, ok := strings.CutSuffix(key, ".remote"); ok {
			unset = append(unset, []string{"--unset-all", b + ".merge"})
		}
	}
	err = r.EditConfig(ctx, func(ctx context.Context, file string) error {
		for _, u := range unset {
			// exit 5: the key isn't there, such as a merge never set.
			if err := hostgit.Command(ctx, append([]string{"config", "--file", file}, u...)...).Run(); err != nil && exitCode(err) != 5 {
				return err
			}
		}
		err := hostgit.Command(ctx, "config", "--file", file, "--remove-section", "remote."+name).Run()
		if exitCode(err) == 128 { // no such section: its refs still go
			return nil
		}
		return err
	})
	if err != nil {
		return err
	}
	return r.deleteTracking(name)
}

// deleteTracking deletes the remote name's remote-tracking refs.
func (r *Repo) deleteTracking(name string) error {
	refs, err := r.Refs()
	if err != nil {
		return err
	}
	prefix := "refs/remotes/" + name + "/"
	var ups []RefUpdate
	for _, ref := range slices.Sorted(maps.Keys(refs.Direct)) {
		if strings.HasPrefix(ref, prefix) {
			ups = append(ups, RefUpdate{Name: ref, Old: refs.Direct[ref]})
		}
	}
	for _, ref := range slices.Sorted(maps.Keys(refs.Symbolic)) {
		if strings.HasPrefix(ref, prefix) {
			ups = append(ups, RefUpdate{Name: ref, Old: SymrefValue(refs.Symbolic[ref])})
		}
	}
	if len(ups) == 0 {
		return nil
	}
	if err := r.UpdateRefs(ups); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// SymrefValue is what RefUpdate's Old is for a symbolic ref to target.
func SymrefValue(target string) string { return "ref: " + target }
