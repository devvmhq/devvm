---
title: devvm stop
explainer: "Stop this folder's VM, or the VMs you name"
---

Stop this folder's VM, or the VMs you name

## Synopsis

Stop this folder's VM and its proxy, or each VM you name from any folder, by its name or ssh alias, its folder's path or its folder's name, as devvm ls lists them. --all stops every VM that runs. devvm, devvm restart or a command that needs the VM running starts it again.

```text
devvm stop [VM...] [flags]
```

## Examples

```text
  devvm stop                 # stop this folder's VM
  devvm stop devvm-web       # stop a VM from any folder, by its ssh alias
  devvm stop ~/code/web api  # stop two VMs, by a folder's path and a folder's name
  devvm stop --all           # stop every VM that runs
```

## Options

```text
      --all      stop every VM that runs
  -h, --help     help for stop
      --here     use this folder's own VM, never that of a folder it's inside
      --parent   use the VM of the nearest folder this one is inside, even across a git repo of its own
```

## Options inherited from parent commands

```text
      --no-input   never ask, and fail where devvm would ask, naming the flag that answers it
  -v, --verbose    show the output of the commands devvm runs instead of a status line
```

## Docs

[The docs page for devvm stop](../using/vms.md#restarting-and-stopping) explains it in full.

## See also

- [devvm](devvm.md): Open a shell in this folder's VM, creating it first
