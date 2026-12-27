package skiptest

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Cond is one condition, or several that hold together (And), each made by
// one of the functions below.
type Cond struct{ parts []part }

// part is one condition: its kind, and its value, "" for a kind that takes
// none.
type part struct{ kind, value string }

// The conditions' kinds. Skip checks each but the told ones, which the test
// finds out itself and says in its reason.
const (
	kindOS             = "os"
	kindArch           = "arch"
	kindRoot           = "root"
	kindNotRoot        = "not-root"
	kindNoTool         = "no-tool"
	kindShort          = "short"
	kindHelper         = "helper"
	kindRealTools      = "real-tools"
	kindReplacedByReal = "replaced-by-real"
	kindOwnRun         = "own-run"
	kindE2E            = "e2e"
	kindGuestOffLinux  = "guest-off-linux"
	kindBuild          = "build" // told, but for its value cgo

	kindUsernsBlocked = "userns-blocked"
	kindToolLacks     = "tool-lacks"
	kindFSLacks       = "fs-lacks"
	kindHostLacks     = "host-lacks"
	kindHostConfig    = "host-config"
	kindBackendLacks  = "backend-lacks"
	kindCarryShard    = "carry-shard"
)

// cgo is Build's value for a test binary built with cgo, which Skip checks.
const cgo = "cgo"

// linux is the OS that a VM runs.
const linux = "linux"

// OS holds when the test runs on goos.
func OS(goos string) Cond { return one(kindOS, goos) }

// NotOS holds when the test doesn't run on goos.
func NotOS(goos string) Cond { return one(kindOS, "!"+goos) }

// Arch holds when the test is built for goarch.
func Arch(goarch string) Cond { return one(kindArch, goarch) }

// NotArch holds when the test isn't built for goarch.
func NotArch(goarch string) Cond { return one(kindArch, "!"+goarch) }

// Root holds when the test runs as root.
func Root() Cond { return one(kindRoot, "") }

// NotRoot holds when the test doesn't run as root.
func NotRoot() Cond { return one(kindNotRoot, "") }

// NoTool holds when there's no program name on PATH (NeedTool).
func NoTool(name string) Cond { return one(kindNoTool, name) }

// Short holds in go test -short.
func Short() Cond { return one(kindShort, "") }

// Helper holds when variable is unset: the test runs only as another
// test's child, which sets it.
func Helper(variable string) Cond { return one(kindHelper, variable) }

// RealTools holds when variable is unset: the test runs only with the real
// tools, in a run that sets it.
func RealTools(variable string) Cond { return one(kindRealTools, variable) }

// ReplacedByReal holds when variable is set: a run with the real tools
// checks what the test does with fakes.
func ReplacedByReal(variable string) Cond { return one(kindReplacedByReal, variable) }

// OwnRun holds when variable is unset: another task runs the test, with it
// set.
func OwnRun(variable string) Cond { return one(kindOwnRun, variable) }

// E2E holds when variable is unset: tests/e2e runs the test on a VM of its
// own, with it set.
func E2E(variable string) Cond { return one(kindE2E, variable) }

// GuestOffLinux holds off Linux: the test runs a guest's script, which only
// Linux can.
func GuestOffLinux() Cond { return one(kindGuestOffLinux, "") }

// Build says how the test binary is built, such as cgo, which Skip checks,
// test-build or no-release-key.
func Build(what string) Cond { return one(kindBuild, what) }

// UsernsBlocked says that this host keeps devvm out of a user namespace,
// which the test found.
func UsernsBlocked() Cond { return one(kindUsernsBlocked, "") }

// ToolLacks says that the tool name is there without what the test needs of
// it, such as tar without GNU's options (gnu).
func ToolLacks(name, what string) Cond { return one(kindToolLacks, name+":"+what) }

// FSLacks says that the test's volume lacks what, such as case-folding.
func FSLacks(what string) Cond { return one(kindFSLacks, what) }

// HostLacks says that the machine lacks a device or a kind of file, such as
// kvm.
func HostLacks(what string) Cond { return one(kindHostLacks, what) }

// HostConfig says that this machine's system config already sets what the
// test would, such as git-system-config.
func HostConfig(what string) Cond { return one(kindHostConfig, what) }

// BackendLacks says that the backend under the conformance suite can't do
// what here: boots or restart.
func BackendLacks(what string) Cond { return one(kindBackendLacks, what) }

// CarryShard says that this run's DEVVM_CARRY_SHARD leaves the unit to
// another shard.
func CarryShard() Cond { return one(kindCarryShard, "") }

// one is the condition of one part.
func one(kind, value string) Cond { return Cond{[]part{{kind, value}}} }

// And holds when both c and d do.
func (c Cond) And(d Cond) Cond { return Cond{slices.Concat(c.parts, d.parts)} }

// String is the condition as testdata/skips.txt writes it, its parts joined
// with commas.
func (c Cond) String() string { return strings.Join(c.Parts(), ",") }

