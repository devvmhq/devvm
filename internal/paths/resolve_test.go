package paths

import (
	"os"
	"path/filepath"
	"testing"
)

// Physical resolves every link as far as the path exists; PhysicalParent
// only the folder's.
func TestPhysical(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "dir")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ in, physical, parent string }{
		{link, dir, link},
		{filepath.Join(link, "sub"), filepath.Join(dir, "sub"), filepath.Join(dir, "sub")},
		{filepath.Join(link, "new", "deeper"), filepath.Join(dir, "new", "deeper"), filepath.Join(link, "new", "deeper")},
		{filepath.Join(link, "sub", "..", "sub"), filepath.Join(dir, "sub"), filepath.Join(dir, "sub")},
		{"/", "/", "/"},
	} {
		if got := Physical(tc.in); got != tc.physical {
			t.Errorf("Physical(%s) = %s, want %s", tc.in, got, tc.physical)
		}
		if got := PhysicalParent(tc.in); got != tc.parent {
			t.Errorf("PhysicalParent(%s) = %s, want %s", tc.in, got, tc.parent)
		}
	}
	if got := Physical("relative/none"); got != "relative/none" {
		t.Errorf("Physical of a path that never resolves = %s", got)
	}
}

// In and Under find a path in a folder by name, as Within and Below do,
// and by identity too: on a volume that ignores case, such as macOS's, a
// name in another case is the same folder. An empty folder holds nothing.
func TestInAndUnder(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "dir")
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		path, dir string
		in, under bool
	}{
		{dir, dir, true, false},
		{filepath.Join(dir, "sub"), dir, true, true},
		{filepath.Join(dir, "none", "deeper"), dir, true, true},
		{dir + "x", dir, false, false},
		{root, dir, false, false},
		{"/", "/", true, false},
		{dir, "", false, false},
	}
	if _, err := os.Stat(filepath.Join(root, "DIR")); err == nil {
		cases = append(cases, []struct {
			path, dir string
			in, under bool
		}{
			{filepath.Join(root, "DIR"), dir, true, false},
			{filepath.Join(root, "Dir", "sub"), dir, true, true},
			{filepath.Join(root, "Dir", "SUB", "none"), dir, true, true},
			{dir, filepath.Join(root, "DIR"), true, false},
			{filepath.Join(root, "DIRx"), dir, false, false},
		}...)
	} else {
		t.Log("this volume tells names apart by case: only the cases by name ran")
	}
	for _, tc := range cases {
		if got := In(tc.path, tc.dir); got != tc.in {
			t.Errorf("In(%s, %s) = %v", tc.path, tc.dir, got)
		}
		if got := Under(tc.path, tc.dir); got != tc.under {
			t.Errorf("Under(%s, %s) = %v", tc.path, tc.dir, got)
		}
	}
}

// A folder that a data volume also names, as macOS's firmlinks name
// /Users on /System/Volumes/Data, is in the folders above its name there:
// the volume's root and what holds it, by name and by identity. It's
// found only when the volume's folder is the same folder, and the
// deepest part of a path that exists decides it.
func TestInDataVolume(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// sys/data is the data volume; the user's folder, at root/users/u,
	// is also sys/data/<root>/users, a link that stands in for the
	// firmlink, as a firmlink is the same folder by stat.
	users := filepath.Join(root, "users")
	user := filepath.Join(users, "u")
	other := filepath.Join(root, "other")
	vols := filepath.Join(root, "sys")
	data := filepath.Join(vols, "data")
	mkdirs(t, user, other, filepath.Join(data, root, "other"))
	if err := os.Symlink(users, filepath.Join(data, users)); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		path, dir string
		in        bool
	}{
		{user, data, true},
		{user, vols, true},
		{user, filepath.Join(data, users), true},
		{filepath.Join(user, "none", "deeper"), data, true},
		{users, data, true},
		{user, data + "x", false},
		// other's name on the volume is a folder of its own, not other.
		{other, data, false},
		{root, data, false},
		{"/", data, false},
		{filepath.Join(data, users, "u"), data, true},
		{user, "", false},
	}
	if _, err := os.Stat(filepath.Join(root, "SYS")); err == nil {
		cases = append(cases, struct {
			path, dir string
			in        bool
		}{user, filepath.Join(root, "SYS", "Data"), true})
	}
	for _, tc := range cases {
		if got := folderOf(tc.path, data).In(DirOf(tc.dir)); got != tc.in {
			t.Errorf("folderOf(%s, %s).In(%s) = %v", tc.path, data, tc.dir, got)
		}
	}
	// With no data volume, nothing above the volume's names holds them.
	if folderOf(user, "").In(DirOf(data)) {
		t.Errorf("folderOf(%s) with no data volume is in %s", user, data)
	}
	// A Folder read once answers for every folder it's compared with.
	f := folderOf(user, data)
	for _, dir := range []string{data, vols, users} {
		if !f.In(DirOf(dir)) {
			t.Errorf("%s read once isn't in %s", user, dir)
		}
	}
	if f.In(DirOf(other)) || f.In(DirOf("")) {
		t.Errorf("%s read once is in %s or in no folder", user, other)
	}
}

// rootNamed takes off the names macOS gives the root, /.nofollow and
// /.resolve/N, however many lead the path, and leaves any other path as
// it is.
func TestRootNamed(t *testing.T) {
	for in, want := range map[string]string{
		"/.nofollow":                 "/",
		"/.nofollow/":                "/",
		"/.nofollow/Users/u":         "/Users/u",
		"/.nofollow/.nofollow/Users": "/Users",
		"/.resolve/1":                "/",
		"/.resolve/1/Users":          "/Users",
		"/.resolve/12/.nofollow/tmp": "/tmp",
		"/.resolve/":                 "/.resolve/",
		"/.resolve/x/Users":          "/.resolve/x/Users",
		"/.nofollowx":                "/.nofollowx",
		"/Users/.nofollow":           "/Users/.nofollow",
		"/tmp":                       "/tmp",
		"/":                          "/",
	} {
		if got := rootNamed(in); got != want {
			t.Errorf("rootNamed(%s) = %s, want %s", in, got, want)
		}
	}
}

func mkdirs(t *testing.T, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

// Within is the folder or inside it; Below only inside it.
func TestWithinAndBelow(t *testing.T) {
	for _, tc := range []struct {
		path, dir     string
		within, below bool
	}{
		{"/a/b", "/a/b", true, false},
		{"/a/b/c", "/a/b", true, true},
		{"/a/b/c", "/a/b/", true, true},
		{"/a/bc", "/a/b", false, false},
		{"/a", "/a/b", false, false},
		{"/a", "/", true, true},
		{"/", "/", true, false},
		{"a/b", "a", true, true},
	} {
		if got := Within(tc.path, tc.dir); got != tc.within {
			t.Errorf("Within(%s, %s) = %v", tc.path, tc.dir, got)
		}
		if got := Below(tc.path, tc.dir); got != tc.below {
			t.Errorf("Below(%s, %s) = %v", tc.path, tc.dir, got)
		}
	}
}
