---
title: Releases
explainer: What changed in each release, and what to do about it
weight: 25
---

Each release's page tells the full story of every change and what to do when you upgrade.

- [0.2.3](0.2.3.md): the first VM starts on a Mac where devvm had never started one, and VMs start on a Mac with Homebrew's QEMU or OpenSSH, where 0.2.2 failed.
- [0.2.2](0.2.2.md): any choice of features downloads devvm's published base instead of building base on this machine, and a new VM gets a 20 GiB disk, where it got 100 GiB, unless you set its size. It needs Lima 2.3 or newer.
- [0.2.1](0.2.1.md): new VMs share one read-only base of about 380 MB and boot Ubuntu's own kernel, and `devvm update` moves the VMs you have to that layout. It's the first release since 0.1.0, with Cursor, pi, transparent mode and many hardening fixes.
