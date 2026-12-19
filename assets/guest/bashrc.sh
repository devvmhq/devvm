#!/bin/bash
# The VM user's ~/.bashrc, sourced by sync.sh. Base's ~/.bashrc (base.sh) reads oh-my-bash's settings,
# ~/.bashrc.omb, or the system's own, ~/.bashrc.system, by the features on in the VM. A home that devvm
# 0.2.1 or an older one made has one file instead, oh-my-bash's or the system's. bashrc_switches turns
# that one, when it's byte for byte what devvm wrote, into base's three, and leaves any other as it is.
# Everything here runs as the VM's user, on that user's own files.

# bashrc_main: base's ~/.bashrc, byte for byte what base.sh writes.
bashrc_main() {
  cat <<'RC'
# devvm: settings from oh-my-bash while the omb feature is on in this VM, else the system's own.
devvm_omb=1
if [ -r /etc/devvm/features ]; then
  devvm_on=
  IFS= read -r devvm_on < /etc/devvm/features
  case " $devvm_on " in *" omb "*) ;; *) devvm_omb= ;; esac
  unset devvm_on
fi
if [ -n "$devvm_omb" ] && [ -r ~/.bashrc.omb ]; then
  . ~/.bashrc.omb
else
  devvm_omb=
  if [ -r ~/.bashrc.system ]; then . ~/.bashrc.system; fi
fi
# A shell that isn't interactive stops here when oh-my-bash's or the system's settings would have it
# stop, but with no settings of the system's own (Alpine's), it loads ~/.bashrc.d too.
case $- in *i*) ;; *) if [ -n "$devvm_omb" ] || [ -s ~/.bashrc.system ]; then unset devvm_omb; return; fi ;; esac
unset devvm_omb
for f in ~/.bashrc.d/*.sh; do [ -r "$f" ] && . "$f"; done
RC
}

# bashrc_ubuntu: Ubuntu 26.04's own ~/.bashrc, which a 0.2.1 base with oh-my-bash no longer has.
bashrc_ubuntu() {
  cat <<'RC'
# ~/.bashrc: executed by bash(1) for non-login shells.
# see /usr/share/doc/bash/examples/startup-files (in the package bash-doc)
# for examples

# If not running interactively, don't do anything
case $- in
    *i*) ;;
      *) return;;
esac

# don't put duplicate lines or lines starting with space in the history.
# See bash(1) for more options
HISTCONTROL=ignoreboth

# append to the history file, don't overwrite it
shopt -s histappend

# for setting history length see HISTSIZE and HISTFILESIZE in bash(1)
HISTSIZE=1000
HISTFILESIZE=2000

# check the window size after each command and, if necessary,
# update the values of LINES and COLUMNS.
shopt -s checkwinsize

# If set, the pattern "**" used in a pathname expansion context will
# match all files and zero or more directories and subdirectories.
#shopt -s globstar

# make less more friendly for non-text input files, see lesspipe(1)
[ -x /usr/bin/lesspipe ] && eval "$(SHELL=/bin/sh lesspipe)"

# set variable identifying the chroot you work in (used in the prompt below)
if [ -z "${debian_chroot:-}" ] && [ -r /etc/debian_chroot ]; then
    debian_chroot=$(cat /etc/debian_chroot)
fi

# set a fancy prompt (non-color, unless we know we "want" color)
case "$TERM" in
    xterm-color|*-256color) color_prompt=yes;;
esac

# uncomment for a colored prompt, if the terminal has the capability; turned
# off by default to not distract the user: the focus in a terminal window
# should be on the output of commands, not on the prompt
#force_color_prompt=yes

if [ -n "$force_color_prompt" ]; then
    if [ -x /usr/bin/tput ] && tput setaf 1 >&/dev/null; then
	# We have color support; assume it's compliant with Ecma-48
	# (ISO/IEC-6429). (Lack of such support is extremely rare, and such
	# a case would tend to support setf rather than setaf.)
	color_prompt=yes
    else
	color_prompt=
    fi
fi

if [ "$color_prompt" = yes ]; then
    PS1='${debian_chroot:+($debian_chroot)}\[\033[01;32m\]\u@\h\[\033[00m\]:\[\033[01;34m\]\w\[\033[00m\]\$ '
else
    PS1='${debian_chroot:+($debian_chroot)}\u@\h:\w\$ '
fi
unset color_prompt force_color_prompt

# If this is an xterm set the title to user@host:dir
case "$TERM" in
xterm*|rxvt*)
    PS1="\[\e]0;${debian_chroot:+($debian_chroot)}\u@\h: \w\a\]$PS1"
    ;;
*)
    ;;
esac

# enable color support of ls and also add handy aliases
if [ -x /usr/bin/dircolors ]; then
    test -r ~/.dircolors && eval "$(dircolors -b ~/.dircolors)" || eval "$(dircolors -b)"
    alias ls='ls --color=auto'
    #alias dir='dir --color=auto'
    #alias vdir='vdir --color=auto'

    alias grep='grep --color=auto'
    alias fgrep='fgrep --color=auto'
    alias egrep='egrep --color=auto'
fi

# colored GCC warnings and errors
#export GCC_COLORS='error=01;31:warning=01;35:note=01;36:caret=01;32:locus=01:quote=01'

# some more ls aliases
alias ll='ls -alF'
alias la='ls -A'
alias l='ls -CF'

# Add an "alert" alias for long running commands.  Use like so:
#   sleep 10; alert
alias alert='notify-send --urgency=low -i "$([ $? = 0 ] && echo terminal || echo error)" "$(history|tail -n1|sed -e '\''s/^\s*[0-9]\+\s*//;s/[;&|]\s*alert$//'\'')"'

