---
title: Customizing images
explainer: Add your own layers and choose the features enabled in your VMs
weight: 7
---

You customize images with your own layers, which add what a project needs, and by choosing which features, devvm's optional extras for your shell, are enabled in your VMs. Your layers live in `~/.config/devvm` (`$XDG_CONFIG_HOME/devvm`), not next to devvm's binary, so upgrading devvm keeps them. To give every new VM something of your own, write it as a layer and make it one of the layers new VMs get ([extras of your own](#extras-of-your-own)).

## Your own layers

```sh
devvm layer new mailpit    # writes ~/.config/devvm/layers/mailpit.sh and mailpit.policy
$EDITOR ~/.config/devvm/layers/mailpit.sh
devvm --layers mailpit     # a new VM with your layer; or devvm build mailpit
```

When you customize a new VM, its list also shows your layers under Layers, so you can choose `mailpit` there instead of giving `--layers` ([what a new VM gets](images.md#what-a-new-vm-gets)). To give every new VM your layer, choose it with `devvm setup --layers mailpit`, or add it to the `layers` key in `config.toml` ([layers for new VMs](settings.md#layers-for-new-vms)). When you delete a layer's script that you chose there, new VMs are made without it, and devvm warns you.

A [layer](images.md#layers) is a script, `~/.config/devvm/layers/<name>.sh`, that bash runs once as the VM's user, who has sudo, in an image on top of its parent. `devvm layer new NAME` writes a starter script, and also `NAME.policy` next to it unless that file exists. It refuses to overwrite a script that exists.

- **Names** are made of lowercase letters, digits and dashes, and start with a letter or digit. A name can't be `base`, a [built-in layer's](images.md#built-in-layers) name (`desktop`, `docker` or `nix`) or a shared tool's name (`node`, `claude` and so on). A command's name, such as `log`, is fine, because devvm takes layers only through `--layers`, the list and image names.
- Built-in layers go in the same image names as yours, bottom first, as in `devvm --layers docker,mailpit`, which makes the image `docker+mailpit`.
- Put interactive shell setup in `~/.bashrc.d/<name>.sh`, which every VM's `~/.bashrc` reads, and PATH changes in `~/.profile`.
- Download files with `devvm-fetch URL SHA256 OUT`, which `base` installs. It tries a download that was cut or stalled again from where it stopped, and it fails when the file's checksum doesn't match. When the script holds the checksum itself, as the example below does, devvm keeps a copy of the file, and the layer's next build doesn't download it again ([building](../internals/images.md#building)).
- devvm runs a line of its own in place of your script's `#!` line, which gives it `$devvm_arch`, the VM's architecture as `arm64` or `amd64`, `$devvm_libc`, which is `musl` on Alpine and `gnu` elsewhere, and `devvm_sha TOOL`, which prints the checksum you pinned for this VM, as the [example](#example-mailpit) shows. Names that start with `devvm_` are devvm's, and one your script sets is your script's from then on. Bash's errors give your file's own line numbers, or one more without a `#!` line ([the prelude](../internals/images.md#the-scripts-prelude)).
- `NAME.policy` lists the hosts that VMs with the layer can reach on the [allowlist tier](../safety/network.md#allowlists), one rule per line.
- A layer can be a link to a script elsewhere, such as in a dotfiles repo, unless the link leads into a VM's project folder or through a link there. devvm refuses such a layer, because that VM could change which file of yours goes into the build, so copy the script instead. For the same reason, devvm refuses all your layers while you have a VM made with `--unsafe-folder` whose project folder holds the layers folder.
- Editing the script rebuilds its image, and the ones built on it, the next time they're used ([rebuilding](images.md#rebuilding)).
- A layer's script changes the VM's disk, so `devvm layer add mailpit` gives a VM you have the layer by making the VM again, keeping its home folder and settings ([adding layers to a VM](images.md#adding-layers-to-a-vm)), and `devvm layer rm mailpit` takes it out again in the same way ([taking layers out of a VM](images.md#taking-layers-out-of-a-vm)).

To edit layers with an agent in a VM, keep them in a repo of their own and copy them in, because devvm refuses a VM for a folder inside `~/.config/devvm` ([details](../internals/security.md#only-the-project-folder)).

### Example: mailpit

This layer installs [Mailpit](https://mailpit.axllent.org/), which catches the emails your app sends while you develop it, and starts it with the VM. Point your app's SMTP settings at `localhost:1025`, and read the emails at `localhost:8025` in your browser, because devvm [forwards](ports-size.md#ports) both ports to your machine. Put these lines in `~/.config/devvm/layers/mailpit.sh`, below the starter's `set -euo pipefail`:

```bash
mailpit_version=1.32.0
mailpit_sha256_amd64=4b5993c978e8604c70d43927e2ad103b311bba3b1822fa0cf1d4ee4ec890a93c
mailpit_sha256_arm64=e1e45d1dc72bd497fb262a1e4100178eee057c42c5fc36d143eb8621769e1137

devvm-fetch "https://github.com/axllent/mailpit/releases/download/v$mailpit_version/mailpit-linux-$devvm_arch.tar.gz" \
  "$(devvm_sha mailpit)" /tmp/mailpit.tar.gz
sudo tar -xzf /tmp/mailpit.tar.gz -C /usr/local/bin mailpit
rm /tmp/mailpit.tar.gz

printf '%s\n' '[Unit]' 'Description=Mailpit' '[Service]' 'ExecStart=/usr/local/bin/mailpit' \
  'DynamicUser=yes' '[Install]' 'WantedBy=multi-user.target' |
  sudo tee /etc/systemd/system/mailpit.service >/dev/null
sudo systemctl enable --now mailpit
```

The version and each download's SHA-256 sit at the top, so `devvm-fetch` refuses a download that doesn't match. `$devvm_arch` names the VM's build in the address, and `devvm_sha mailpit` picks the matching pin, `mailpit_sha256_arm64` or `mailpit_sha256_amd64`, or names the pin the script lacks, so the download fails. On Alpine, it takes `mailpit_sha256_arm64_musl` instead when you pin one, for a tool with a separate musl build. To update Mailpit, change all three and rebuild the image. The downloads come from GitHub's releases, which `base`'s allowlist has, so `mailpit.policy` can stay empty. On a base made `--from` an Alpine container image, start it with OpenRC (`rc-update`, `rc-service`) instead of systemd.

### Kernel features a layer needs

```bash
# devvm-kernel: CONFIG_WIREGUARD CONFIG_IP_VS
```

A layer on the slim base runs on devvm's kernel, which every VM on that base boots ([kernel updates](images.md#kernel-updates)), so a layer that needs a kernel feature declares it on a line of its own, as above, with each option's `CONFIG_` name, at most 64 of them. Before devvm builds the layer, it checks each option against the current kernel, so a feature the kernel lacks fails before anything builds. When one is a module that only Ubuntu's full set of modules has, devvm builds that set, and every VM made from the layer boots with it ([kernel modules](images.md#kernel-modules)). The line is part of the script, so a change to it rebuilds the layer. devvm refuses these:

- a `# devvm-kernel:` line that names no option, or anything but options, named by its number;
- an option the kernel doesn't build, as a module or built in, named with the layer and the kernel;
- a layer whose build leaves kernel modules or a kernel package in its image, such as a DKMS module or a `linux-headers-*` package, because VMs made from it boot devvm's kernel, not the build's. Install those in the project's VM instead, where DKMS builds its modules for the VM's own kernel.

A layer on a `--from` base keeps the kernel of its own disk, and devvm doesn't read the line there.

### What a layer can't keep

```sh
devvm build mailpit   # names what it can't keep, and where
```

On the slim base, a layer is a read-only image of the files its script made or changed, which every VM with the layer shares ([slim layers](../internals/images.md#slim-layers)). Most of what a script does is kept, but these aren't:

- **Files you lock with `chattr +i` or `+a`** fail the build, which names each one, because a read-only image can't hold the flag. Lock the file in the project's VM instead.
- **Logs and temporary files** in `/var/log`, `/tmp` and `/var/tmp` stay out. The folders in `/var/log` are kept, so services that write there start.
- **Agents' folders and ssh keys** in the home folder, such as `~/.claude` and `~/.ssh`, stay out, because they can hold logins. The build log names each one the script made.
- **A file you delete from the home folder** comes back in the VM, as each VM makes its home folder again.
- **Another container tool's storage,** such as Podman's images, fails the build. Docker's images, containers and volumes are kept, and each new VM gets a copy of them on its own disk, so [its disk needs room for them](ports-size.md#size-and-ports).

An image can have at most 16 layers, so join the scripts of small layers when you need more. A layer on a `--from` base is a whole disk instead, so it keeps all of these and has no such limit.

## Base image features

Features are devvm's optional extras for your shell, which you enable or disable in your VMs and can change at any time.

| Feature | What it adds |
| --- | --- |
| `omb` | [oh-my-bash](https://ohmybash.github.io/): a themed prompt, completions and aliases, with auto-update off |
| `fzf` | fuzzy Ctrl-R history and Ctrl-T file search |
| `cli-tools` | bat, fd, eza, zoxide (`z`), btop, tree, tldr, which downloads its pages from GitHub the first time you use it in a VM, so the VM's [tier](../safety/network.md#network-tiers) must reach GitHub then, and shows them offline from then on. Run `tldr --update` for newer pages, or if the first download failed, once the VM can reach GitHub |

The desktop that [`devvm desktop`](desktop.md) opens isn't a feature but a [built-in layer](images.md#built-in-layers), `desktop`, so only the VMs you choose it for get it.

### Choosing features

```sh
devvm setup                     # asks again, starting from the current choice
devvm setup --features fzf,omb  # enables only fzf and oh-my-bash, without asking
devvm setup --features none     # disables every feature, without asking
```

Each VM picks up a new choice at its next launch.

- **On the first run,** devvm asks which features to enable in your VMs, after the size and coding agents that new VMs get and before the folder's new VM's summary, and devvm build and devvm rebuild ask too until they're chosen. The list starts with every feature chosen, and you choose in it as in [any of devvm's lists](images.md#choosing-in-a-list). Without a terminal, devvm chooses every feature, and it prints and saves the choice.
- **In a terminal,** `devvm setup` asks for the features among its other questions, which [devvm setup](settings.md#devvm-setup) lists in order, and `--features` asks for none of the others. Without a terminal, `devvm setup` keeps the choice.
- **By hand,** `features` in [`config.toml`](settings.md#configtoml), such as `features = ["fzf", "omb"]`, wins over what `devvm setup` saved, and then `devvm setup --features` refuses to change it and devvm doesn't ask. `features = []` disables every feature, and devvm warns of a name there that isn't a feature.
- **What devvm refuses:** a name that isn't a feature, and an empty `--features ''`, and then nothing changes.
- **oh-my-bash's settings,** such as its theme (`OSH_THEME`), are in `~/.bashrc.omb`, which `devvm update` replaces with base's, as it does `~/.bashrc` and `~/.bashrc.system`, so set them again after an update. Put shell settings of your own in a file of yours in `~/.bashrc.d`, which `devvm update` keeps.
- **A VM made by an older devvm** follows the choice of `omb` from its next launch, when devvm replaces its `~/.bashrc`, unless [you changed that file](#a-bashrc-you-changed). It follows the other features once [`devvm update`](images.md#outdated-vms) has moved it.
- **A `--from` base** is built with the features chosen, so a new choice rebuilds it the next time it's used, and `devvm setup` says so. Its VMs get a feature you enable once [`devvm update`](images.md#outdated-vms) moves them, and [`devvm gc`](images.md#cleaning-up) then deletes the old images.

How it works is in [features in VMs](../internals/images.md#features-in-vms).

### A `~/.bashrc` you changed

In a VM that an older devvm made, devvm replaces `~/.bashrc` only when it's exactly as devvm wrote it. It leaves one you changed as it is and says so once, and oh-my-bash in that VM then stays as it is, whichever features you choose. It does the same when the VM already has a `~/.bashrc.omb` or `~/.bashrc.system` of yours. To have oh-my-bash follow your choice, move your file in the VM, then run `devvm` in the project folder again:

```sh
# moves ~/.bashrc to ~/.bashrc.omb when it loads oh-my-bash, else to ~/.bashrc.system
to=~/.bashrc.system
if grep -qs '^export OSH=' ~/.bashrc; then to=~/.bashrc.omb; fi
if [ -f ~/.bashrc ] && [ -z "$(ls -d "$to" "$to.bak" 2>/dev/null)" ]; then
  # then takes out the line that loads ~/.bashrc.d, which the new ~/.bashrc has
  mv ~/.bashrc "$to" && sed -i.bak '/^for f in ~\/\.bashrc\.d\/\*\.sh;/d' "$to"
else
  echo "nothing moved: look at ~/.bashrc, $to and $to.bak"
fi
```

The launch writes a new `~/.bashrc`, which reads `~/.bashrc.omb` while `omb` is enabled and `~/.bashrc.system` while it isn't. Your file as it was stays beside them, with `.bak` after its new name.

- **When nothing moves** because a file of yours has one of those names already, give that file another name first and run the commands again.
- **What lasts:** `devvm update` replaces all three files with the new image's, so put the lines you want to keep in a file of yours in `~/.bashrc.d`, which it keeps and which runs whether `omb` is enabled or not.

### Extras of your own

Base's features are the ones in the table above, and devvm ships all of them. To give every new VM an extra of your own, such as your shell setup or a tool you always use, write it as a [layer of your own](#your-own-layers) and choose it as one of the layers new VMs get:

```sh
devvm layer new dotfiles           # writes ~/.config/devvm/layers/dotfiles.sh
$EDITOR ~/.config/devvm/layers/dotfiles.sh
devvm setup --layers dotfiles      # every new VM gets it
```

A new VM's summary then shows `dotfiles`, and when you customize the VM, its list shows `dotfiles` under Layers, already chosen because devvm setup chose it, so you can leave it out of that VM ([layers for new VMs](settings.md#layers-for-new-vms)). A layer is an image built on top of base, so the images that have it are named with it, such as `dotfiles` or `docker+dotfiles`, and editing its script rebuilds only those images, never base.
