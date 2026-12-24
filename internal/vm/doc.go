// Package vm runs project VMs: what each of devvm's commands does to a
// folder's VM, below the command line.
//
// Env (env.go) is what they run with, the shared dependencies, and its
// parts, each made once by wire, which the commands reach without ever
// converting one type to another. The rest, by concern:
//
//   - The start: start.go's starter.bringUp is every path's one start,
//     with its requirements, confinementFor and hostChecks; root.go is a
//     slim VM's record of its base's root and its layers, which a start
//     checks.
//   - The finder: finder.go's target finds the VM a command acts on, as
//     its need says; target.go is that VM, read once, and what a command
//     does with it; move.go is a VM whose folder moved, devvm adopt VM.
//   - The inventory: inventory.go reads every VM's state, backend and
//     list in one place, with one failure policy.
//   - Launch opens a shell in a folder's VM: a new one (up.go; parts.go,
//     its toolchains, agents and layers, the picker, and setup's agents
//     and layers; detect.go, what the folder's files call for), an
//     existing one (existing.go), and ssh.go.
//   - The agents: devvm's agent store (agents.go's agentStore and
//     agentShare, the one readers of Dirs.AgentSettings and
//     Dirs.AgentDirs, while secrets.LoginFile reads the logins); each
//     agent's one mount, and the folders an older devvm kept, moved to it
//     and deleted (agentdirs.go); AgentImport (agentimport.go,
//     devvm agent import, the one reader of the home's agent files);
//     AgentLogin (agentlogin.go, devvm agent login: the agent's login in
//     the VM, its forward, API keys); AgentSave (agentsave.go, devvm agent
//     save: a VM's settings into the store after a diff, linediff.go, and
//     a yes; agentsave_read.go, its fixed list and the checks on the VM's
//     stream).
//   - Stops (stop.go) stops the folder's VM, the VMs a command line
//     names and every VM that runs; the finder's resolve (finder.go) is
//     the one reader of a VM given on a command line, a command's VM or
//     a link's TARGET.
//   - Lifecycle (lifecycle.go) adopts, deletes and exports a VM, the
//     folder's or the one a command line names;
//     remake.go is the one remake, a VM made again from another image, for
//     devvm layer add, devvm layer rm, devvm update and devvm clone, and
//     home.go its home folder's copy, carried.go the copy of the user's
//     files in the folder devvm keeps whole for files outside the home
//     folder, and saves.go where both wait on this machine.
//   - Housekeeping (housekeep.go): images, shared tools, exports and
//     leftovers, for devvm images, gc, space and retention; slimgc.go,
//     what gc keeps of the slim layout, its images and kernel bundles, and
//     the backends' disks no VM names; Exports
//     (exports.go): the exports of agents' history, their .folder files,
//     Newest.
//   - Tools (tools.go): a VM's shared tools; Settings (settings.go,
//     size.go, ports.go, sshagent.go, transparent.go, mountcache.go): its
//     size, ports, SSH agent forwarding, .git protection, transparent mode
//     and its project folder's cache mode; Net
//     (network.go, secret.go): its network tier, network log, allowlist
//     and secrets.
//   - Links (links.go): links between VMs and published ports; Groups
//     (groups.go): the links a group makes.
//   - --clone (clone.go): the clone, kept on the VM's disk and mounted at
//     the folder's path at each start when that path is in a folder the
//     VM empties (clonekeep.go), its seed (cloneseed.go's seeder: the
//     repos made in one command, then each repo's refs and pack sent
//     through the backend's Exec, never git push; what one cut short left
//     is cleared by clonecut.go's scripts; its uncommitted changes
//     are cloneworktree.go's seedTree: the index normalised, each working
//     copy read through a safefile root, folder by folder, never through a
//     link, and the record of what went; its operation in progress and
//     stash are clonestate.go's seedState, its settings and hooks
//     cloneconfig.go's seedConfig, a partial clone's pack and warnings
//     clonepartial.go's, each initialised submodule's own clone, recorded
//     before its copy, clonesub.go's, Git LFS objects both ways, each
//     checked against its oid, clonelfs.go's, saving a VM's stash entry
//     clonesave.go's, and the repo on this machine that its work comes
//     back into, which git reads and adds to only through its mirror,
//     devvm writing what came and the repo's remote itself, hostrepo.go's
//     openFetch, mirrored, remoteURL and addRemote), rm's and a remake's
//     check of the work lost with
//     the VM's disk (clonecheck.go's workCheck: every repo read in one
//     command, the seed's record read back, the VM's own stash entries
//     fetched by commit; agenttrees.go: the agents' worktrees, which an
//     export leaves out, read in one command, one question for both; each
//     read bounded in size and time by answer) and
//     devvm clone's switch; a workspace
//     clone of a folder of repos (workspace.go: finding and choosing
//     them, their seeds, devvm clone fetch and devvm clone add;
//     workspacefiles.go: the folder's own files, copied once).
//   - devcontainer.go: a devcontainer.json's mapping and commands; sync.go:
//     the setup devvm sends to a VM; guestagent.go: what the setup reports
//     of Lima's guest agent and the VM's clock, and a launch's warnings;
//     bashrc.go: what it reports of the VM's ~/.bashrc, said once.
//   - Paste (paste.go): devvm paste, an image, a PDF or a copied file from this
//     machine's clipboard into the VM's paste folder, devvm paste rm, and
//     the launch's offer to delete what's left there.
package vm
