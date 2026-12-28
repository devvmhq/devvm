package assets

import (
	"archive/tar"
	"bytes"
	"cmp"
	"crypto/md5" //nolint:gosec // G501: dpkg's own sums are MD5
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// The commands that the carry runs and a test can't, over the pack's
// marks: GNU's options that macOS's own lack, and owners, attributes and
// whiteouts, which only root can make.

func md5Of(s string) string { return fmt.Sprintf("%x", md5.Sum([]byte(s))) } //nolint:gosec // G401: dpkg's own sums are MD5

// carryFake runs the fake called name, and says whether it changed marks.
func carryFake(m fakeMarks, dir, name string, args []string) (error, bool) { //nolint:revive // error-return: as packFake's cases assign them
	name, ok := strings.CutPrefix(name, "carry-")
	if !ok {
		return fmt.Errorf("no fake %s", name), false
	}
	last := strings.Join(args[max(len(args)-1, 0):], "")
	switch name {
	case "apt-get", "apt-cache", "apt-mark", "dpkg", "dpkg-deb", "dpkg-query":
		return carryApt(m, dir, name, args), name == "apt-get" || name == "dpkg"
	case "sed":
		return carrySed(args), false
	case "sort":
		return carrySort(args), false
	case "comm":
		return carryComm(args), false
	case "sha256sum", "md5sum":
		return carrySums(name, args), false
	case "find":
		return carryFind(m, args), false
	case "stat":
		if len(args) <= 3 { // as GNU's, which GNU's xargs runs with no operand for no input
			return errors.New("stat: missing operand"), false
		}
		return fakeStat(m, args[1], args[3:]), false
	case "tar":
		return carryTar(m, dir, args), args[0] == "-x"
	case "getfattr":
		return carryAttrs(m, args), false
	case "setfattr":
		if i := slices.Index(args, "-v"); i > 0 {
			v, err := hex.DecodeString(strings.TrimPrefix(args[i+1], "0x"))
			if err != nil {
				return err, false
			}
			args[i+1] = string(v)
		}
		return fakeAttr(m, dir, name, args), true
	case "mv":
		return carryMv(m, args), true
	case "rm":
		err := run(nil, "/bin/rm", args...)
		m.prune()
		return err, true
	case "cp":
		if args[0] != "-a" {
			return run(nil, "/bin/cp", args...), false
		}
		if fi, err := os.Lstat(args[1]); err != nil || !fi.IsDir() {
			return m.copyPath(args[1], args[2], map[uint64]string{}), true
		}
		names, err := tree(args[1])
		if err != nil {
			return err, false
		}
		return m.copyAll(args[1], args[2], names), true
	case "chown", "chmod":
		from, ok := strings.CutPrefix(args[0], "--reference=")
		if !ok {
			return run(nil, "/bin/"+name, args...), false
		}
		if name == "chown" {
			delete(m.Attrs[whole(last)], ownerMark)
			if o := m.Attrs[whole(from)][ownerMark]; o != "" {
				m.set(last, ownerMark, o)
			}
			return nil, true
		}
		fi, err := os.Lstat(from)
		if err != nil {
			return err, false
		}
		return os.Chmod(last, fi.Mode()), false
	}
	return fmt.Errorf("no fake %s", name), false
}

// carrySed is this machine's sed, but for the scripts that only GNU's runs.
func carrySed(args []string) error {
	var change func(string) string
	sep := "\n"
	switch script := args[len(args)-1]; {
	case args[0] == "-z" && script == `s/%/%25/g; s/\t/%09/g; s/\n/%0A/g`:
		sep, change = "\x00", strings.NewReplacer("%", "%25", "\t", "%09", "\n", "%0A").Replace
	case args[0] == "-z" && script == `s/%09/\t/g; s/%0A/\n/g; s/%25/%/g`:
		sep, change = "\x00", strings.NewReplacer("%25", "%", "%09", "\t", "%0A", "\n").Replace
	case script == `s/^\(place\|aside\|dpkg\|again\|wait\) //`:
		re := regexp.MustCompile(`^(place|aside|dpkg|again|wait) `)
		change = func(s string) string { return re.ReplaceAllString(s, "") }
	case script == `1~2{s/^[^ ]* [^ ]* [^ ]* //;p}`:
		n := 0
		re := regexp.MustCompile(`^[^ ]* [^ ]* [^ ]* `)
		change = func(s string) string {
			if n++; n%2 == 0 {
				return ""
			}
			return re.ReplaceAllString(s, "") + "\n"
		}
	default:
		return run(nil, "/usr/bin/sed", args...)
	}
	b, err := io.ReadAll(os.Stdin)
	if err != nil {
		return err
	}
	for l := range strings.SplitAfterSeq(string(b), sep) {
		if l == "" {
			continue
		}
		in, ended := strings.CutSuffix(l, sep)
		fmt.Fprint(fakeOut(), change(in))
		if ended && args[0] != "-n" {
			fmt.Fprint(fakeOut(), sep)
		}
	}
	return nil
}

// items are the NUL-ended records of a file, or of standard input for -.
func items(f string) ([]string, error) {
	var b []byte
	var err error
	if f == "-" {
		b, err = io.ReadAll(os.Stdin)
	} else {
		b, err = os.ReadFile(f) //nolint:gosec // G304: the harness's own file
	}
	if len(b) == 0 || err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00"), nil
}

func carrySort(args []string) error {
	if len(args) == 0 || !strings.HasPrefix(args[0], "-z") {
		return run(nil, "/usr/bin/sort", args...)
	}
	in := append(slices.Clone(args[1:]), "-")[0]
	all, err := items(in)
	slices.Sort(all)
	if args[0] == "-zu" {
		all = slices.Compact(all)
	}
	for _, s := range all {
		fmt.Fprint(fakeOut(), s+"\x00")
	}
	return err
}

func carryComm(args []string) error {
	if !slices.Equal(args[:2], []string{"-z", "-3"}) {
		return fakeComm(args)
	}
	a, err := items(args[2])
	b, err2 := items(args[3])
	for _, s := range a {
		if !slices.Contains(b, s) {
			fmt.Fprint(fakeOut(), s+"\x00")
		}
	}
	for _, s := range b {
		if !slices.Contains(a, s) {
			fmt.Fprint(fakeOut(), "\t"+s+"\x00")
		}
	}
	return errors.Join(err, err2)
}

// carrySums changes a name that isn't UTF-8, as Ubuntu's do.
func carrySums(name string, args []string) error {
	sum := func(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
	if name == "md5sum" {
		sum = func(b []byte) string { return md5Of(string(b)) }
	}
	if len(args) == 0 {
		b, err := io.ReadAll(os.Stdin)
		fmt.Fprintf(fakeOut(), "%s  -\n", sum(b))
		return err
	}
	// With -z, each answer ends in a NUL, and otherwise in a newline.
	end := "\n"
	if args[0] == "-z" {
		end, args = "\x00", args[1:]
	}
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	for _, f := range args {
		b, err := os.ReadFile(f) //nolint:gosec // G304: the harness's own file
		if err != nil {
			return err
		}
		fmt.Fprintf(fakeOut(), "%s  %s%s", sum(b), strings.ToValidUTF8(f, "\uFFFD"), end)
	}
	return nil
}

// carryFind is this machine's find, but for GNU's -printf, which macOS's
// lacks, and for -type c. A listing walks the folder it's given, below it
// alone with -mindepth 1, past what -path names, and keeps the kind -type
// names. Each lists in carryFindOrderEnv's order when it's set.
func carryFind(m fakeMarks, args []string) error {
	at := slices.Index(args, "-printf")
	devices := at < 0 && slices.Contains(args, "c")
	if i := max(slices.Index(args, "-uid"), slices.Index(args, "-gid")); i > 0 {
		for p, a := range m.Attrs {
			if u, g, _ := strings.Cut(a[ownerMark], ":"); strings.HasPrefix(p, whole(args[1])+"/") && args[i+1] == map[string]string{"-uid": u, "-gid": g}[args[i]] {
				fmt.Fprintln(fakeOut(), p)
				break
			}
		}
		return nil
	}
	if at < 0 && !devices {
		return foundInOrder(args)
	}
	start := args[slices.IndexFunc(args, func(a string) bool { return !slices.Contains([]string{"-P", "-H", "-L"}, a) })]
	var skip []string
	only := ""
	for i, a := range args {
		switch a {
		case "-path":
			skip = append(skip, filepath.Clean(args[i+1]))
		case "-type":
			only = args[i+1]
		}
	}
	names, err := tree(start)
	if err != nil {
		return err
	}
	inFolderOrder(names[1:]) // the first is start itself
	if slices.Contains(args, "-mindepth") {
		names = names[1:]
	}
	var out strings.Builder
	for _, rel := range names {
		n := filepath.Join(start, rel)
		if slices.ContainsFunc(skip, func(s string) bool { return n == s || strings.HasPrefix(n, s+"/") }) {
			continue
		}
		fi, err := os.Lstat(n)
		if err != nil {
			return err
		}
		mine := m.Attrs[whole(n)]
		device := m.Whiteouts[whole(n)] || mine[charDevMark] != ""
		if devices {
			if device {
				out.WriteString("./" + n + "\x00")
			}
			continue
		}
		st, _ := fi.Sys().(*syscall.Stat_t)
		kind, to := "f", ""
		mode := st.Mode & 0o7777
		switch {
		case device:
			kind = "c"
		case fi.IsDir():
			kind = "d"
		case fi.Mode()&fs.ModeSymlink != 0:
			kind, mode = "l", 0o777 // a link's on Linux
			to, _ = os.Readlink(n)
		case fi.Mode()&fs.ModeNamedPipe != 0:
			kind = "p"
		case fi.Mode()&fs.ModeSocket != 0:
			kind = "s"
		}
		if only != "" && kind != only {
			continue
		}
		owner := mine[ownerMark]
		if owner == "" {
			owner = "0:0"
		}
		uid, gid, _ := strings.Cut(owner, ":")
		out.WriteString(strings.NewReplacer("%y", kind, "%m", strconv.FormatUint(uint64(mode), 8), "%U", uid, "%G", gid, "%s", strconv.FormatInt(fi.Size(), 10),
			"%b", strconv.FormatInt(st.Blocks, 10), "%C@", fmt.Sprintf("%d.5", fi.ModTime().Unix()), "%D", "1", "%p", strings.TrimSuffix("./"+n, "/."), "%l", to, `\0`, "\x00", `\n`, "\n").Replace(args[at+1]))
	}
	_, err = io.WriteString(fakeOut(), out.String())
	return err
}

// carryFindOrderEnv has find list each folder's entries in an order of its
// own, lexical or reverse, as any file system may have them, a folder still
// before what's in it: TestCarryFolderOrder's two runs, which must end the
// same.
const carryFindOrderEnv = "DEVVM_CARRY_FIND_ORDER"

// inFolderOrder sorts paths, which one listing found, as a listing does
// whose folders have their entries in carryFindOrderEnv's order: each
// path after the folder that has it, and a folder's entries by name, or
// by name backwards with reverse. Without it, they stay as they are.
func inFolderOrder(paths []string) {
	order := os.Getenv(carryFindOrderEnv)
	if order == "" {
		return
	}
	slices.SortStableFunc(paths, func(a, b string) int {
		x, y := strings.Split(a, "/"), strings.Split(b, "/")
		for i := range min(len(x), len(y)) {
			if c := strings.Compare(x[i], y[i]); c != 0 {
				if order == "reverse" {
					return -c
				}
				return c
			}
		}
		return len(x) - len(y)
	})
}

// foundInOrder is this machine's find with args, its paths in
// carryFindOrderEnv's order when it's set and they're a listing, each
// ended by -print0's NUL or -print's newline: not with -quit, which asks
// whether there's any, nor with -exec, which prints what the files hold.
func foundInOrder(args []string) error {
	end := ""
	switch {
	case os.Getenv(carryFindOrderEnv) == "" || slices.Contains(args, "-quit") || slices.Contains(args, "-exec"):
	case slices.Contains(args, "-print0"):
		end = "\x00"
	case slices.Contains(args, "-print"):
		end = "\n"
	}
	if end == "" {
		return run(nil, "/usr/bin/find", args...)
	}
	var out bytes.Buffer
	cmd := exec.Command("/usr/bin/find", args...) //nolint:gosec,noctx // G204: a fake stands for one command, and ends with it
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, &out, fakeErr()
	err := cmd.Run()
	if s := strings.TrimSuffix(out.String(), end); s != "" {
		paths := strings.Split(s, end)
		inFolderOrder(paths)
		for _, p := range paths {
			fmt.Fprint(fakeOut(), p+end)
		}
	}
	return err
}

// carryAttrs is getfattr -d -e hex -m PATTERN -- FILE….
func carryAttrs(m fakeMarks, args []string) error {
	re, err := regexp.Compile(args[slices.Index(args, "-m")+1])
	if err != nil {
		return err
	}
	for _, p := range args[slices.Index(args, "--")+1:] {
		if _, err := os.Lstat(p); err != nil {
			return err
		}
		a := m.Attrs[whole(p)]
		var out strings.Builder
		for _, name := range slices.Sorted(maps.Keys(a)) {
			if !strings.HasPrefix(name, "!") && re.MatchString(name) {
				fmt.Fprintf(&out, "%s=0x%x\n", name, a[name])
			}
		}
		if out.Len() > 0 {
			fmt.Fprintf(fakeOut(), "# file: %s\n%s\n", strings.NewReplacer("\n", `\012`, `\`, `\134`).Replace(filepath.Clean(p)), out.String()) // it drops a leading ./
		}
	}
	return nil
}

// carryMv is mv -T: a folder takes the place of an empty one alone.
func carryMv(m fakeMarks, args []string) error {
	from, to := args[len(args)-2], args[len(args)-1]
	if !slices.Contains(args, "-T") {
		return fmt.Errorf("mv: not to one path: %v", args)
	}
	fi, err := os.Lstat(from)
	if err != nil {
		return err
	}
	if was, err := os.Lstat(to); err == nil {
		if slices.Contains(args, "-n") {
			return nil
		}
		if was.IsDir() != fi.IsDir() {
			return fmt.Errorf("mv: cannot overwrite %s", to)
		}
		if in, _ := os.ReadDir(to); was.IsDir() && len(in) > 0 {
			return fmt.Errorf("mv: %s: Directory not empty", to)
		}
	}
	if err := m.move(from, to); err != nil {
		return err
	}
	if dir := os.Getenv(carryRecordsEnv); dir != "" && strings.HasSuffix(to, "/"+carryMove+"/carry/etc.rec") {
		return keepRecord(dir, to)
	}
	return nil
}

// keepRecord copies the record of /etc that mv put in place at rec to the
// next of carryRecordsEnv's folder's recs/N, at its path below a root.
func keepRecord(dir, rec string) error {
	b, err := os.ReadFile(rec) //nolint:gosec // G304: the harness's own root
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, "recs"), 0o700); err != nil {
		return err
	}
	for n := 0; ; n++ {
		at := filepath.Join(dir, "recs", strconv.Itoa(n))
		if err := os.Mkdir(at, 0o700); errors.Is(err, fs.ErrExist) {
			continue
		} else if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Join(at, carryMove, "carry"), 0o700); err != nil {
			return err
		}
		return writeFresh(filepath.Join(at, carryMove, "carry", "etc.rec"), b)
	}
}

// carryArchive is the fake tar's: what to copy, from where, and the names
// that it read of the accounts.
type carryArchive struct {
	From          string
	Names         []string
	Users, Groups map[string]string
}

// accountNames are the names of the accounts in a file by their numbers,
// the first of those that share one, and their numbers by name.
func accountNames(f string) (names, numbers map[string]string) {
	b, _ := os.ReadFile(f) //nolint:gosec // G304: the harness's own file
	names, numbers = map[string]string{}, map[string]string{}
	for l := range strings.Lines(string(b)) {
		if p := strings.Split(l, ":"); len(p) > 2 {
			names[p[2]] = cmp.Or(names[p[2]], p[0])
			numbers[p[0]] = cmp.Or(numbers[p[0]], p[2])
		}
	}
	return names, numbers
}

// partedFrom is the first of names that a folder among them has and that
// comes after a path outside that folder, or "". GNU tar gives a folder its
// time as it unpacks the first path outside it, so what comes in later
// changes the time again.
func partedFrom(names []string) string {
	var open []string
	left := map[string]bool{}
	for _, n := range names {
		for len(open) > 0 && !strings.HasPrefix(n, open[len(open)-1]+"/") {
			left[open[len(open)-1]] = true
			open = open[:len(open)-1]
		}
		for up := filepath.Dir(n); up != "." && up != "/"; up = filepath.Dir(up) {
			if left["./"+up] {
				return n
			}
		}
		open = append(open, n)
	}
	return ""
}

// carryTar is GNU tar's two sides of a copy, with owners by name but under
// --numeric-owner. It fails for a list of paths that would cost a folder its
// time (partedFrom).
func carryTar(m fakeMarks, dir string, args []string) error {
	root := filepath.Join(dir, "root")
	if args[0] == "--version" {
		says, err := os.ReadFile(filepath.Join(dir, "tar.version")) //nolint:gosec // G304: the harness's own file
		if err != nil {
			says = []byte("tar (GNU tar) 1.35\n")
		}
		_, err = fakeOut().Write(says)
		return err
	}
	if args[0] == "-t" { // a package's files
		for r := tar.NewReader(os.Stdin); ; {
			h, err := r.Next()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			fmt.Fprintln(fakeOut(), h.Name)
		}
	}
	numeric := slices.Contains(args, "--numeric-owner")
	need := []string{"--xattrs", "--acls", "--sparse", "--null", "--no-recursion"}
	if args[0] == "-x" {
		need = []string{"--xattrs", "--xattrs-include=*", "--acls", "--warning=no-timestamp"}
	}
	for _, o := range need {
		if !slices.Contains(args, o) {
			return fmt.Errorf("tar: no %s", o)
		}
	}
	at := args[slices.Index(args, "-C")+1]
	if args[0] == "-c" {
		a := carryArchive{From: at}
		var err error
		if a.Names, err = items(args[slices.Index(args, "-T")+1]); err != nil {
			return err
		}
		if n := partedFrom(a.Names); n != "" {
			return fmt.Errorf("tar: %s comes after a path outside a folder that has it, so that folder would lose its time", n)
		}
		if !numeric {
			files := map[string]string{"passwd": filepath.Join(root, "etc/passwd"), "group": filepath.Join(root, "etc/group")}
			bound, _ := os.ReadFile(filepath.Join(dir, "bound")) //nolint:gosec // G304: the harness's own file
			for l := range bytes.Lines(bound) {
				if f := strings.Fields(string(l)); len(f) == 2 {
					files[filepath.Base(f[0])] = f[1]
				}
			}
			a.Users, _ = accountNames(files["passwd"])
			a.Groups, _ = accountNames(files["group"])
		}
		for _, n := range a.Names {
			if fi, err := os.Lstat(filepath.Join(at, n)); err != nil {
				return err
			} else if fi.Mode()&fs.ModeSocket != 0 {
				fmt.Fprintf(fakeErr(), "tar: %s: socket ignored\n", n)
			}
		}
		return gob.NewEncoder(fakeOut()).Encode(a)
	}
	var a carryArchive
	if err := gob.NewDecoder(os.Stdin).Decode(&a); err != nil {
		return err
	}
	for _, n := range a.Names {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(at, n)), 0o755); err != nil { //nolint:gosec // G301: as tar's
			return err
		}
	}
	if err := m.copyAll(a.From, at, a.Names); err != nil {
		return err
	}
	_, users := accountNames(filepath.Join(root, "etc/passwd"))
	_, groups := accountNames(filepath.Join(root, "etc/group"))
	by := func(id string, names, ids map[string]string) string {
		if to := ids[names[id]]; to != "" {
			return to
		}
		return id
	}
	for _, n := range a.Names {
		// A file's second name has its marks too.
		if err := m.copyMarks(filepath.Join(a.From, n), filepath.Join(at, n)); err != nil {
			return err
		}
		mine := m.Attrs[whole(filepath.Join(at, n))]
		if u, g, ok := strings.Cut(mine[ownerMark], ":"); ok && !numeric {
			mine[ownerMark] = by(u, a.Users, users) + ":" + by(g, a.Groups, groups)
		}
		if slices.Contains(args, "--xattrs-exclude=trusted.overlay.*") {
			maps.DeleteFunc(mine, func(k, _ string) bool { return strings.HasPrefix(k, "trusted.overlay.") })
		}
	}
	says, _ := os.ReadFile(filepath.Join(dir, "tar.says")) //nolint:gosec // G304: the harness's own file
	_, err := fakeErr().Write(says)
	return err
}
