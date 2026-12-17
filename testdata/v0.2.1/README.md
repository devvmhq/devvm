# devvm 0.2.1's state

This folder holds the state that devvm 0.2.1 left, made by 0.2.1 itself, so that the tests can check that today's devvm still reads it and upgrades it correctly. It is frozen. Never regenerate it from a newer devvm, and never edit its files. 0.2.1 is the first release on the slim layout, so its VMs share one read-only base that 0.2.1 downloaded from devvm's published base, boot that base's kernel bundle, and each keep only what they write.

`generate.sh` made it. The script checks out the `v0.2.1` tag in a temporary folder, sets the build's version to `0.2.1` as GoReleaser does, and runs `generate.txtar` with that version's own CLI test harness, which gives it a sandbox, the stubs and a test build. The run points the test build at `github.com/devvmhq/base`, so base is the published base a release downloads, checked with the release's base keys, and the script needs the network. The script then copies what the run left into a folder named for the system it ran on: `darwin/` was made on an arm64 Mac and `linux/` on x86_64 Fedora. Each folder has these:

- `data/` and `config/`: devvm's data and config folders, without the run logs. They hold four VMs' states and run folders, `settings.json` with every feature chosen and `config.toml`, a layer of the user's own, the agent store with every agent 0.2.1 knows and their logins, the definition of a secret of the user's own, the shared tools' records, the ssh config and both layout `version` files. In `data/devvm/images/` they hold base's record, which says which published base it was downloaded from, the layer foo's record, the kernel bundle and its record, the current kernel's pin `kernel.json`, the snapshot's pin, the snapshot store, and `published.json`, the published index 0.2.1 accepted. Their `ubuntu.json` and `ubuntu/` are the pin and a 36-byte stand-in of the harness's own cloud image, which the layer's build pinned, so a user's state that downloaded base may lack them. On Linux they also hold the github secret's and stripe's files, which a Mac keeps in the Keychain.
- `lima/` and `stub/state.json`: the stubs' record of the VMs, so today's stubs know them, and on a Mac the stub Keychain's items. `lima/` holds each slim VM's root and modules disks, which on Linux are qcow2 overlays of base's root and the bundle's modules, and on Linux each VM's disk is an overlay too, naming its image's disk. The VM's own files are left out, because the `--clone` VM's clone has a `.git` folder, which git can't keep in this repo.
- `big`: the published base's root and template, the kernel bundle's files, the snapshot store's package lists and the VMs' copies of them are hundreds of MB, so the run cut each file in `data/` and `lima/` over 64 KiB, but the run logs, to its first 4 KiB, which keeps each disk's and kernel's header, and `big` lists each one's size and SHA-256 before the cut.
- `json/`: what 0.2.1's `--json` printed for each command that has it.
- `root`: the sandbox's folder, as given and physical, which `fixture` in the CLI tests replaces.
- `modes`: each file's and folder's mode, which git doesn't keep. Git doesn't keep empty folders either, so the three empty ones 0.2.1 left, its run folder's `build-ports` and `builds` and the images' `.downloads`, are listed there but missing, and devvm makes them when it needs them.

The VMs are these, all stopped, all slim:

| VM | What it has |
| --- | --- |
| app | a git repo, node, Claude Code, Codex and Cursor's CLI, the allowlist tier with transparent mode off and a rule by method, ports 3000 and 8080, `.git` protection on (watched on Linux), the github secret and stripe, a secret of the user's own, a link to db, the group backend |
| db | the allowlist tier, port 5432 published, the group backend |
| web | `--clone`, the open tier, go, Claude Code, opencode and pi |
| scratch | the layer foo, built on base, the none tier, `.git` protection off, Claude Code, devvm's own SSH agent, set after its last start |

On a Mac each VM records its folder's volume, and on Linux every VM's project folder has the cache mode none, which 0.2.1 gives each new VM there. Each VM records the kernel bundle it booted and the SHA-256 of base's root it was made on. The shared tools' lock records the shared tools' `mise.toml` it was resolved from and the mise that resolved it.

Every token and login in it is a fake, such as `ghp_testfakev021` and `sk_test_fakev021`, and each VM's CA keys were made for the run.

To make a system's folder again, which only ever replaces it with the same version's state, run `testdata/v0.2.1/generate.sh` from the repo on that system.
