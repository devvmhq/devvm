package hostgit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/safefile"
)

// Your own config files, which devvm reads itself: git never runs with
// your HOME or your GIT_CONFIG_* variables, as any git that has them reads
// your files as it starts, includes followed, before its own options, such
// as --no-includes, apply, so an include of yours that leads into a folder
// a VM can write, made a FIFO there, would hold it. devvm finds your files
// as git documents (git-config(1), FILES and ENVIRONMENT; userFiles),
// reads each as it reads a VM's files (safefile), and git parses each from
// its standard input alone (ConfigEntries).

// UserConfig returns key's value in your config files, the last of them
// that sets it, as git reads them for you, and whether any does
// (userConfig). It reads your files alone, never an included file.
func UserConfig(ctx context.Context, key string) (string, bool) {
	var all []Entry
	files, _ := userConfig(ctx, nil)
	for _, f := range files {
		all = append(all, f.entries...)
	}
	return Last(all, key)
}

// UserSettings are the settings of yours whose names the regular
// expression re matches, each by its name as git writes it, lower case but
// for a subsection, each the last value your files give it, as git reads
// them for you: the system's file first, then your global ones over it
// (userConfig), never an included file. A setting with no value, which git
// reads as true, is "true".
func UserSettings(ctx context.Context, re string) map[string]string {
	match, err := regexp.Compile(re)
	if err != nil {
		return map[string]string{}
	}
	values := map[string]string{}
	files, _ := userConfig(ctx, nil)
	for _, f := range files {
		for _, e := range f.entries {
			if !match.MatchString(e.Key) {
				continue
			}
			if e.Valued {
				values[e.Key] = e.Value
			} else {
				values[e.Key] = "true"
			}
		}
	}
	return values
}

// userConfig is your config files that git reads (userFiles), each with
// its own settings, an include among them and not followed: each read by
// devvm through a link, as git follows one, but only a regular file, so
// one that is a FIFO holds nothing, and parsed by git on its standard
// input (ConfigEntries). One devvm can't read or parse, as git skips one
// that's unreadable, is left out. fence, when it's set, fences the
// project folder: a file that leads into it, which a VM writes, isn't
// read at all (safefile.Fenced.ReadYours), and is in inside instead; nil
// fences nothing.
func userConfig(ctx context.Context, fence *safefile.Fenced) (files []configFile, inside []string) {
	for _, p := range userFiles(ctx, fence) {
		data, err := fence.ReadYours(p, userMax)
		if errors.Is(err, safefile.ErrInside) {
			inside = append(inside, p)
			continue
		}
		if err != nil {
			continue
		}
		entries, err := ConfigEntries(ctx, data)
		if err != nil {
			continue
		}
		files = append(files, configFile{path: p, entries: entries})
	}
	return files, inside
}

// userFiles are your system and global config files that are there, in
// the order git reads them, as git documents them: the system's, unless
// GIT_CONFIG_NOSYSTEM is true, the file GIT_CONFIG_SYSTEM names, else the
// one git was built with (systemFile); then the file GIT_CONFIG_GLOBAL
// names, else $XDG_CONFIG_HOME/git/config ($HOME/.config/git/config when
// it's unset or empty) and ~/.gitconfig. A variable set to nothing or
// /dev/null names no file, nor does a relative path, which git would take
// from the folder it runs in; and a GIT_CONFIG_NOSYSTEM git refuses as a
// boolean stops git at once, so it names none at all. Each is looked at
// through fence, as userConfig reads it, and one that leads into the
// project folder is there whatever it is, for userConfig to leave unread.
func userFiles(ctx context.Context, fence *safefile.Fenced) []string {
	var paths []string
	if v, set := os.LookupEnv("GIT_CONFIG_NOSYSTEM"); set {
		off, ok := Bool(v)
		if !ok {
			return nil
		}
		if !off {
			paths = append(paths, systemFile(ctx))
		}
	} else {
		paths = append(paths, systemFile(ctx))
	}
	home, xdg := userHome(), os.Getenv("XDG_CONFIG_HOME")
	if g, set := os.LookupEnv("GIT_CONFIG_GLOBAL"); set {
		paths = append(paths, g)
	} else {
		if xdg == "" && home != "" {
			xdg = filepath.Join(home, ".config")
		}
		if xdg != "" {
			paths = append(paths, filepath.Join(xdg, "git", "config"))
		}
		if home != "" {
			paths = append(paths, filepath.Join(home, ".gitconfig"))
		}
	}
	var files []string
	for _, p := range paths {
		if p == "" || p == os.DevNull || !filepath.IsAbs(p) || slices.Contains(files, p) {
			continue
		}
		fi, to, err := fence.Stat(p, false)
		_, in := fence.Inside(to)
		if err == nil && (fi.Mode().IsRegular() || in) || errors.Is(err, safefile.ErrInside) || errors.Is(err, safefile.ErrFenced) {
			files = append(files, p)
		}
	}
	return files
}

// userHome is your home folder, which git takes your global files and ~/
// from, as devvm reads it (paths.Dirs.Home): "" when HOME isn't an
// absolute path, where devvm finds no file of yours and expands no ~/.
func userHome() string {
	d, err := paths.FromEnv()
	if err != nil {
		return ""
	}
	return d.Home
}

// systemFile is the system's config file: the one GIT_CONFIG_SYSTEM
// names, else the one git was built with, as git var GIT_CONFIG_SYSTEM
// names it, run as Command runs git but with its system file on, so it
// reads the system's file that git was built with as it starts, and no
// file of yours; "" for none.
func systemFile(ctx context.Context) string {
	if v, set := os.LookupEnv("GIT_CONFIG_SYSTEM"); set {
		return v
	}
	cmd := Command(ctx, "var", "GIT_CONFIG_SYSTEM")
	cmd.Env = slices.DeleteFunc(cmd.Env, func(kv string) bool { return strings.HasPrefix(kv, "GIT_CONFIG_NOSYSTEM=") })
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	first, _, _ := strings.Cut(string(out), "\n")
	return first
}
