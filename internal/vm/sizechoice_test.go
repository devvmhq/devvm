package vm

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/settings"
)

// sizeAsker is a SizeChoice on a temporary config folder whose Answer
// gives answers in turn, recording what it printed and asked.
type sizeAsker struct {
	t       *testing.T
	answers []string
	shown   []string // each message's names, in order
}

func (a *sizeAsker) record(m msg.M) { a.shown = append(a.shown, m.Names()) }

func (a *sizeAsker) answer(m msg.M) string {
	a.record(m)
	if len(a.answers) == 0 {
		a.t.Fatalf("asked %s with no answer left", m.Names())
	}
	v := a.answers[0]
	a.answers = a.answers[1:]
	return v
}

func (a *sizeAsker) choice(d paths.Dirs, h Host) SizeChoice {
	return SizeChoice{Dirs: d, Host: h, Reporter: a.ui()}
}

// ui asks for values with answer, in a terminal, and records what it's
// told.
func (a *sizeAsker) ui() *msg.Fake {
	return &msg.Fake{Terminal: true, OnAnswer: a.answer, OnSay: a.record, OnNote: a.record, OnWarn: a.record, OnInfo: a.record}
}

// saveSize saves s as new VMs' size in d's settings.json.
func saveSize(t *testing.T, d paths.Dirs, s Size) {
	t.Helper()
	if _, err := settings.Save(d, sizeValues(s)); err != nil {
		t.Fatal(err)
	}
}

// savedSize is new VMs' size as d's files give it.
func savedSize(t *testing.T, d paths.Dirs) Size {
	t.Helper()
	def, err := settings.Read(d)
	if err != nil {
		t.Fatal(err)
	}
	s := defaultSize(def)
	if def.Disk.Source == settings.FromBuiltin {
		s.Disk = "" // devvm's own default, which nothing saved
	}
	return s
}

// testDirs are devvm's folders in a test's own temporary folder.
func testDirs(t *testing.T) paths.Dirs {
	t.Helper()
	dir := t.TempDir()
	return paths.Dirs{Config: filepath.Join(dir, "config"), Data: filepath.Join(dir, "data")}
}

// Ask starts from the saved size, else base's fitted to the host; Enter
// keeps each, a refused value is said and asked again, and only what's
// typed is saved, with the saved disk kept. What config.toml sets isn't
// asked for.
func TestSizeChoiceAsk(t *testing.T) {
	big, small := Host{CPUs: 8, MemoryGiB: 32}, Host{CPUs: 2, MemoryGiB: 6}
	for _, tc := range []struct {
		name    string
		host    Host
		config  string // config.toml
		saved   Size
		answers []string
		want    *Size // the size saved afterwards; nil for none
		shown   []string
	}{
		{
			name: "Enter keeps base's and the default disk", host: big, answers: []string{"", "", ""},
			shown: []string{
				"size_question have_cpus=8 have_memory=32", "size_cpus_prompt cpus=4",
				"size_memory_prompt memory=8", "size_disk_prompt disk=20", "size_defaults size=cpus=4 memory=8GiB disk=20GiB",
			},
		},
		{
			name: "a small host's fitted", host: small, answers: []string{"", "", ""},
			shown: []string{
				"size_question have_cpus=2 have_memory=6", "size_cpus_prompt cpus=2",
				"size_memory_prompt memory=3", "size_disk_prompt disk=20", "size_defaults size=cpus=2 memory=3GiB disk=20GiB",
			},
		},
		{
			name: "typed", host: big, answers: []string{"2", "4G", "8GiB"}, want: &Size{CPUs: "2", Memory: "4", Disk: "8"},
			shown: []string{
				"size_question have_cpus=8 have_memory=32", "size_cpus_prompt cpus=4",
				"size_memory_prompt memory=8", "size_disk_prompt disk=20", "size_defaults size=cpus=2 memory=4GiB disk=8GiB",
			},
		},
		{
			name: "refused, then asked again", host: big, answers: []string{"16", "x", "6", "31", "", "3", "4"},
			want: &Size{CPUs: "6", Disk: "4"},
			shown: []string{
				"size_question have_cpus=8 have_memory=32",
				"size_cpus_prompt cpus=4", "too_many_cpus have=8 want=16",
				"size_cpus_prompt cpus=4", `cpus_not_number flag=--cpus value="x"`,
				"size_cpus_prompt cpus=4",
				"size_memory_prompt memory=8", "too_much_memory have=32 max=30 want=31",
				"size_memory_prompt memory=8",
				"size_disk_prompt disk=20", `disk_too_small flag=--disk min=4 value="3"`,
				"size_disk_prompt disk=20", "size_defaults size=cpus=6 memory=8GiB disk=4GiB",
			},
		},
		{
			name: "from the saved size", host: big, saved: Size{CPUs: "6", Disk: "60"}, answers: []string{"", "16", ""},
			want: &Size{CPUs: "6", Memory: "16", Disk: "60"},
			shown: []string{
				"size_question have_cpus=8 have_memory=32", "size_cpus_prompt cpus=6",
				"size_memory_prompt memory=8", "size_disk_prompt disk=60", "size_defaults size=cpus=6 memory=16GiB disk=60GiB",
			},
		},
		{
			name: "config.toml's CPUs and disk", host: big, config: "[size]\ncpus = 2\ndisk = 4\n", answers: []string{"16"},
			want: &Size{CPUs: "2", Memory: "16", Disk: "4"},
			shown: []string{
				"setup_in_config file=$CONFIG key=size.cpus", "size_question have_cpus=8 have_memory=32",
				"size_memory_prompt memory=8", "setup_in_config file=$CONFIG key=size.disk",
				"size_defaults size=cpus=2 memory=16GiB disk=4GiB",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDirs(t)
			if tc.config != "" {
				writeFile(t, d.ConfigFile(), tc.config)
			}
			if tc.saved != (Size{}) {
				saveSize(t, d, tc.saved)
			}
			a := &sizeAsker{t: t, answers: tc.answers}
			if err := a.choice(d, tc.host).Ask(); err != nil {
				t.Fatal(msg.NamesOf(err))
			}
			for i, s := range tc.shown {
				tc.shown[i] = strings.ReplaceAll(s, "$CONFIG", d.ConfigFile())
			}
			if !slices.Equal(a.shown, tc.shown) {
				t.Errorf("shown\n%q\nwant\n%q", a.shown, tc.shown)
			}
			_, err := os.Stat(d.Settings())
			if written := err == nil; written != (tc.want != nil || tc.saved != (Size{})) {
				t.Errorf("settings.json written %v", written)
			}
			want := tc.saved
			if tc.want != nil {
				want = *tc.want
			}
			if got := savedSize(t, d); got != want {
				t.Errorf("saved %+v, want %+v", got, want)
			}
		})
	}
}