# Alias definitions.
# You may want to put all your additions into a separate file like
# ~/.bash_aliases, instead of adding them here directly.
# See /usr/share/doc/bash-doc/examples in the bash-doc package.

if [ -f ~/.bash_aliases ]; then
    . ~/.bash_aliases
fi

# enable programmable completion features (you don't need to enable
# this, if it's already enabled in /etc/bash.bashrc and /etc/profile
# sources /etc/bash.bashrc).
if ! shopt -oq posix; then
  if [ -f /usr/share/bash-completion/bash_completion ]; then
    . /usr/share/bash-completion/bash_completion
  elif [ -f /etc/bash_completion ]; then
    . /etc/bash_completion
  fi
fi
RC
}

# bashrc_lima: what Lima adds to the end of the user's ~/.bashrc at a boot that doesn't find it there.
# It adds more on a kernel older than 5.13, which no VM of devvm 0.2.1's has: its --from bases need the
# systemd-resolved package, which Debian 11 and Ubuntu 20.04 don't have.
bashrc_lima() {
  cat <<'RC'
# Lima BEGIN
# Make sure iptables and mount.fuse3 are available
PATH="$PATH:/usr/sbin:/sbin"
export PATH
# Lima END
RC
}

# bashrc_cut FILE END: take END, a file, off the end of FILE. It returns 1 when FILE doesn't end with
# it, and 2 when it can't read or write them, as on a full disk.
bashrc_cut() {
  local n m
  n=$(wc -c < "$1") && m=$(wc -c < "$2") || return 2
  n=$((n)) m=$((m))
  [[ $n -ge $m ]] || return 1
  tail -c "$m" "$1" | cmp -s - "$2" || return 1
  if [[ $n == "$m" ]]; then : > "$1.cut"; else head -c "$((n - m))" "$1" > "$1.cut"; fi && mv -f "$1.cut" "$1" || return 2
}

# bashrc_osh HOME: the line of oh-my-bash's settings that names its folder, in HOME. It's only compared
# with: the setup exports nothing by it.
bashrc_osh() { printf "%s OSH='%s'\n" export "$1/.oh-my-bash"; }

# bashrc_omb FILE: whether FILE is oh-my-bash's settings as devvm's omb feature wrote them, by their
# SHA-256. Their 8th line names oh-my-bash's folder (bashrc_osh): /etc/skel's in a slim base, the
# user's own in a --from one's or an older base's.
bashrc_omb() {
  local sum
  if sed -n 8p "$1" | cmp -s - <(bashrc_osh "$HOME"); then
    sum=$({ head -n 7 "$1"; bashrc_osh /etc/skel; tail -n +9 "$1"; } | sha256sum)
  else
    sum=$(sha256sum < "$1")
  fi
  [[ ${sum%% *} == c8c64ea04a26a88e9a64ed517c2cb2865c5f6309637c3caab152d727ca696cc1 ]]
}

