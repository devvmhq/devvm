---
title: Releases
explainer: What changed in each release, and what to do about it
weight: 25
---

Each release has a page here with the full story of every change it makes: what was wrong or missing, how it showed, how devvm now works, and what you do about it. The changelog on GitHub, which is each release's notes, keeps one or two sentences for each change, with a link to its section here, its issue and the commit that made it.

- [0.2.2](0.2.2.md): every change since 0.2.1. Any choice of features downloads devvm's published base, and a new choice reaches your VMs at their next launch. On macOS, a VM's connections through its proxy no longer end the moment they open, and a host whose first address never answers no longer holds them for 15 seconds. `devvm build --from` converts a large image that only Docker has, and a VM's ports are forwarded when devvm's data folder has a long path. devvm upgrade and the release check no longer offer a release before it's published, and a new VM's disk below 100 GiB, a launch on a downloaded base and the download's size each get an accurate message.
- [0.2.2](0.2.2.md): every change since 0.2.1, not released yet. It has `devvm stop` and `devvm rm` for a VM named from any folder, and `devvm stop --all`.
- [0.2.2](0.2.2.md): every change since 0.2.1, not released yet. It has `devvm stop`, `devvm rm`, `devvm restart`, `devvm code` and devvm's other bare verbs for a VM named from any folder, and `devvm stop --all`.
- [0.2.1](0.2.1.md): every change since 0.1.0. It has the slim layout, one shared read-only root and Ubuntu's own kernel for new VMs, with `devvm update` moving the VMs you have to it, and kernel updates. From 0.1.1's release candidates, it has Cursor and pi, `devvm paste`, transparent mode, rules by method and path, your own secrets, a `--clone` that copies your repo as it is, and `.git` protection on Linux. From 0.2.0-rc.1, it has VMs' ssh on ports that browsers refuse, the proxy split into two processes with a sandbox around the one that reads the VM's network, Claude Code's plugins and MCP servers' logins in a VM, project folders after your Mac restarts, status lines for slow steps, and many hardening fixes.

These are the one part of the docs that describes what changed. Every other page describes how devvm works now.