// Where its question is refused, Ask returns the refusal, naming devvm
// size -g, having said and saved nothing.
func TestSizeChoiceRefused(t *testing.T) {
	d := testDirs(t)
	a := &sizeAsker{t: t}
	c := a.choice(d, Host{CPUs: 8, MemoryGiB: 32})
	c.Reporter.(*msg.Fake).Terminal = false
	if err := c.Ask(); msg.NamesOf(err) != "no_input answer=devvm size -g" {
		t.Errorf("Ask: %v", msg.NamesOf(err))
	}
	if _, err := os.Stat(d.Settings()); err == nil || len(a.shown) != 0 {
		t.Errorf("settings.json written, or said %q", a.shown)
	}
}

// AskVM asks a new VM's CPUs, memory and disk, each from the summary's,
// the disk after its own line of context; Enter keeps one, a disk below
// the image's or not a size is said and asked again, a size given isn't
// asked, and where it can't ask, the VM keeps its size. Nothing is saved.
func TestSizeChoiceAskVM(t *testing.T) {
	shown := Size{CPUs: "4", Memory: "8", Disk: "100"}
	q := "new_vm_size_question have_cpus=8 have_memory=32"
	cpus, mem, disk := "new_vm_cpus_prompt cpus=4", "new_vm_memory_prompt memory=8", "new_vm_disk_prompt disk=100"
	for _, tc := range []struct {
		name     string
		given    Size
		answers  []string
		terminal bool
		minDisk  float64 // the image's disk: 100 unless set
		want     Size
		shown    []string
	}{
		{
			name: "a slim image's 4 GiB", answers: []string{"", "", "3", "4"}, terminal: true, minDisk: 4,
			want: Size{CPUs: "4", Memory: "8", Disk: "4"},
			shown: []string{
				q, cpus, mem, "new_vm_disk_question", disk, `disk_too_small flag=--disk min=4 value="3"`, disk,
			},
		},
		{
			name: "Enter keeps the summary's", answers: []string{"", "", ""}, terminal: true, want: shown,
			shown: []string{q, cpus, mem, "new_vm_disk_question", disk},
		},
		{
			name: "a disk typed", answers: []string{"", "", "150G"}, terminal: true,
			want:  Size{CPUs: "4", Memory: "8", Disk: "150"},
			shown: []string{q, cpus, mem, "new_vm_disk_question", disk},
		},
		{
			name: "too small, then not a size", answers: []string{"", "", "50", "x", "120"}, terminal: true,
			want: Size{CPUs: "4", Memory: "8", Disk: "120"},
			shown: []string{
				q, cpus, mem, "new_vm_disk_question", disk, "disk_below_image min=100 want=50",
				disk, `size_not_gib flag=--disk value="x"`, disk,
			},
		},
		{
			name: "--disk given", given: Size{Disk: "200"}, answers: []string{"", ""}, terminal: true,
			want:  Size{CPUs: "4", Memory: "8", Disk: "200"},
			shown: []string{q, cpus, mem},
		},
		{
			name: "only the disk left", given: Size{CPUs: "2", Memory: "4"}, answers: []string{""}, terminal: true,
			want:  Size{CPUs: "2", Memory: "4", Disk: "100"},
			shown: []string{"new_vm_disk_question", disk},
		},
		{name: "can't ask", want: shown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDirs(t)
			a := &sizeAsker{t: t, answers: tc.answers}
			c := a.choice(d, Host{CPUs: 8, MemoryGiB: 32})
			c.Reporter.(*msg.Fake).Terminal = tc.terminal
			got := c.AskVM(tc.given.Or(shown), shown, tc.given, cmp.Or(tc.minDisk, 100))
			if got != tc.want {
				t.Errorf("AskVM = %+v, want %+v", got, tc.want)
			}
			if !slices.Equal(a.shown, tc.shown) {
				t.Errorf("shown\n%q\nwant\n%q", a.shown, tc.shown)
			}
			if _, err := os.Stat(d.Settings()); err == nil {
				t.Error("settings.json written")
			}
		})
	}
}