# bashrc_tail FILE TAIL: move Lima's lines (bashrc_lima) from the end of FILE to TAIL, which is empty
# when FILE has none there.
bashrc_tail() {
  local rc
  bashrc_lima > "$2" || return 1
  bashrc_cut "$1" "$2" && rc=0 || rc=$?
  [[ $rc != 2 ]] || return 1
  [[ $rc == 0 ]] || : > "$2"
}

# bashrc_split FILE DIR [SKEL]: take FILE, a ~/.bashrc, apart when it's one that devvm 0.2.1 or an
# older one wrote, byte for byte, and print whose settings it holds: omb, system, or none when it has
# only the setup's line or Lima's, or both, as a home that had no ~/.bashrc gets. The settings go in
# DIR/settings, and what Lima added after them in DIR/tail. The system's are Ubuntu's, or SKEL's, and
# either may have Lima's lines after them, as an image's build VM is Lima's too. It prints nothing for
# any other FILE, an empty one included, which is the user's.
bashrc_split() {
  local f=$2/settings skel=${3:-} rc
  bashrc_main | tail -n 1 > "$2/loader" || return 1
  echo '. /etc/profile.d/devvm-tools.sh' > "$2/first" || return 1
  if head -n 1 "$1" | cmp -s - "$2/first"; then tail -n +2 "$1" > "$f"; else cat "$1" > "$f"; fi || return 1
  bashrc_tail "$f" "$2/tail" || return 1
  if [[ -s $1 && ! -s $f ]]; then echo none; return 0; fi
  bashrc_cut "$f" "$2/loader" && rc=0 || rc=$?
  [[ $rc == 0 ]] || return $((rc - 1))
  if bashrc_omb "$f"; then echo omb; return 0; fi
  cp "$f" "$2/bare" && bashrc_tail "$2/bare" "$2/bare.tail" || return 1
  bashrc_ubuntu > "$2/ubuntu" || return 1
  if cmp -s "$2/ubuntu" "$2/bare"; then echo system
  elif [[ -n $skel ]] && { if [[ -f $skel/.bashrc ]]; then cmp -s "$skel/.bashrc" "$2/bare"; else [[ ! -s $2/bare ]]; fi; }; then echo system
  fi
}

# bashrc_system DIR SKEL: the system's own settings for a home without them, into DIR/system: those
# SKEL (/etc/skel) keeps, Ubuntu's when SKEL is a 0.2.1 base's, whose ~/.bashrc is in their place, or
# none on a system without any (Alpine).
bashrc_system() {
  local d=$1 skel=$2 form
  if [[ -f $skel/.bashrc.system ]]; then cat "$skel/.bashrc.system" > "$d/system"
  elif [[ ! -f $skel/.bashrc ]]; then : > "$d/system"
  else
    mkdir -p "$d/skel" && form=$(bashrc_split "$skel/.bashrc" "$d/skel") || return 1
    if [[ -n $form ]]; then bashrc_ubuntu > "$d/system"
    else cat "$skel/.bashrc" > "$d/system"
    fi
  fi
}

# bashrc_kind FILE: FILE's type and permissions, as ls -l has them first, then those of what it leads to
# when it's a link, which a chmod of the link changes: none for a link to nothing. Any other file's are
# its own again, from the same look, as the file may be away at a second.
bashrc_kind() {
  local own to
  own=$(ls -ld "$1") || return 1
  to=$own
  if [[ $own == l* ]]; then to=$(ls -ldL "$1" 2>/dev/null) || to=; fi
  echo "${own%% *} ${to%% *}"
}

# bashrc_same FILE WAS KIND: whether FILE still has WAS's bytes and the bashrc_kind KIND. The kind comes
# first, as a FIFO there now would never be read to its end, and last, as the bytes take a while.
bashrc_same() {
  [[ $(bashrc_kind "$1") == "$3" ]] && cmp -s "$2" "$1" && [[ $(bashrc_kind "$1") == "$3" ]]
}

