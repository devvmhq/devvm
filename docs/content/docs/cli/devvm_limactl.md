---
title: devvm limactl
explainer: "Run Lima's limactl for debugging, on devvm's own Lima home"
---

Run Lima's limactl for debugging, on devvm's own Lima home

## Synopsis

Run limactl with ARGS on devvm's own Lima home, where the lima backend's VMs and images live, passing on every argument, --help included. On Linux a VM started this way runs unconfined, whatever its tier, so start VMs with devvm. On macOS it refuses start and any command with --start, stop, restart, factory-reset, delete --force and the commands devvm hasn't checked, plugins included, which could signal what a VM's own files name: use devvm stop, devvm restart and devvm rm.

```text
devvm limactl [ARGS...]
```

## Examples

```text
  devvm limactl list                                # list the lima backend's VMs and images
  devvm limactl shell devvm-website-71a99b1076d92c  # open a shell in a running VM through Lima
```

## Options inherited from parent commands

```text
      --no-input   never ask, and fail where devvm would ask, naming the flag that answers it
  -v, --verbose    show the output of the commands devvm runs instead of a status line
```

## Docs

[The docs page for devvm limactl](../backends/lima.md#running-limactl) explains it in full.

## See also

- [devvm](devvm.md): Open a shell in this folder's VM, creating it first