// Set saves what the flags give, checked, keeping the rest as saved; a
// size config.toml sets is refused.
func TestSizeChoiceSet(t *testing.T) {
	d := testDirs(t)
	saveSize(t, d, Size{Disk: "60"})
	a := &sizeAsker{t: t}
	c := a.choice(d, Host{CPUs: 8, MemoryGiB: 32})
	if err := c.Set(Size{CPUs: "2", Memory: "4GiB"}); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	for _, s := range []Size{{CPUs: "9"}, {Memory: "31"}, {Memory: "x"}} {
		if err := c.Set(s); err == nil {
			t.Errorf("Set(%+v) took it", s)
		}
	}
	if got := savedSize(t, d); got != (Size{CPUs: "2", Memory: "4", Disk: "60"}) {
		t.Errorf("saved %+v", got)
	}
	if !slices.Equal(a.shown, []string{"size_defaults size=cpus=2 memory=4GiB disk=60GiB"}) {
		t.Errorf("shown %q", a.shown)
	}
	writeFile(t, d.ConfigFile(), "[size]\nmemory = \"8G\"\n")
	if err := c.Set(Size{Memory: "16"}); msg.NamesOf(err) != "set_in_config file="+d.ConfigFile()+" key=size.memory" {
		t.Errorf("Set over config.toml's: %v", msg.NamesOf(err))
	}
	if err := c.Set(Size{CPUs: "4"}); err != nil {
		t.Errorf("Set what config.toml leaves: %v", msg.NamesOf(err))
	}
	if got := savedSize(t, d); got != (Size{CPUs: "4", Memory: "8", Disk: "60"}) {
		t.Errorf("in effect %+v", got)
	}
}

// writeFile writes a test's file, its folder first.
func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The first run asks for new VMs' size, before base's features are
// chosen, when no size is set and none was given; the new VM gets what's
// typed, and the next run doesn't ask. Refused (no terminal), it goes on
// with the size new VMs get.
func TestFirstRunSize(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	a := &sizeAsker{t: t}
	ui := a.ui()
	ui.OnAsk, ui.OnConfirm = unasked(t), unasked(t)
	e.Reporter = ui
	// terminals has questions asked, or refused.
	terminals := func(on bool) { ui.Terminal = on }
	terminals(true)

	asked := func(given Size) bool {
		t.Helper()
		a.shown, a.answers = nil, []string{"", "", ""}
		def, err := settings.Read(e.Dirs)
		if err != nil {
			t.Fatal(err)
		}
		if err := (creation{Launch{e}}).firstRunSize(given, def); err != nil {
			t.Fatal(msg.NamesOf(err))
		}
		return len(a.shown) > 0
	}
	if asked(Size{CPUs: "2"}) || asked(Size{Memory: "4"}) || asked(Size{Disk: "8"}) {
		t.Error("asked with --cpus, --memory or --disk")
	}
	terminals(false)
	if asked(Size{}) {
		t.Error("asked without a terminal")
	}
	terminals(true)
	writeFile(t, e.Dirs.ConfigFile(), "[size]\ndisk = 120\n")
	if asked(Size{}) {
		t.Error("asked with a size set")
	}
	if err := os.Remove(e.Dirs.ConfigFile()); err != nil {
		t.Fatal(err)
	}

	a.shown, a.answers = nil, []string{"2", "4", "24"}
	st := existingVM(t, e, Options{Network: "open"})
	if got := f.Instances[st.Name()].Size; got.CPUs != 2 || got.MemoryGiB != 4 || got.DiskGiB != 24 {
		t.Errorf("the new VM got %+v", got)
	}
	// Under the first run's line, then base's features, before the
	// summary.
	if len(a.shown) < 2 || a.shown[0] != "first_run_defaults" || a.shown[1] != "size_question have_cpus=8 have_memory=32" {
		t.Errorf("shown %q", a.shown)
	}
	feat, sum := slices.IndexFunc(a.shown, func(s string) bool { return strings.HasPrefix(s, "base_features ") }),
		slices.IndexFunc(a.shown, func(s string) bool { return strings.HasPrefix(s, "new_vm_summary ") })
	if feat < 0 || sum < feat {
		t.Errorf("shown %q: want base's features before the summary", a.shown)
	}
	if def, err := settings.Read(e.Dirs); err != nil || !def.Features.Chosen {
		t.Errorf("base's features unchosen: %+v, %v", def.Features, err)
	}
	if asked(Size{}) {
		t.Error("asked again after the first run")
	}
}
