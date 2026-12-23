# ESS Registry Sync — Command Reference

Quick reference for the Tcl commands provided by `ess_sync-1.0.tm`.
All live in the `ess::` namespace.

## Setup

```tcl
package require ess_sync
ess::registry_configure -url https://server:port -workgroup mylab
```

Or set via environment: `ESS_REGISTRY_URL`, `ESS_WORKGROUP`.

---

## Syncing

| Command | Description |
|---------|-------------|
| `ess::sync_base` | Sync all systems + libs in workgroup from registry. One call to refresh everything. |
| `ess::sync_system <name>` | Sync a single system. Sends local checksums, pulls only changed scripts. |
| `ess::sync_libs` | Sync shared lib `.tm` files by checksum. |
| `ess::sync_status` | Compare local base checksums vs registry for current system. Returns per-script status: `synced`, `modified`, `local_only`, `registry_only`. |
| `ess::lib_sync_status` | Same as above but for lib files. |

```tcl
ess::sync_base                      ;# full refresh
ess::sync_system match_to_sample    ;# just one system
ess::sync_status                    ;# what's different?
```

## Pushing

Script pushes go through the scripts subprocess (the engine behind
ess_control's Sync modal) — per-file commits from the ess interp were
retired 2026-08 with the workbench editing UI:

```tcl
send scripts {scripts::push hapticvis -user david -comment "fix timing bug"}
send scripts {scripts::push_preview hapticvis}   ;# see what a push would carry
```

Lib helpers remain in the ess interp (scripts::push -include_libs uses them):

| Command | Description |
|---------|-------------|
| `ess::commit_lib <filename> ?comment?` | Push a lib `.tm` to the registry. |
| `ess::seed_libs` | Push all local libs to registry (skips unchanged). |

## Files deleted from the registry

A name deleted from the registry stays deleted. Deleting a script, lib,
protocol or system on dserv.net puts its path on the workgroup's **retired
list**, with the checksums of the versions the registry had. From then on:

- the registry refuses a push of that name (HTTP 410), from any client
  version;
- each rig moves its own copies to `<project>/.trash` when it next syncs, at
  boot or with **Pull All** (kept about 30 days). Copies are recognized by
  content, so one with no sync record goes too.

A **pattern** can be retired as well, for names that should never have been
scripts. Everything it matches is moved, edited or not.

```bash
dservctl retired list
dservctl retired add 'planko/ricochet/*_worldbank.tcl' -m "use resources"
dservctl retired restore planko/chain                  # a path, or a directory
```

`add`, and `restore` of a pattern, need the workgroup's resource token. `*`
and `?` stay within one directory, the system must be spelled out, and a
pattern that matches something the registry has is refused.

What stays where it is:

- a file the registry has, always;
- a deleted file whose content the registry never had (edited here). The
  Sync dialog lists it under **Removed from the cloud, but you changed it**,
  with a `stash` link;
- anything in use: everything while an experiment runs, and the loaded
  protocol, its system's own files and the libs it requires. The rig tries
  those again within five minutes of another protocol being loaded;
- files deleted before the registry kept a list. The dialog's **Clean up**
  button moves a system's unedited ones. They can also be added to the list
  by name.

From a shell: `dservctl scripts prune` and `dservctl libs prune`.
`dservctl sync` only reports. `scripts prune` uses the list, and
`push --add --restore-deleted` restores a deleted name before pushing it.

The registry needs a dserv-agent, and a rig a dserv, from after 2026-12-23.
With an older dserv a rig cannot push a retired name back, but keeps its
copies.

## Script names

The registry stores a script by its protocol and a type, and rebuilds the
filename from them, so only names of these forms can be pushed:

| Where | Names |
|---|---|
| Beside the system script | `<system>.tcl`, `<system>_<type>.tcl`, `<system>_viewer.js` |
| In a protocol folder | `<protocol>.tcl`, `<protocol>_<type>.tcl`, `<protocol>_viewer.js` |

`<type>` is open: besides `loaders`, `variants`, `stim`, `extract` and
`analyze` it can name a build script, such as `planko_hits.bank.tcl`. Rigs
sync those but do not run them. Any other file is skipped, with a message.

System-level types other than `extract`, `analyze` and `viewer` need a
dserv-agent and dservctl from after 2026-12-22. Older ones filed such a file
as `<system>.tcl`, replacing the system script. A current client refuses to
send one to an older server, and a current server refuses to let an older
client replace an established system script.

## Resources (generated data)

Trial banks, precomputed worlds and other files a protocol needs that are
not scripts are **resources** (`ess_resources-1.0.tm`, the registry's
`/api/v1/ess/resource*` endpoints). The registry stores each by SHA-256,
outside its database; a resource is a name on a system, or on one of its
protocols, that points at those bytes. Scripts over 2 MB are refused.

| Command | Description |
|---------|-------------|
| `ess::sync_resources <system>` | Fetch the system's resources into `<system_path>/.resources/<sha256>` and write its index. `sync_system` calls it, so a rig synced online runs offline. |
| `ess::resource <name> ?-protocol p? ?-system s?` | In a loader: the local path of `name` (protocol's own first, then the system's). Records name + hash in `ess/resources`, which goes into every data file. |
| `ess::resources_reset` | Forget what was resolved (called at system load). |

Publishing is from `dservctl`, with the workgroup's resource token
(`--resource-token`, `DSERV_RESOURCE_TOKEN`, or `resource-token:` in
`~/.dservctl`):

```bash
dservctl resources push bank.dgz planko/ricochet -m "seed 1729" --meta '{"seed":1729}'
dservctl resources push shared.dgz planko          # system-level
dservctl resources list planko
dservctl resources pull planko/ricochet/bank.dgz
dservctl resources history planko/ricochet/bank.dgz
dservctl resources rm planko/ricochet/bank.dgz     # name only; bytes and history stay
```

Publishing a name again moves it to the new bytes. The old bytes stay on
the registry, so a hash recorded in a data file can always be fetched
(`GET /api/v1/ess/blob/<sha256>`). A file in `<protocol>/data/<name>` that
is not published is used with a warning: the way to try a bank on one rig
before publishing it. Tokens are minted on the registry server (see the
dserv-agent README); reading is as open as reading scripts.

## Editor identity

Edits go directly to the local script tree (the per-user overlay layer
was retired 2026-08; the manifest-based sync made a second local layer
redundant). `ess::set_editor_user` (defined in `ess-2.0.tm`, wrapped in
`essctrl.tcl`) records who is editing — it tags saves and is the default
identity for commits.

| Command | Description |
|---------|-------------|
| `ess::set_editor_user <name>` | Set the editor identity (attribution only; empty string clears it). |
| `ess::get_editor_user` | Return the current editor identity. |

The typical workflow is: **set user → edit locally → commit to registry**.

The user identity also controls registry permissions — `commit_script`,
`commit_system`, and `commit_lib` check the user's role via the registry
and block commits if the role is `viewer`. Roles are `admin`, `editor`,
or `viewer`.

```tcl
ess::set_editor_user alice        ;# now editing as alice
# ... edit scripts ...
ess::commit_script protocol       ;# push local → registry
```

## Scaffolding

| Command | Description |
|---------|-------------|
| `ess::scaffold_system <name> ?opts?` | Create new system from clone, template, or skeleton. |
| `ess::scaffold_protocol <name> ?opts?` | Create new protocol by cloning or from skeleton. |
| `ess::scaffold_info ?-system name?` | List available protocols/templates for scaffolding. |

```tcl
ess::scaffold_system prf_v2 -from prf
ess::scaffold_protocol newmatch -from testmatch
ess::scaffold_info -system match_to_sample
```

## Deleting

| Command | Description |
|---------|-------------|
| `ess::delete_script <type> ?opts?` | Delete one script from registry + local. Accepts `-system` and `-protocol` overrides. |
| `ess::delete_protocol <name> ?opts?` | Delete protocol and all its scripts. Accepts `-system`. |
| `ess::delete_system <name>` | Delete system and all its scripts. |

```tcl
ess::delete_script sys_analyze -system prf
ess::delete_script stim -protocol testmatch
ess::delete_protocol oldproto -system match_to_sample
ess::delete_system obsolete_sys
```

## Libs

| Command | Description |
|---------|-------------|
| `ess::list_libs` | List local lib `.tm` files (name, version, filename). |
| `ess::read_lib <filename>` | Read lib content (checks overlay first). |
| `ess::save_lib <filename> <content>` | Write lib to overlay or base. |

---

## Script Type Names

These are the `type` values used with `commit_script`, `delete_script`, `sync_status`, etc.:

| Type | Maps to | Scope |
|------|---------|-------|
| `system` | `system` / `_` | System-level |
| `sys_extract` | `extract` / `_` | System-level |
| `sys_analyze` | `analyze` / `_` | System-level |
| `protocol` | `protocol` / current proto | Protocol-level |
| `proto_extract` | `extract` / current proto | Protocol-level |
| `stim` | `stim` / current proto | Protocol-level |
| `loaders` | `loaders` / current proto | Protocol-level |
| `variants` | `variants` / current proto | Protocol-level |

The second column shows how the type maps to the registry API path:
`/api/v1/ess/script/{workgroup}/{system}/{protocol}/{type}`

Protocol `_` means system-level (no protocol).