# bashrc_perms MODE: the permissions of MODE, a file's as ls -l has them, as chmod takes them.
bashrc_perms() {
  local p="u=${1:1:3},g=${1:4:3},o=${1:7:3}"
  p=${p//[-ST]/}
  echo "${p//[st]/x}"
}

# bashrc_put FILE DEST KIND [WAS]: FILE as DEST, written whole beside it, with the permissions in KIND,
# ~/.bashrc's bashrc_kind when it was read, or 644 when KIND is empty, as there was none, and on the disk
# before it takes DEST's name, so a VM that dies meanwhile has the old file or the new one. The
# permissions are never looked up again here, as ~/.bashrc may be away for a moment, or another file. A
# KIND with none, a link's to nothing, is refused, and so is an empty one once there's a ~/.bashrc.
# What the user did to DEST while this wrote stays, and it returns 1:
# - With WAS, the copy of DEST that FILE was made from, and KIND from before that copy, it looks before
#   it gives the new file its permissions, and again right before the rename, whether both still hold
#   (bashrc_same). Of what's in the file and its permissions, only a change between that last look and
#   the rename is lost, and what a program that has the old file open writes to it later.
# - Without it, DEST is to be new. link never takes a name that's there, which mv -n can on Alpine.
# The copy has a name of its own, so another launch's setup at the same time never renames this one's,
# and bashrc_switches removes those a killed run left. One that it removes from under this run is made
# again. With a KIND, it's the user's alone while FILE is written to it. Without one it's 644 from the
# start, as what goes in it is devvm's or the image's.
bashrc_put() {
  local new kind=$3 was=${4:-} mode=${3##* }
  if [[ -z $kind ]]; then [[ ! -e ~/.bashrc && ! -L ~/.bashrc ]]; else [[ -n $mode ]]; fi || return 1
  new=$(mktemp "$2.devvm-tmp.XXXXXX") || return 1
  if { if [[ -n $mode ]]; then cp -p ~/.bashrc "$new" && chmod 600 "$new"; else chmod 644 "$new"; fi; } &&
    (umask 077 && cat "$1" > "$new") && { [[ -z $was ]] || bashrc_same "$2" "$was" "$kind"; } &&
    { [[ -z $mode ]] || chmod "$(bashrc_perms "$mode")" "$new"; } && sync "$new"; then
    if [[ -z $was ]]; then
      if link "$new" "$2"; then rm -f "$new"; return; fi
    elif bashrc_same "$2" "$was" "$kind" && mv -f "$new" "$2"; then return 0
    fi
  fi
  rm -f "$new"
  return 1
}

# bashrc_fill NAME FILE KIND: FILE as ~/.bashrc.NAME, with KIND's permissions (bashrc_put), unless
# there's anything of that name.
bashrc_fill() {
  [[ ! -e ~/.bashrc.$1 && ! -L ~/.bashrc.$1 ]] || return 0
  bashrc_put "$2" ~/.bashrc."$1" "$3"
}

# bashrc_first DIR: ~/.bashrc starts with the setup's line, with DIR a folder to work in. The rest of
# the file is as it was, in a copy when it's a link, whose target stays as it is. A home with no
# ~/.bashrc gets none here, so one that bashrc_switches couldn't write is still missing at the next
# launch, which tries again, and neither does a folder or a FIFO there. An empty one gets a comment
# too, which keeps it apart from the one devvm 0.2.1 gave a home with none. The new file is made from one
# copy of the old, so one that's saved meanwhile is never taken half, and stays (bashrc_put).
bashrc_first() {
  local kind
  [[ -f ~/.bashrc ]] || return 0
  mkdir -p "$1" && echo '. /etc/profile.d/devvm-tools.sh' > "$1/first" || return 1
  ! head -n 1 ~/.bashrc | cmp -s - "$1/first" || return 0
  kind=$(bashrc_kind ~/.bashrc) && cat ~/.bashrc > "$1/had" || return 1
  # Another launch's setup may have put the line there since.
  ! head -n 1 "$1/had" | cmp -s - "$1/first" || return 0
  [[ -s $1/had ]] || echo '# devvm: this file was empty.' >> "$1/first" || return 1
  cat "$1/first" "$1/had" > "$1/with-first" && bashrc_put "$1/with-first" ~/.bashrc "$kind" "$1/had"
}

# bashrc_switches DIR [SKEL]: give the home base's ~/.bashrc, ~/.bashrc.omb and ~/.bashrc.system, with
# DIR a folder of its own to work in. A ~/.bashrc as devvm 0.2.1 or an older one wrote it
# (bashrc_split) becomes the three. A home with none, or with none of anyone's settings in it, gets
# base's, beside the other two it has. A home that has base's gets either of the others that it lacks
# and the image's SKEL has. Any other ~/.bashrc, a link included, or a file of the user's own where one
# of the three would go, leaves them all as they are, and it prints own, but for a home that has
# ~/.bashrc.system as its image does, whose user put their ~/.bashrc in place of base's. ~/.bashrc goes
# last, so a run cut short leaves the old one working, and the next launch finds the other two as it
# would write them.
bashrc_switches() {
  local d=$1 skel=${2:-/etc/skel} rc=~/.bashrc was form='' n image kind=''
  was=$d/was
  mkdir -p "$d" || return 1
  # A killed run's copies. One of a setup running now only has it fail, and try at the next launch.
  rm -f ~/.bashrc.devvm-tmp.?????? ~/.bashrc.omb.devvm-tmp.?????? ~/.bashrc.system.devvm-tmp.?????? || return 1
  # Before the looks below, so a file that turns into a link after them isn't of this kind any more.
  [[ ! -e $rc && ! -L $rc ]] || kind=$(bashrc_kind "$rc") || return 1
  if [[ ! -e $rc && ! -L $rc ]]; then
    form=none
    : > "$d/tail" || return 1
  elif [[ -f $rc && ! -L $rc && -r $rc && -w $rc ]]; then
    # More than devvm ever wrote there is the user's, so there's no need to read it all.
    head -c 65536 "$rc" > "$was" || return 1
    # Another file's kind, or none, would give the files below the wrong permissions.
    [[ -n $kind && $(bashrc_kind "$rc") == "$kind" ]] || return 1
    if grep -q '^# devvm: settings' "$was"; then
      for n in omb system; do
        [[ ! -f $skel/.bashrc.$n ]] || bashrc_fill "$n" "$skel/.bashrc.$n" "$kind" || return 1
      done
      return 0
    fi
    form=$(bashrc_split "$was" "$d" "$skel") || return 1
  fi
  if [[ $form == none ]]; then
    if [[ -f $skel/.bashrc.omb ]]; then cat "$skel/.bashrc.omb" > "$d/omb" || return 1
    elif [[ -f $skel/.bashrc ]]; then
      mkdir -p "$d/image" && image=$(bashrc_split "$skel/.bashrc" "$d/image") || return 1
      [[ $image != omb ]] || cp "$d/image/settings" "$d/omb" || return 1
    fi
    bashrc_system "$d" "$skel" || return 1
    [[ ! -f $d/omb ]] || bashrc_fill omb "$d/omb" "$kind" || return 1
    bashrc_fill system "$d/system" "$kind" || return 1
  else
    if [[ -z $form ]]; then [[ -f ~/.bashrc.system && -f $skel/.bashrc.system ]] || echo own; return 0; fi
    if [[ $form == omb ]]; then bashrc_system "$d" "$skel" || return 1; fi
    mv "$d/settings" "$d/$form" || return 1
    for n in omb system; do
      [[ -f $d/$n ]] || continue
      [[ ! -e ~/.bashrc.$n && ! -L ~/.bashrc.$n ]] && continue
      [[ -f ~/.bashrc.$n && ! -L ~/.bashrc.$n ]] && cmp -s "$d/$n" ~/.bashrc."$n" && continue
      echo own
      return 0
    done
    for n in omb system; do
      [[ ! -f $d/$n ]] || bashrc_fill "$n" "$d/$n" "$kind" || return 1
    done
  fi
  { echo '. /etc/profile.d/devvm-tools.sh' && bashrc_main && cat "$d/tail"; } > "$d/new" || return 1
  # One that changed or came meanwhile stays, and the next launch looks at it.
  if [[ -f $was ]]; then bashrc_put "$d/new" "$rc" "$kind" "$was"; else bashrc_put "$d/new" "$rc" ''; fi
}