// Parts are the conditions that hold together in c, each as text.
func (c Cond) Parts() []string {
	parts := make([]string, len(c.parts))
	for i, p := range c.parts {
		parts[i] = p.String()
	}
	return parts
}

func (p part) String() string {
	if p.value == "" {
		return p.kind
	}
	return p.kind + ":" + p.value
}

// A value is a name of an OS, a tool, a variable or a thing, and an os and
// an arch may start with ! for any other.
var (
	plainValue  = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	negateValue = regexp.MustCompile(`^!?[a-z0-9]+$`)
	pairValue   = regexp.MustCompile(`^[A-Za-z0-9_.-]+:[A-Za-z0-9_.-]+$`)
)

// check is an error when p isn't a condition: a kind it doesn't know, or a
// value that the kind doesn't take.
func (p part) check() error {
	ok := false
	switch p.kind {
	case kindRoot, kindNotRoot, kindShort, kindGuestOffLinux, kindUsernsBlocked, kindCarryShard:
		ok = p.value == ""
	case kindOS, kindArch:
		ok = negateValue.MatchString(p.value)
	case kindToolLacks:
		ok = pairValue.MatchString(p.value)
	case kindNoTool, kindHelper, kindRealTools, kindReplacedByReal, kindOwnRun, kindE2E, kindBuild,
		kindFSLacks, kindHostLacks, kindHostConfig, kindBackendLacks:
		ok = plainValue.MatchString(p.value)
	default:
		return fmt.Errorf("%q isn't a condition: its kinds are in internal/skiptest/cond.go", p)
	}
	if !ok {
		return fmt.Errorf("%q isn't a value that the condition %s takes", p.value, p.kind)
	}
	return nil
}

// holds reports whether p holds on h, as far as skiptest can tell: a told
// condition always does, as the test found it.
func (p part) holds(h host) bool {
	switch p.kind {
	case kindOS:
		return matches(p.value, h.goos)
	case kindArch:
		return matches(p.value, h.goarch)
	case kindRoot:
		return h.uid == 0
	case kindNotRoot:
		return h.uid != 0
	case kindNoTool:
		return !h.hasTool(p.value)
	case kindShort:
		return h.short
	case kindHelper, kindRealTools, kindOwnRun, kindE2E:
		return h.getenv(p.value) == ""
	case kindReplacedByReal:
		return h.getenv(p.value) != ""
	case kindGuestOffLinux:
		return h.goos != linux
	case kindBuild:
		return p.value != cgo || h.cgo
	}
	return true
}

// matches reports whether value, a name or !name, is true of have.
func matches(value, have string) bool {
	if name, not := strings.CutPrefix(value, "!"); not {
		return have != name
	}
	return have == value
}

// Parse reads a condition as String writes it.
func Parse(s string) (Cond, error) {
	var c Cond
	for text := range strings.SplitSeq(s, ",") {
		kind, value, _ := strings.Cut(text, ":")
		p := part{kind, value}
		if err := p.check(); err != nil {
			return Cond{}, err
		}
		if p.String() != text {
			return Cond{}, fmt.Errorf("%q isn't a condition: it ends in a colon", text)
		}
		c.parts = append(c.parts, p)
	}
	return c, nil
}

// scriptConds is one or more of a testscript line's conditions, each in
// brackets.
var scriptConds = regexp.MustCompile(`^(\[[^][]+\]\s*)+$`)

// scriptCond is one of them, without its brackets.
var scriptCond = regexp.MustCompile(`\[([^][]+)\]`)

// FromScript is the condition of a testscript skip line's brackets, such as
// "[!darwin] [!linux]", each one of testscript's that says why a script
// can't run here: an OS, an architecture, a missing program or -short.
func FromScript(brackets string) (Cond, error) {
	if !scriptConds.MatchString(brackets) {
		return Cond{}, fmt.Errorf("%q isn't testscript's conditions, each in brackets", brackets)
	}
	var c Cond
	for _, m := range scriptCond.FindAllStringSubmatch(brackets, -1) {
		d, err := fromScript(m[1])
		if err != nil {
			return Cond{}, err
		}
		c = c.And(d)
	}
	return c, nil
}

// errScript is a testscript condition with no counterpart here.
var errScript = errors.New("isn't a condition a script skips for: an OS, an architecture, !exec:PROGRAM or short")

// fromScript is FromScript for one condition, without its brackets.
func fromScript(cond string) (Cond, error) {
	name, not := strings.CutPrefix(cond, "!")
	bang := ""
	if not {
		bang = "!"
	}
	tool, exec := strings.CutPrefix(name, "exec:")
	switch {
	case exec && not && plainValue.MatchString(tool):
		return NoTool(tool), nil
	case cond == kindShort:
		return Short(), nil
	case slices.Contains([]string{linux, "darwin", "windows", "freebsd", "netbsd", "openbsd"}, name):
		return one(kindOS, bang+name), nil
	case slices.Contains([]string{"amd64", "arm64"}, name):
		return one(kindArch, bang+name), nil
	}
	return Cond{}, fmt.Errorf("[%s] %w", cond, errScript)
}
