---
title: Contributing
explainer: Build devvm, run its tests and follow its rules
weight: 100
---

The rules for working in the repo, for people and coding agents alike, are in [AGENTS.md](https://github.com/devvmhq/devvm/blob/main/AGENTS.md). The [codebase-standards skill](https://github.com/devvmhq/devvm/blob/main/.agents/skills/codebase-standards/SKILL.md) turns what reviews of devvm's code kept finding into a short checklist for a commit and a review, says how new code matches the code already there, and lists what guards each rule. Why devvm is built the way it is, what was tried and dropped, and what's still open are in the [design notes](design.md), with each emulation's threat check and the tests that prove it.

## Building from source

devvm is built with Go, pinned in `mise.toml`. With [mise](https://mise.jdx.dev) installed:

```sh
mise install
mise exec -- go build -o devvm ./cmd/devvm
./devvm --help
```

The binary has devvm's own files (`assets/`) built in, so it runs from anywhere: link to it from your `PATH`, or copy it there.

```sh
ln -s "$PWD/devvm" ~/.local/bin/devvm
```

After editing anything in `assets/`, build again before a manual run: a binary keeps the files it was built with.

## Tools and tasks

mise installs every tool at the version pinned in `mise.toml`, checked against `mise.lock`:

| Tool | Used for |
| --- | --- |
| go | building and testing |
| golangci-lint | Go linters and formatters (`.golangci.yml`) |
| gotestsum | running the tests |
| govulncheck | checking dependencies for known vulnerabilities |
| nilaway | finding where a nil value may be dereferenced |
| goreleaser | release builds, which run in their container with the GoReleaser download that `mise.lock` pins ([Reproducible releases](maintaining.md#reproducible-releases)) |
| hugo | the docs site |
| vale, markdownlint-cli2, lychee | linting the docs |
| node | running markdownlint-cli2, and drawing the docs site's diagrams with pele, which `docs/package.json` pins ([diagrams](docs.md#writing-docs)) |
| shellcheck | linting shell scripts |
| actionlint, zizmor | linting the GitHub workflows, and checking them for security problems |
| minisign | signing releases |

Run the tasks with `mise run <task>`:

| Task | Does |
| --- | --- |
| `fmt` | formats Go code |
| `lint` | runs `lint:code` and `lint:docs` |
| `lint:code` | runs golangci-lint, shellcheck, actionlint and zizmor |
| `lint:docs` | draws the diagrams (`docs:diagrams`), runs the docs linters, the message link check, the command line check and the user pages' prose check, and builds the site, which fails on any warning |
| `test` | runs the tests, shuffled, with the race detector, but for `assets`'s ([the stop cases' shards](tests.md#the-stop-cases-shards)), then checks their [skips](tests.md#skips), the [removed tests](tests.md#removed-tests), on a Linux branch [the changed tests again](tests.md#the-changed-tests-stress-run), and each package's coverage against its [baseline](tests.md#coverage) |
| `coverage` | runs the tests, then raises each package's coverage baseline to what they reach (`scripts/test.sh --raise`) |
| `vuln` | runs govulncheck on the code as built for Linux and as built for macOS |
| `nilaway` | reports where a nil value may be dereferenced in devvm's own code, not the tests', and the findings that `testdata/nilaway-baseline.txt` hasn't triaged ([Nil checks](#nil-checks)) |
| `nilaway:linux` | runs `nilaway` on the code as built for Linux, as CI's job does, from any system, and must pass before a push to `main` |
| `deadcode` | lists functions nothing calls outside the tests: only `backendtest`'s, `stubtest`'s, `upgradetest`'s, `msg.IDOf`, `msg.NamesOf`, `msg.Recorder` and `msg.Fake`, which the tests use, and anything else it lists gets a caller or goes |
| `cli-docs` | generates the CLI reference |
| `docs:diagrams` | installs pele with `npm ci` and draws the docs site's diagrams, which every build of the site needs first. mise skips it when no page, the script or pele's pins changed, and it reinstalls pele only when the lock changed and draws only the diagrams that changed ([diagrams](docs.md#writing-docs)) |
| `docs` | generates the CLI reference and draws the diagrams, then serves the docs site |
| `e2e` | runs the end-to-end tests against real VMs |

`mise run test` needs a C compiler for the race detector: Xcode Command Line Tools on macOS, gcc on Linux. It gives each package 30 minutes rather than go test's 10, because the CLI tests run the built binary against many stubs and take far longer on a busy machine, and `assets` an hour, because on Linux its [stop cases](tests.md#the-stop-cases-shards) take more than 30 minutes on 8 slow cores. Both test tasks run `scripts/test.sh`, which gives the tests a throwaway `HOME`. They compare your checkout with a base, so they need the repository's whole history and a local `main` ([Where the range checks run](tests.md#where-the-range-checks-run)).

Before and after every change, `mise run fmt && mise run lint && mise run test` must pass. Before a push to `main`, `mise run nilaway:linux` must pass as well, because CI's `nilaway` job only warns, so a new finding hides in a green run ([Nil checks](#nil-checks)).

CI runs `lint` and `test` on macOS and Linux, and `vuln` and `nilaway` in jobs of their own. Its `carry` jobs each run one shard of the cases that stop the carry, its matrix and a slim VM's boot before each command, which `test` skips there, and its `carry-shards` job checks that each case ran in exactly one of them ([the stop cases' shards](tests.md#the-stop-cases-shards)). Its `e2e` job runs the end-to-end tests' `project` section on real VMs ([On GitHub](tests.md#on-github)). Its `nocgo` job runs `internal/landlock`'s and `internal/proxy`'s tests on Linux with `CGO_ENABLED=0`, as devvm ships. The test tasks turn cgo on for the race detector, and with cgo the proxy's child can't confine every thread of itself (`syscall.AllThreadsSyscall`), so only that job runs a child under Landlock and the seccomp filter. Its `repro` job builds the release twice, under podman and under Docker, and checks that both builds made the same bytes and that every archive's files are root's ([Reproducible releases](maintaining.md#reproducible-releases)). A weekly workflow also scans `main` and the binaries of the latest releases ([Known vulnerabilities](maintaining.md#known-vulnerabilities)). A change that touches only the docs and Markdown files skips them: the Docs workflow runs `lint:docs` and builds the site instead, and on every push to `main` it deploys next.devvm.dev ([the docs sites](maintaining.md#the-docs-sites)).

### Nil checks

```sh
mise run nilaway   # where a nil value may reach a dereference in devvm's code, and which findings are new
```

nilaway follows nil values across functions and packages and reports each place one may be dereferenced: a field read, a method call, an index or a slice. It reads only the packages under `github.com/devvmhq/devvm`, and it leaves out the tests and their helpers, `internal/stubtest` and `internal/backend/backendtest`, because a nil panic there fails a test. It checks the code as built for the system it runs on, so the files that build only for macOS or only for Linux need a run on each.

Its findings include false positives, so the ones already triaged as false positives are in `testdata/nilaway-baseline.txt`. `scripts/nilaway.sh`, which the task runs, prints every finding and then the ones the baseline doesn't have. A finding's key in the baseline is its file and its trace without line or column numbers, so moving code doesn't make a triaged finding new. The baseline has a line for each finding, so when two findings share a key, such as two unchecked `os.Stat` results in one file, the key is there twice, and a third finding with that key is new.

The script exits with status 3 when there's a new finding. It exits with status 1 when nilaway can't run, when nilaway's output has a finding the script can't read, and when a baseline line is stale or isn't a group and a key, so a change in nilaway's output can't leave the check comparing nothing. `TestNilawayBaseline` in `internal/structure` checks each of these with a stand-in nilaway.

The task isn't part of `lint`, and it never fails CI. When there's a new finding, CI's `nilaway` job warns on the run and lists the new and stale findings, then every finding, in the run's summary. The job fails when the script exits with status 1, and even then it blocks nothing.

A warning in a green run is easy to miss, and a finding's key is its code path, so code that only moved can read as new. So before a push to `main`, `mise run nilaway:linux` must pass. It runs the same script with `GOOS=linux`, so nilaway checks the code as built for Linux, as CI's job does, even on a Mac, and it also checks the files that build only for Linux. A new finding or a stale baseline line fails it, and gets a fix or a baseline change before the push.

Each finding starts with the place a nil value is dereferenced and then traces where it came from, one line for each step. A new finding that is a real bug gets a fix and a test that would have panicked without it. A false positive goes into the baseline as the key the script prints after `new:`, one line for each time it's printed, with one of the baseline's groups in front:

- `checked`: a value used only once its error was checked, in a way nilaway doesn't follow, such as `err == nil && fi.Mode()`.
- `bounds`: a slice indexed only within its length or sliced where nil is safe, or a variadic parameter that every caller passes.
- `mapkey`: a map read with a key taken from the same map, or after its `ok`.
- `nilsafe`: a method that checks for a nil receiver itself, or values that are always set together.

The script lists the baseline's lines that match no finding any more after `stale:`, and you remove one line for each.

## Go lint rules

golangci-lint enforces most of the [Go conventions](#go-conventions) in `.golangci.yml`:

| Rule | Enforces |
| --- | --- |
| forbidigo | only `internal/ui` prints (`fmt.Print*`, `os.Stdout`, `os.Stderr`); only `cmd/devvm` calls `os.Exit`; only `internal/ui` and `cmd/devvm` make a context (`context.Background`, `context.TODO`), every other function takes its caller's; only `internal/platform` reads the host's CPUs, memory and free space, which the rest reads through `platform.Host`; only `internal/cli` calls `testbuild.On`; only `internal/daemon` and `internal/platform` signal a process by its pid (`os.FindProcess`, `syscall.Kill`, `unix.Kill`, `os.Process`'s `Kill` and `Signal`); only `internal/fetch` makes an HTTP client or a transport (`http.Client`, `http.DefaultClient`, `http.Transport`, `http.DefaultTransport`, `http.Get` and the like), which the rest names as `fetch.Client`; nothing calls `os.UserHomeDir`, because the home folder is `paths.Dirs.Home`; only `internal/state` calls `os.WriteFile` or `os.Create` or opens a file with `os.O_TRUNC`, and the rest writes a file whole through `state.WriteFile`, or `state.WriteFileMode` for a mode other than 600; nothing but `daemon.Ready` changes devvm's own environment (`os.Setenv`, `os.Unsetenv`, `os.Clearenv` and `syscall`'s), and a command gets its own through its `Env`; only the code that must use a secret's value calls `redact.Secret`'s `Reveal`, each call with a `nolint` saying why ([Secrets in the code](structure.md#secrets-in-the-code)); only `internal/safefile` reads a file a VM can write or swap, in every package but the co-signer, the test stubs, the build tools and the repo's own checks, and every other open has a `nolint` saying why and its function in the structure test's `rawOpens` ([the checks on owners](structure.md#the-checks-on-owners)). The opens below the standard library, `syscall.Open`, `unix.Open`, `Openat`, `Openat2` and `OpenTree`, are outside the rule, each an owner's that can't wait on a FIFO, and so is `internal/ubuntu`'s `file://` transport, `http.Dir("/")`, which only `DEVVM_UBUNTU_URL` reaches: a new one is the review's to judge |
| depguard | the allowed modules, which are cobra, pflag, cobra's `doc` package for the CLI reference, go-i18n, BurntSushi's toml, `golang.org/x/text`, `x/term` and `x/sys`, and only the `blake2b` package of `x/crypto`, for minisign's prehashed signatures; the tests may also use go-internal. Nothing imports a module that cobra's `doc` package uses but isn't on the list. `internal/proxy`, `internal/daemon`, `internal/safefile`, `internal/vmname` and `internal/redact` use only the standard library and each other, and their tests may use `internal/leaktest`, `internal/memnet`, `internal/exectest` and `internal/skiptest`, which use only the standard library too. `internal/minisign` uses only the standard library and `blake2b`, and its tests its own `minisigntest`. `internal/testcheck`, the repo's own checks, uses only the standard library and `internal/skiptest`, and its tests `internal/leaktest` too |
| nolintlint | every `//nolint` names its linters and says why, and is still needed |
| reassign | no package reassigns another package's variables, tests included |
| revive | at most 100 statements or 160 lines a function (`function-length`), and a cognitive complexity of 75 (`cognitive-complexity`) |
| govet | besides its defaults, `nilness` (a nil pointer dereferenced, or a nil check that is always true or always false), `unusedwrite` (a field written to a copy of a struct that nothing reads again), `hostport` (an address built as `host + ":" + port`, which breaks on IPv6, where `net.JoinHostPort` belongs) and `waitgroup` (`WaitGroup.Add` called inside the goroutine it counts) |
| nilnesserr | a function that checks an error and then returns a different error that is always nil, which reports success for a failure |
| durationcheck | two `time.Duration` values multiplied together, which gives nanoseconds squared instead of a duration |
| canonicalheader | an HTTP header named other than its canonical form, such as `WWW-Authenticate` or `X-Request-ID` |
| errchkjson | a JSON encoding's error is checked when the value could fail to encode (it holds an `any`, a float, a channel or a custom marshaler), and dropped as `_` when errchkjson proves it can't fail, so a value that changes type gets its check back. It also reports a struct with no exported fields, which encodes as `{}`. The tests may drop the error of a value they built or decoded themselves |
| forcetypeassert | a type assertion without its `ok`, which panics on any other type. The tests are exempt, because a panic there fails the run and names the line |
| contextcheck | a function given a context that calls one making a context of its own, instead of passing its caller's along |
| gochecksumtype | a type switch on a sum type names every type in it, even when the switch has a `default` |

forbidigo's rules on printing, `os.Exit` and a fresh context leave out the programs of their own that aren't devvm: the co-signer's `cmd/devvm-cosign`, the base builder's `cmd/devvm-basebuild`, and `internal/testcheck/main.go`, the repo's own checks, which `scripts/` and CI run ([Which jobs a change runs](tests.md#which-jobs-a-change-runs)). Each exits with its status and makes its run's context, and testcheck prints its answer to stdout and what went wrong to stderr. The exclusion names testcheck's one file, so the rest of the package passes its writers along, as devvm's packages do.

A function passes its caller's context along, even to work that must outlive it. Work that many requests share, such as a lookup whose value is cached for all of them, uses `context.WithTimeout(context.WithoutCancel(ctx), …)`, which keeps the caller's values and drops its cancel, so no one request's end stops it. A fresh context is the exception, for code with no caller's context to take, such as a cleanup that outlives a canceled run or the proxy's own start, and it takes `//nolint:forbidigo // <why>`. contextcheck can't follow a request's own context through `httputil.ReverseProxy`'s `Rewrite`, and it doesn't count `context.WithoutCancel` alone as deriving one, so those few places take `//nolint:contextcheck // <why>`.

A sum type is an interface whose implementations are a closed set. It has an unexported method, so only its own package can add one, and its doc comment ends with a `//sumtype:decl` line. gochecksumtype then fails any type switch on it that leaves out one of its types, as exhaustive does for a switch on an enum's constants. The login file formats (`format` in `internal/agentlogin`) are one. A new interface with a fixed list of implementations, which code switches on by type, is declared the same way.

`testdata/lint/forbidigo.go` breaks each forbidigo rule once, and the safefile rule once for each kind of `os.Root` open its pattern names, on a line that ends in `// want forbidigo`. `mise run lint:code` lints it with forbidigo alone and fails unless forbidigo reports exactly those lines, so a rule whose pattern stops matching fails there. A new rule gets its line in the file. `./...` leaves `testdata` out, so the file never fails the lint run of the code itself.

## Go conventions

The linters above check most of these, and the structure test checks others ([the structure test](structure.md#the-structure-test)). How a command fails, prints and cleans up is in [CLI conventions](cli.md#cli-conventions).

- **One binary, no C.** devvm builds with `CGO_ENABLED=0`, which `mise.toml` and `.goreleaser.yaml` set, and only the test tasks turn cgo on, for the race detector. `internal/proxy` and `internal/daemon` build only on unix systems for now, because they use `syscall.Kill`, `Setsid` and `Flock`.
- **External tools are commands, never linked.** devvm runs `limactl`, `docker`, `security`, `git`, `chflags` and the other tools it needs as commands, and it uses the standard library where that does the job rather than shelling out. A string that goes into a shell is quoted with `shell.Quote`.
- **Code for one system goes behind build tags** in `internal/platform`, in files named `*_darwin.go`, `*_linux.go` and `*_other.go`. The exceptions are the packages that the proxy imports, which can't import `internal/platform`, so each one keeps its own few such files: `internal/safefile`'s flags, `internal/daemon`'s `spawn_*.go`, `internal/proxy`'s socketpair, `touch_*.go` and `confineself_*.go`, and `internal/landlock`, the proxy's child's confinement on Linux.
- **Test seams are fields** that a test sets, such as `Host`, `Exec`, `Runner`, `OS` and `Reporter`, and never package variables, which reassign keeps any package from setting in another. `internal/proxy`'s seams are fields of its `server`, which each test makes.
- **A new dependency needs the maintainers' yes** before it goes on depguard's list.
