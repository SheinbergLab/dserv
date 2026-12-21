#
# ess_sync-1.0.tm - Base layer synchronization with central registry
#
# Provides efficient sync of system_path (base layer) from the central
# registry server. Uses SHA256 checksums to pull only changed files.
#
# Usage:
#   package require ess_sync
#   ess::registry_configure -url https://server:port -workgroup mylab
#   ess::sync_base
#

package provide ess_sync 1.0
package require ess_resources   ;# sync_system also fetches the system's resources
#
# Usage:
#   ess::sync_system match_to_sample   ;# sync one system
#   ess::sync_base                      ;# sync all systems in project
#
# Requires:
#   - https_get / https_post (TclHttps)
#   - json_to_dict / dict_to_json (tcljson)
#   - sha256 -file (TclSha256)
#   - Registry URL and workgroup configured
#

namespace eval ess {

    variable registry_url {}
    variable registry_workgroup {}
    variable registry_checksums [dict create]  ;# last-known registry checksums per script type
    variable sync_displaced [list]             ;# files displaced by sync (local edits overwritten)
    variable viewers_dir {}                    ;# directory for viewer plugins (served at /viewers/)

    # ── Sync-displaced file management ───────────────────────────────
    #
    # When sync_system overwrites a local base file that differs from
    # the registry, the local version is saved to a "sync_displaced"
    # directory.  This protects local work that hasn't been pushed to
    # the registry yet.
    #
    # The displaced list is published as a datapoint so the workbench
    # can warn the user.
    #

    proc _sync_displace_file {local_file relpath} {
        variable system_path
        variable sync_displaced

        if {![file exists $local_file]} return

        # Build displaced directory under system_path
        set displaced_dir [file join $system_path .sync_displaced]
        if {![file exists $displaced_dir]} {
            ess::paths::mkdir_matching_owner $displaced_dir
        }

        # Timestamp + flatten relpath for the backup filename
        set timestamp [clock format [clock seconds] -format "%Y%m%d_%H%M%S"]
        set flat_name [string map {/ _} $relpath]
        set displaced_file [file join $displaced_dir "${timestamp}_${flat_name}"]

        if {[catch {file copy $local_file $displaced_file} err]} {
            ess_warning "Could not save displaced file $relpath: $err" "sync"
            return
        }
        ess::paths::fix_file_ownership $displaced_file

        # Write metadata alongside the displaced file
        if {[catch {
            set mf [open "${displaced_file}.meta" w]
            puts $mf "# Sync-displaced file"
            puts $mf "original_path: $local_file"
            puts $mf "relpath: $relpath"
            puts $mf "displaced_at: [clock format [clock seconds] -format "%Y-%m-%d %H:%M:%S"]"
            puts $mf "displaced_timestamp: [clock seconds]"
            puts $mf "file_size: [file size $displaced_file]"
            close $mf
        } merr]} {
            ess_warning "Could not write displaced metadata: $merr" "sync"
        }

        lappend sync_displaced [dict create \
            relpath $relpath \
            displaced_file $displaced_file \
            timestamp [clock seconds] \
            time_formatted [clock format [clock seconds] -format "%Y-%m-%d %H:%M:%S"]]

        ess_warning "Displaced local file: $relpath (saved to [file tail $displaced_file])" "sync"
    }

    # Publish the current displaced list as a JSON datapoint
    proc _publish_sync_displaced {} {
        variable sync_displaced

        if {[llength $sync_displaced] == 0} {
            dservSet ess/sync/displaced "{\"files\":[]}"
            return
        }

        set items [list]
        foreach entry $sync_displaced {
            set relpath [dict get $entry relpath]
            set dfile   [dict get $entry displaced_file]
            set ts      [dict get $entry timestamp]
            set tfmt    [dict get $entry time_formatted]
            lappend items [format {{"relpath":"%s","file":"%s","timestamp":%d,"time":"%s"}} \
                [string map {\" \\\"} $relpath] \
                [string map {\" \\\"} $dfile] \
                $ts $tfmt]
        }
        set json "{\"files\":\[[join $items ,]\]}"
        dservSet ess/sync/displaced $json
    }

    # Query displaced files (callable from workbench)
    proc sync_displaced_list {} {
        variable sync_displaced
        _publish_sync_displaced
        return $sync_displaced
    }

    # Restore a displaced file back to its base location
    proc restore_displaced {displaced_file} {
        variable sync_displaced

        if {![file exists $displaced_file]} {
            error "Displaced file does not exist: $displaced_file"
        }

        # Find the entry in our list
        set found 0
        set new_list [list]
        foreach entry $sync_displaced {
            if {[dict get $entry displaced_file] eq $displaced_file} {
                set found 1
                set relpath [dict get $entry relpath]
            } else {
                lappend new_list $entry
            }
        }

        if {!$found} {
            # Try to recover relpath from metadata
            set meta_file "${displaced_file}.meta"
            if {[file exists $meta_file]} {
                set f [open $meta_file r]
                set meta_content [read $f]
                close $f
                if {[regexp {original_path:\s*(.+)} $meta_content -> orig_path]} {
                    set relpath ""
                    # We have the original path, just copy back
                    file copy -force $displaced_file $orig_path
                    ess::paths::fix_file_ownership $orig_path
                    file delete $displaced_file
                    catch { file delete "${displaced_file}.meta" }
                    ess_info "Restored displaced file to $orig_path" "sync"
                    set sync_displaced $new_list
                    _publish_sync_displaced
                    return "restored"
                }
            }
            error "Displaced file not found in tracking list"
        }

        # Restore to base location
        set base_file [ess::paths::base_path $relpath]
        file copy -force $displaced_file $base_file
        ess::paths::fix_file_ownership $base_file
        file delete $displaced_file
        catch { file delete "${displaced_file}.meta" }

        set sync_displaced $new_list
        _publish_sync_displaced

        ess_info "Restored displaced $relpath to base" "sync"
        return "restored"
    }

    # Dismiss (acknowledge) a displaced file — user reviewed and doesn't need it
    proc dismiss_displaced {displaced_file} {
        variable sync_displaced

        set new_list [list]
        foreach entry $sync_displaced {
            if {[dict get $entry displaced_file] ne $displaced_file} {
                lappend new_list $entry
            }
        }
        set sync_displaced $new_list

        # Don't delete the file — just remove from active list
        # User can manually clean up .sync_displaced/ later
        _publish_sync_displaced
        return "dismissed"
    }

    # Dismiss all displaced files
    proc dismiss_all_displaced {} {
        variable sync_displaced
        set sync_displaced [list]
        _publish_sync_displaced
        return "dismissed"
    }

    # ── Base manifest (sync ancestor tracking) ───────────────────────
    #
    # Each system directory carries a hidden .sync_base.json recording,
    # per file, the checksum the registry had the last time we pulled it
    # (or the checksum we last committed).  This "base" is the merge
    # ancestor: comparing base vs local vs registry lets sync tell apart
    #   - a stale local copy (registry moved; safe to overwrite),
    #   - genuine unpushed local edits (must be preserved), and
    #   - a true conflict (both changed since the base).
    # Without it, sync_system displaced *every* file whose checksum
    # differed from the registry, which both spammed .sync_displaced with
    # backups of merely-stale files and silently clobbered real edits —
    # worst of all after a crash+restart, when the old in-memory checksum
    # cache is gone and sync_base runs cold.
    #
    # The manifest lives with the files it describes, keyed relative to
    # its own directory (matching dservctl's relpath scheme so both tools
    # share the format):
    #   <system_path>/<project>/<system>/.sync_base.json  keys "<proto>/<file>" or "<file>"
    #   <system_path>/<project>/lib/.sync_base.json        keys "<file>"
    #
    # The file is a dotfile, so neither dservctl's scanners nor ess_sync's
    # globs ever treat it as a script.

    variable base_manifest_schema 1

    proc _base_manifest_path {project system} {
        variable system_path
        return [file join $system_path $project $system .sync_base.json]
    }

    proc _base_lib_manifest_path {project} {
        variable system_path
        return [file join $system_path $project lib .sync_base.json]
    }

    # Read a base manifest.  Returns a dict {schemaVersion workgroup
    # defaultVersion entries}.  A missing file, parse error, or workgroup
    # mismatch yields an empty manifest so we degrade to cold-start
    # behavior rather than trusting stale data.
    proc _base_manifest_read {path} {
        variable registry_workgroup
        variable base_manifest_schema
        set empty [dict create \
            schemaVersion  $base_manifest_schema \
            workgroup      $registry_workgroup \
            defaultVersion main \
            entries        [dict create]]

        if {![file exists $path]} { return $empty }

        if {[catch {
            set f [open $path r]
            set raw [read $f]
            close $f
            # Manifest values are hex/strings/ints only (no script bodies),
            # so json_to_dict is safe here.
            set m [json_to_dict $raw]
        } err]} {
            ess_warning "Base manifest unreadable ($path): $err — ignoring" "sync"
            return $empty
        }

        if {[dict exists $m workgroup] &&
            [dict get $m workgroup] ne $registry_workgroup} {
            ess_warning "Base manifest workgroup mismatch in $path\
                ([dict get $m workgroup] != $registry_workgroup) — ignoring" "sync"
            return $empty
        }
        if {![dict exists $m entries]} { dict set m entries [dict create] }
        return $m
    }

    # ── The (workgroup, tree) pair ──────────────────────────────────
    #
    # A tree BELONGS to the workgroup whose sync wrote it, and says so in
    # every .sync_base.json it carries. Nothing enforced the pair, and the
    # read above degrades a mismatch to cold-start — which is right for one
    # stale file and catastrophic for a whole foreign tree.
    #
    # The way in was pointing ESS_SYSTEM_PATH at a tree pulled for another
    # workgroup — the obvious move when borrowing a colleague's scripts.
    # dserv boots, scriptsconf arms initial_sync, and five seconds later
    # sync_base acts on the disagreement in both directions at once: OUR
    # systems are pulled into THEIR tree (they aren't in it, so nothing even
    # looks like a conflict), and every file that IS shared has its manifest
    # rejected as foreign, decides `cold`, and is displaced to
    # .sync_displaced and overwritten. Recoverable, but the operator's first
    # sign of it is a tree full of the wrong workgroup's systems.
    #
    # So: read what the tree claims, and refuse rather than reconcile. The
    # pair is the unit — the fix for a mismatch is to move the path or the
    # declaration, never to let a sync split the difference.

    # The workgroup one base manifest names, or "" (absent/unreadable/
    # silent). Deliberately does NOT go through _base_manifest_read, which
    # is the proc that hides exactly this field on mismatch.
    proc _manifest_workgroup {path} {
        if {![file exists $path]} { return "" }
        if {[catch {
            set f [open $path r]
            set raw [read $f]
            close $f
            set m [json_to_dict $raw]
        }]} { return "" }
        if {![dict exists $m workgroup]} { return "" }
        return [dict get $m workgroup]
    }

    # Every distinct workgroup named anywhere under <system_path>/<project>.
    # Normally one element, or none on a tree no sync has touched yet. The
    # glob skips dot-dirs (.trash, .sync_displaced) for free.
    proc _tree_workgroups {project} {
        variable system_path
        set root [file join $system_path $project]
        set found [dict create]
        set paths [list [file join $root lib .sync_base.json]]
        foreach p [glob -nocomplain -directory $root */.sync_base.json] {
            lappend paths $p
        }
        foreach p $paths {
            set wg [_manifest_workgroup $p]
            if {$wg ne ""} { dict set found $wg 1 }
        }
        return [lsort [dict keys $found]]
    }

    # Refuse when the tree names a workgroup this rig is not configured for.
    # An unconfigured workgroup declares nothing and gates nothing; a tree
    # with no manifests at all is a fresh provision and is fine.
    proc _refuse_foreign_tree {op wgs {where ""}} {
        variable registry_workgroup
        variable system_path
        variable current
        if {$registry_workgroup eq ""} { return }
        set foreign [list]
        foreach wg $wgs {
            if {$wg ne "" && $wg ne $registry_workgroup &&
                [lsearch -exact $foreign $wg] < 0} {
                lappend foreign $wg
            }
        }
        if {![llength $foreign]} { return }
        if {$where eq ""} { set where [file join $system_path $current(project)] }
        error "$op refused: $where belongs to workgroup [join $foreign {, }],\
 but this rig is configured for $registry_workgroup. Syncing across the pair\
 would overwrite one workgroup's scripts with the other's. Point\
 ESS_SYSTEM_PATH back at this workgroup's tree, or declare the workgroup\
 that matches the tree."
    }

    # Tree-wide (every system + lib) — for operations that walk the tree.
    proc _require_tree_workgroup {project op} {
        _refuse_foreign_tree $op [_tree_workgroups $project]
    }

    # One system — for operations aimed at a single directory. Cheaper than
    # the tree scan, and the tree-walking callers do both so a standalone
    # pull is guarded the same way.
    proc _require_system_workgroup {project system op} {
        set path [_base_manifest_path $project $system]
        _refuse_foreign_tree $op [list [_manifest_workgroup $path]] $path
    }

    # Minimal JSON string escaping for manual serialization.
    proc _json_str {s} {
        return "\"[string map [list \\ \\\\ \" \\\" \n \\n \r \\r \t \\t] $s]\""
    }

    # Serialize a manifest dict to JSON by hand.  We avoid dict_to_json
    # for the nested entries map because the empty-dict and deep-nesting
    # cases are unreliable (see the empty-checksums workaround below).
    #
    # deletedUpstream (system manifests only) is written only when it has
    # records, so a manifest without deletions is what it always was.
    # dservctl's BaseManifest writes the same section (omitempty).
    proc _base_manifest_to_json {m} {
        variable base_manifest_schema
        set wg [dict get $m workgroup]
        set dv [dict get $m defaultVersion]
        set body [format {"schemaVersion":%d,"workgroup":%s,"defaultVersion":%s,"entries":{%s}} \
            $base_manifest_schema [_json_str $wg] [_json_str $dv] \
            [_base_entries_json [dict get $m entries] $dv]]
        if {[dict exists $m deletedUpstream] && [dict size [dict get $m deletedUpstream]]} {
            append body [format {,"deletedUpstream":{%s}} \
                [_base_entries_json [dict get $m deletedUpstream] $dv]]
        }
        return "{$body}"
    }

    proc _base_entries_json {entries dv} {
        set items [list]
        dict for {key e} $entries {
            set cs  [dict get $e checksum]
            set ver [expr {[dict exists $e version]  ? [dict get $e version]  : $dv}]
            set at  [expr {[dict exists $e syncedAt]  ? [dict get $e syncedAt]  : 0}]
            set by  [expr {[dict exists $e syncedBy]  ? [dict get $e syncedBy]  : ""}]
            lappend items [format {%s:{"checksum":%s,"version":%s,"syncedAt":%d,"syncedBy":%s}} \
                [_json_str $key] [_json_str $cs] [_json_str $ver] $at [_json_str $by]]
        }
        return [join $items ,]
    }

    # Atomically write a base manifest (temp + rename).
    #
    # dserv runs as root but the systems tree is user-owned, so written
    # files must be chowned back to the directory owner — otherwise this
    # manifest, which dservctl later writes as the (non-root) user, would
    # be left root-owned and lock dservctl out (root can write user-owned
    # files, but not vice versa). We fix ownership of the temp file
    # *before* the rename so the atomic swap yields an already-correctly-
    # owned manifest with no root-owned window for a crash to freeze.
    proc _base_manifest_write {path m} {
        # PID-tagged temp name so a stale root-owned leftover can't collide
        # with another writer's temp file.
        set tmp "${path}.tmp.[pid]"
        if {[catch {
            set dir [file dirname $path]
            if {![file exists $dir]} { mkdir_matching_owner $dir }
            set f [open $tmp w]
            puts -nonewline $f [_base_manifest_to_json $m]
            close $f
            fix_file_ownership $tmp
            file rename -force $tmp $path
        } err]} {
            catch { file delete $tmp }
            ess_warning "Could not write base manifest $path: $err" "sync"
        }
    }

    proc _base_entry_get {m key} {
        if {[dict exists $m entries $key checksum]} {
            return [dict get $m entries $key checksum]
        }
        return ""
    }

    # Set/replace an entry (manifest passed by name).
    proc _base_entry_set {mvar key checksum version by} {
        upvar 1 $mvar m
        dict set m entries $key [dict create \
            checksum $checksum \
            version  $version \
            syncedAt [clock seconds] \
            syncedBy $by]
    }

    # Forget key entirely: the live entry and any deleted-upstream record.
    proc _base_entry_unset {mvar key} {
        upvar 1 $mvar m
        if {[dict exists $m entries $key]} { dict unset m entries $key }
        if {[dict exists $m deletedUpstream $key]} { dict unset m deletedUpstream $key }
    }

    # ── Scripts deleted from the registry ───────────────────────────
    #
    # Sync never deletes a local script, so a script the registry deletes
    # leaves its synced copy behind. The base entry is the only record that
    # the copy is the registry's and unchanged, so it is MOVED to the
    # manifest's deletedUpstream section rather than dropped: `dservctl
    # scripts prune` needs it to remove the file safely, and push --add
    # (dservctl and the Sync dialog) uses it to not send the file back.
    # dservctl's markDeletedUpstream / restoreUpstream are the same ops.

    proc _base_mark_deleted_upstream {mvar key} {
        upvar 1 $mvar m
        if {![dict exists $m entries $key]} { return 0 }
        dict set m deletedUpstream $key [dict get $m entries $key]
        dict unset m entries $key
        return 1
    }

    # A script the registry has again: its record goes back to the live
    # entries, where it is the merge ancestor for the next 3-way decision
    # (without it the decision would be cold).
    proc _base_restore_upstream {mvar key} {
        upvar 1 $mvar m
        if {![dict exists $m deletedUpstream $key]} { return 0 }
        if {![dict exists $m entries $key]} {
            dict set m entries $key [dict get $m deletedUpstream $key]
        }
        dict unset m deletedUpstream $key
        return 1
    }

    proc _base_deleted_upstream {m key} {
        return [dict exists $m deletedUpstream $key]
    }

    # Advance one entry of the shared-lib base manifest after a
    # successful push, so the local file stops reading as unpushed.
    #
    # The checksum recorded is the LOCAL file's, not the one the
    # registry echoes back: scripts::dirty compares base against
    # `sha256 -file`, so this is the value that has to match for the
    # Sync badge to clear. If the two ever disagreed, sync_libs would
    # report the lib as modified regardless of what the base says.
    proc _base_lib_advance {filename version by} {
        variable system_path
        variable current
        set project $current(project)
        set f [file join $system_path $project lib $filename]
        if {![file exists $f]} { return }
        set path [_base_lib_manifest_path $project]
        set manifest [_base_manifest_read $path]
        _base_entry_set manifest $filename [sha256 -file $f] $version $by
        _base_manifest_write $path $manifest
    }

    # 3-way decision from three checksums ("" == absent).
    # Returns: unchanged | pull | keep_local | conflict | cold
    proc _base_decide {base local registry} {
        if {$local eq $registry} { return unchanged }
        if {$base eq ""}         { return cold }       ;# no ancestor: ambiguous
        if {$base eq $local}     { return pull }       ;# stale local, registry moved
        if {$base eq $registry}  { return keep_local } ;# local edits, registry unchanged
        return conflict                                 ;# both moved since base
    }

    if {[info exists ::env(ESS_REGISTRY_URL)]} {
        set registry_url $::env(ESS_REGISTRY_URL)
    }
    if {[info exists ::env(ESS_WORKGROUP)]} {
        set registry_workgroup $::env(ESS_WORKGROUP)
    }

    # Configure registry connection
    proc registry_configure {args} {
        variable registry_url
        variable registry_workgroup
        variable viewers_dir
        foreach {key val} $args {
            switch -- $key {
                -url         { set registry_url $val }
                -workgroup   { set registry_workgroup $val }
                -viewers_dir { set viewers_dir $val }
                default      { error "Unknown option: $key (use -url, -workgroup, or -viewers_dir)" }
            }
        }
        dservSet ess/registry/url $registry_url
        dservSet ess/registry/workgroup $registry_workgroup
    }

    # ── Single-system sync using POST /sync endpoint ──────────────────
    #
    # Sends local checksums to server, receives back only stale scripts
    # with content. Single round trip — most efficient for startup sync.
    #
    # Returns dict: pulled <n> unchanged <n> errors <list>
    #
    proc sync_system {system {version "main"}} {
        variable system_path
        variable registry_url
        variable registry_workgroup
        variable current

        if {$registry_url eq ""} {
            error "Registry URL not configured (use ess::registry_configure -url ...)"
        }
        if {$registry_workgroup eq ""} {
            error "Workgroup not configured (use ess::registry_configure -workgroup ...)"
        }

        set project $current(project)
        # Before anything is read or written: this system's directory must
        # not belong to someone else. See _refuse_foreign_tree.
        _require_system_workgroup $project $system "sync $system"

        set pulled 0
        set unchanged 0
        set errors [list]

        ess_info "Syncing $system from $registry_workgroup (version: $version)" "sync"

        # Step 1: Build local checksum map.
        #   checksums         server-key ("proto/type") -> checksum (sent to server)
        #   local_relsum      manifest relkey -> local checksum
        #   sentkey_to_relkey server-key -> manifest relkey (to map "extra" back)
        set checksums [dict create]
        set local_relsum [dict create]
        set sentkey_to_relkey [dict create]
        set sys_dir [file join $system_path $project $system]

        if {[file exists $sys_dir]} {
            # System-level scripts
            foreach type {system extract analyze viewer} {
                set filename [_script_filename $system "" $type]
                set filepath [file join $sys_dir $filename]
                if {[file exists $filepath]} {
                    set cs [sha256 -file $filepath]
                    dict set checksums "_system/$type" $cs
                    dict set local_relsum $filename $cs
                    dict set sentkey_to_relkey "_system/$type" $filename
                }
            }

            # Protocol-level scripts
            foreach proto_dir [glob -nocomplain -type d [file join $sys_dir *]] {
                set proto [file tail $proto_dir]
                foreach type {protocol loaders variants stim extract viewer} {
                    set filename [_script_filename $system $proto $type]
                    set filepath [file join $proto_dir $filename]
                    if {[file exists $filepath]} {
                        set cs [sha256 -file $filepath]
                        set relkey [file join $proto $filename]
                        dict set checksums "$proto/$type" $cs
                        dict set local_relsum $relkey $cs
                        dict set sentkey_to_relkey "$proto/$type" $relkey
                    }
                }
            }
        }

        # Load the base manifest for this system (the merge ancestor).
        set manifest_path [_base_manifest_path $project $system]
        set manifest [_base_manifest_read $manifest_path]
        set manifest_dirty 0
        set seen_relkeys [dict create]

        # Step 2: POST checksums to server
        set url "${registry_url}/api/v1/ess/sync/${registry_workgroup}/${system}"
        if {[dict size $checksums] == 0} {
            # dict_to_json serializes empty dict as "" not {}
            set body "{\"checksums\":{},\"version\":\"$version\"}"
        } else {
            set body [dict_to_json [dict create checksums $checksums version $version] -deep]
        }

        if {[catch {
            set response [https_post $url $body]
        } err]} {
            ess_error "Sync request failed for $system: $err" "sync"
            return [dict create pulled 0 unchanged 0 errors [list "sync request: $err"]]
        }

        # Use json_get for field extraction — json_to_dict breaks on
        # script content containing complex Tcl code with braces/spaces
        set unchanged [json_get $response unchanged]

        # Step 3: Write stale files to base
        # Get stale count from json_to_dict (top-level list length is safe)
        set stale_type [json_type $response stale]
        if {$stale_type eq "array"} {
            # Iterate by index using json_get for each field
            for {set i 0} {1} {incr i} {
                set filename [json_get $response stale.$i.filename]
                if {$filename eq ""} break

                set protocol     [json_get $response stale.$i.protocol]
                set content      [json_get $response stale.$i.content]
                set reg_checksum [json_get $response stale.$i.checksum]

                if {$protocol eq ""} {
                    set relkey  $filename
                    set relpath [file join $project $system $filename]
                } else {
                    set relkey  [file join $protocol $filename]
                    set relpath [file join $project $system $protocol $filename]
                }

                set local_file [file join $system_path $relpath]
                dict set seen_relkeys $relkey 1

                # Re-added after a delete: its record is the ancestor again.
                if {[_base_restore_upstream manifest $relkey]} { set manifest_dirty 1 }

                # 3-way decision: base (ancestor) vs local vs registry.
                set base_checksum [_base_entry_get $manifest $relkey]
                if {![file exists $local_file]} {
                    # New file from the registry — nothing local to lose.
                    set decision pull
                } else {
                    set decision [_base_decide $base_checksum \
                        [sha256 -file $local_file] $reg_checksum]
                }

                if {$decision eq "keep_local"} {
                    # Genuine unpushed local edits, registry unchanged since
                    # our base — preserve local, do not overwrite. Base
                    # already equals registry, so leave the entry as-is.
                    ess_warning "  Keeping local edits (registry unchanged): $relpath" "sync"
                    continue
                }

                if {$decision eq "conflict" || $decision eq "cold"} {
                    # conflict: both changed since base.  cold: no ancestor,
                    # so we can't tell edits from staleness. Either way,
                    # rescue the local copy before taking the registry's.
                    _sync_displace_file $local_file $relpath
                    if {$decision eq "conflict"} {
                        ess_warning "  CONFLICT (local and registry both changed): $relpath\
                            — local saved to .sync_displaced" "sync"
                    }
                }

                if {[catch {
                    set dir [file dirname $local_file]
                    if {![file exists $dir]} {
                        mkdir_matching_owner $dir
                    }
                    set f [open $local_file w]
                    puts -nonewline $f $content
                    close $f
                    fix_file_ownership $local_file
                    incr pulled
                    # Base := the registry checksum we just wrote.
                    _base_entry_set manifest $relkey $reg_checksum $version "sync"
                    set manifest_dirty 1
                    ess_info "  Pulled: $relpath" "sync"
                } write_err]} {
                    ess_error "  Failed to write $relpath: $write_err" "sync"
                    lappend errors "$relpath: $write_err"
                }
            }
        }

        # Step 4: Report extra local files (client has, server doesn't),
        # collecting their relkeys so we can exclude them from base seeding.
        set extra_relkeys [dict create]
        set extra_type [json_type $response extra]
        if {$extra_type eq "array"} {
            for {set i 0} {1} {incr i} {
                set extra_key [json_get $response extra.$i]
                if {$extra_key eq ""} break
                if {[dict exists $sentkey_to_relkey $extra_key]} {
                    dict set extra_relkeys [dict get $sentkey_to_relkey $extra_key] 1
                }
                ess_info "  Extra local file (not on server): $extra_key" "sync"
            }
        }

        # Step 5: Seed/refresh base for unchanged files.  Any local file
        # that wasn't stale and isn't local-only matched the registry
        # (that's why it was unchanged), so its local checksum *is* the
        # registry's — record it as the base. This is what makes the very
        # first sync populate the whole manifest, not just changed files.
        dict for {relkey cs} $local_relsum {
            if {[dict exists $seen_relkeys $relkey]}  continue ;# stale: base already set
            if {[dict exists $extra_relkeys $relkey]} continue ;# local-only: no base
            if {[_base_restore_upstream manifest $relkey]} { set manifest_dirty 1 }
            if {[_base_entry_get $manifest $relkey] ne $cs} {
                _base_entry_set manifest $relkey $cs $version "sync"
                set manifest_dirty 1
            }
        }

        # Step 6: Scripts the registry no longer has. The registry set this
        # sync = local files we sent that weren't "extra", plus the stale
        # files the server returned (which includes registry files missing
        # locally). Guard on a non-empty set so a degenerate or error
        # response never acts on anything.
        #
        # A record whose file is still here moves to deletedUpstream (see
        # _base_mark_deleted_upstream) and is reported: unchanged copies as
        # prunable, edited ones as kept. Only records whose file is gone too
        # are dropped. Same rule as sync_libs and dservctl's sync.
        set registry_seen [dict create]
        dict for {relkey cs} $local_relsum {
            if {![dict exists $extra_relkeys $relkey]} {
                dict set registry_seen $relkey 1
            }
        }
        foreach relkey [dict keys $seen_relkeys] {
            dict set registry_seen $relkey 1
        }
        set gone [dict create prune {} edited {} vanished {}]
        set untracked {}
        if {[dict size $registry_seen] > 0} {
            set gone [_scripts_registry_gone $sys_dir $manifest $registry_seen]
            foreach relkey [concat [dict get $gone prune] [dict get $gone edited]] {
                if {[_base_mark_deleted_upstream manifest $relkey]} {
                    set manifest_dirty 1
                }
            }
            foreach relkey [dict get $gone vanished] {
                _base_entry_unset manifest $relkey
                set manifest_dirty 1
            }
            set n [llength [dict get $gone prune]]
            if {$n > 0} {
                ess_warning "  $n script(s) of $system deleted from the registry are\
                    still here: [join [dict get $gone prune] {, }] -- remove with:\
                    dservctl scripts prune $system --dir $sys_dir" "sync"
            }
            set n [llength [dict get $gone edited]]
            if {$n > 0} {
                ess_warning "  $n script(s) of $system deleted from the registry but\
                    edited locally (kept): [join [dict get $gone edited] {, }]" "sync"
            }
            set untracked [_scripts_untracked $sys_dir $manifest $registry_seen]
            set n [llength $untracked]
            if {$n > 0} {
                ess_warning "  $n file(s) of $system have no sync record and are not in\
                    the registry (left alone): [join $untracked {, }] -- if they are\
                    copies of deleted scripts: dservctl scripts prune $system\
                    --dir $sys_dir --known LIST" "sync"
            }
        }

        if {$manifest_dirty} {
            _base_manifest_write $manifest_path $manifest
        }

        ess_info "Sync $system: $pulled pulled, $unchanged unchanged" "sync"

        # Data resources (trial banks...) by hash into the local cache, so a
        # rig synced online can run offline. Never fails the script sync.
        if {[catch {sync_resources $system $project} rerr]} {
            ess_warning "Resources for $system not synced: $rerr" "sync"
        }

        # Install viewer plugins to the viewers directory (served by dserv-agent)
        _install_viewers $system

        # Publish displaced files so workbench can warn user
        _publish_sync_displaced

        return [dict create pulled $pulled unchanged $unchanged errors $errors \
                    deleted_upstream [dict get $gone prune] \
                    deleted_upstream_edited [dict get $gone edited] \
                    untracked $untracked]
    }

    # ── Sync shared libs ──────────────────────────────────────────────
    #
    # Compares local $system_path/$project/lib/*.tm against server's
    # ess_libs table by checksum. Pulls only changed files.
    #
    # Returns dict: pulled <n> unchanged <n> errors <list>
    #
    proc sync_libs {} {
        variable system_path
        variable registry_url
        variable registry_workgroup
        variable current

        if {$registry_url eq ""} {
            error "Registry URL not configured"
        }

        set project $current(project)
        set lib_dir [file join $system_path $project lib]
        _refuse_foreign_tree "sync libs" \
            [list [_manifest_workgroup [_base_lib_manifest_path $project]]] \
            $lib_dir

        set pulled 0
        set unchanged 0
        set errors [list]

        ess_info "Syncing libs for $registry_workgroup" "sync"

        # Step 1: Get lib list with checksums (no content)
        set url "${registry_url}/api/v1/ess/libs?workgroup=${registry_workgroup}"

        if {[catch {
            set response [https_get $url]
            set data [json_to_dict $response]
        } err]} {
            ess_error "Failed to fetch lib list: $err" "sync"
            return [dict create pulled 0 unchanged 0 errors [list "lib list: $err"]]
        }

        set libs [dict get $data libs]

        # Load the lib base manifest (keys are bare filenames).
        set manifest_path [_base_lib_manifest_path $project]
        set manifest [_base_manifest_read $manifest_path]
        set manifest_dirty 0
        set registry_libs [dict create]

        # Step 2: Compare checksums and pull stale
        foreach lib $libs {
            set filename [dict get $lib filename]
            set server_checksum [dict get $lib checksum]
            dict set registry_libs $filename 1
            set name [dict get $lib name]
            set version [dict get $lib version]
            set local_file [file join $lib_dir $filename]

            # Compare
            set local_checksum ""
            if {[file exists $local_file]} {
                set local_checksum [sha256 -file $local_file]
            }

            if {$local_checksum eq $server_checksum} {
                incr unchanged
                # Seed/refresh base for the unchanged lib.
                if {[_base_entry_get $manifest $filename] ne $server_checksum} {
                    _base_entry_set manifest $filename $server_checksum $version "sync"
                    set manifest_dirty 1
                }
                continue
            }

            # 3-way decision before overwriting.
            set base_checksum [_base_entry_get $manifest $filename]
            if {$local_checksum eq ""} {
                set decision pull
            } else {
                set decision [_base_decide $base_checksum $local_checksum $server_checksum]
            }

            if {$decision eq "keep_local"} {
                ess_warning "  Keeping local lib edits (registry unchanged): $filename" "sync"
                continue
            }

            # Pull full lib content
            if {[catch {
                _lib_fetch_write $lib_dir $project $filename $name $version $decision
                incr pulled
                _base_entry_set manifest $filename $server_checksum $version "sync"
                set manifest_dirty 1
                ess_info "  Pulled lib: $filename" "sync"
            } pull_err]} {
                ess_error "  Failed to pull lib $filename: $pull_err" "sync"
                lappend errors "$filename: $pull_err"
            }
        }

        # Libs the registry no longer has (guard on a non-empty lib list so
        # an empty/error response never acts). A base entry whose file is
        # still here is KEPT: it is the only record that the file is a synced
        # copy, which `dservctl libs prune` needs to remove it safely. Only
        # entries whose file is gone too are dropped. Unchanged copies are
        # reported as prunable, edited ones as kept.
        set gone [dict create prune {} edited {} vanished {}]
        if {[llength $libs] > 0} {
            set gone [_lib_registry_gone $lib_dir $manifest $registry_libs]
            foreach fname [dict get $gone vanished] {
                _base_entry_unset manifest $fname
                set manifest_dirty 1
            }
            set n [llength [dict get $gone prune]]
            if {$n > 0} {
                ess_warning "  $n lib(s) deleted from the registry are still in lib/:\
                    [join [dict get $gone prune] {, }] -- remove with: dservctl libs prune" "sync"
            }
            set n [llength [dict get $gone edited]]
            if {$n > 0} {
                ess_warning "  $n lib(s) deleted from the registry but edited locally (kept):\
                    [join [dict get $gone edited] {, }]" "sync"
            }
        }

        if {$manifest_dirty} {
            _base_manifest_write $manifest_path $manifest
        }

        ess_info "Libs sync: $pulled pulled, $unchanged unchanged" "sync"
        return [dict create pulled $pulled unchanged $unchanged errors $errors \
                    deleted_upstream [dict get $gone prune] \
                    deleted_upstream_edited [dict get $gone edited]]
    }

    # Fetch one lib's content from the registry and write it into lib/.
    # When the 3-way decision says the local copy holds edits (conflict,
    # or cold: no ancestor to tell), it is displaced to .sync_displaced
    # first. Errors propagate; the caller owns the base manifest.
    proc _lib_fetch_write {lib_dir project filename name version decision} {
        variable registry_url
        variable registry_workgroup

        set lib_url "${registry_url}/api/v1/ess/lib/${registry_workgroup}/${name}/${version}"
        set lib_response [https_get $lib_url]
        set lib_data [json_to_dict $lib_response]
        set content [dict get $lib_data content]

        # Ensure lib directory exists
        if {![file exists $lib_dir]} {
            mkdir_matching_owner $lib_dir
        }

        set local_file [file join $lib_dir $filename]
        set lib_relpath [file join $project lib $filename]
        if {$decision eq "conflict" || $decision eq "cold"} {
            _sync_displace_file $local_file $lib_relpath
            if {$decision eq "conflict"} {
                ess_warning "  CONFLICT (local and registry both changed): $filename\
                    — local saved to .sync_displaced" "sync"
            }
        }

        set f [open $local_file w]
        puts -nonewline $f $content
        close $f
        fix_file_ownership $local_file
    }

    # ── Pull one shared lib ───────────────────────────────────────────
    #
    # sync_libs for a single file: the same registry endpoints and the
    # same 3-way rule. A lib edited here that the registry has not moved
    # past (keep_local) is refused -- there is nothing to pull, and
    # pulling would only throw the edit away; conflict/cold displace
    # the local copy to .sync_displaced before overwriting.
    #
    # Returns dict: pulled <0|1> unchanged <0|1> decision <d> errors <list>
    #
    proc sync_lib {filename} {
        variable system_path
        variable registry_url
        variable registry_workgroup
        variable current

        if {$registry_url eq ""} {
            error "Registry URL not configured"
        }
        if {$filename eq "" || [string first / $filename] >= 0 ||
            [string first \\ $filename] >= 0 || ![string match *.tm $filename]} {
            error "invalid lib name '$filename'"
        }

        set project $current(project)
        set lib_dir [file join $system_path $project lib]
        _refuse_foreign_tree "pull lib $filename" \
            [list [_manifest_workgroup [_base_lib_manifest_path $project]]] \
            $lib_dir

        set url "${registry_url}/api/v1/ess/libs?workgroup=${registry_workgroup}"
        set data [json_to_dict [https_get $url]]

        set entry {}
        foreach lib [dict get $data libs] {
            if {[dict get $lib filename] eq $filename} { set entry $lib; break }
        }
        if {$entry eq ""} {
            error "lib $filename is not on the registry"
        }
        set server_checksum [dict get $entry checksum]
        set name [dict get $entry name]
        set version [dict get $entry version]

        set manifest_path [_base_lib_manifest_path $project]
        set manifest [_base_manifest_read $manifest_path]

        set local_file [file join $lib_dir $filename]
        set local_checksum ""
        if {[file exists $local_file]} {
            set local_checksum [sha256 -file $local_file]
        }

        if {$local_checksum eq $server_checksum} {
            if {[_base_entry_get $manifest $filename] ne $server_checksum} {
                _base_entry_set manifest $filename $server_checksum $version "sync"
                _base_manifest_write $manifest_path $manifest
            }
            return [dict create pulled 0 unchanged 1 decision unchanged errors {}]
        }

        if {$local_checksum eq ""} {
            set decision pull
        } else {
            set decision [_base_decide [_base_entry_get $manifest $filename] \
                              $local_checksum $server_checksum]
        }
        if {$decision eq "keep_local"} {
            error "lib/$filename has local edits and the registry copy is\
                unchanged -- nothing to pull (push it instead)"
        }

        _lib_fetch_write $lib_dir $project $filename $name $version $decision
        _base_entry_set manifest $filename $server_checksum $version "sync"
        _base_manifest_write $manifest_path $manifest
        ess_info "  Pulled lib: $filename ($decision)" "sync"
        return [dict create pulled 1 unchanged 0 decision $decision errors {}]
    }

    # Local libs whose registry copy is gone, classified from the lib base
    # manifest (dservctl's planLibsPrune applies the same rule):
    #   prune     base entry, file present and unchanged since the sync
    #   edited    base entry, file present but edited since the sync
    #   vanished  base entry, file gone as well (the entry can be dropped)
    # A file with no base entry was never synced and is not considered.
    proc _lib_registry_gone {lib_dir manifest registry_libs} {
        set prune {}; set edited {}; set vanished {}
        foreach fname [lsort [dict keys [dict get $manifest entries]]] {
            if {[dict exists $registry_libs $fname] || [string first / $fname] >= 0} continue
            set f [file join $lib_dir $fname]
            if {![file exists $f]} {
                lappend vanished $fname
            } elseif {[sha256 -file $f] eq [_base_entry_get $manifest $fname]} {
                lappend prune $fname
            } else {
                lappend edited $fname
            }
        }
        return [dict create prune $prune edited $edited vanished $vanished]
    }

    # Synced scripts whose registry copy is gone, classified from a system's
    # base manifest -- its live entries and its deletedUpstream records --
    # by the same rule as _lib_registry_gone (dservctl: planScriptsGone):
    #   prune     record, file present and unchanged since the sync
    #   edited    record, file present but edited since the sync
    #   vanished  record, file gone as well (the record can be dropped)
    # Keys are "<file>" or "<proto>/<file>"; one that could name a path
    # outside the system dir is never considered.
    proc _scripts_registry_gone {sys_dir manifest registry_seen} {
        set recorded [dict get $manifest entries]
        if {[dict exists $manifest deletedUpstream]} {
            dict for {k e} [dict get $manifest deletedUpstream] {
                if {![dict exists $recorded $k]} { dict set recorded $k $e }
            }
        }
        set prune {}; set edited {}; set vanished {}
        foreach relkey [lsort [dict keys $recorded]] {
            if {[dict exists $registry_seen $relkey]} continue
            set parts [file split $relkey]
            if {[file pathtype $relkey] ne "relative" ||
                [lsearch -exact $parts ..] >= 0} continue
            set f [file join $sys_dir $relkey]
            if {![file exists $f]} {
                lappend vanished $relkey
            } elseif {[sha256 -file $f] eq [dict get $recorded $relkey checksum]} {
                lappend prune $relkey
            } else {
                lappend edited $relkey
            }
        }
        return [dict create prune $prune edited $edited vanished $vanished]
    }

    # Files inside the system's protocol directories (ESS's rule: <p>/<p>.tcl
    # exists) with no base record, live or deleted-upstream, that the
    # registry does not list. A sync from before deletedUpstream existed
    # dropped the record of a deleted script, leaving exactly this; so does
    # local work not yet pushed, and with no record the two cannot be told
    # apart. Reported only (dservctl's untrackedNotInRegistry; `dservctl
    # scripts prune --known` prunes the ones whose content is known).
    proc _scripts_untracked {sys_dir manifest registry_seen} {
        set out {}
        foreach proto_dir [lsort [glob -nocomplain -type d -directory $sys_dir *]] {
            set proto [file tail $proto_dir]
            if {[string match .* $proto]} continue
            if {![file isfile [file join $proto_dir $proto.tcl]]} continue
            foreach f [lsort [glob -nocomplain -type f -directory $proto_dir *]] {
                set name [file tail $f]
                if {[string match .* $name] || [string match *~ $name] ||
                    [string match *.sw? $name]} continue
                set relkey [file join $proto $name]
                if {[dict exists $registry_seen $relkey]} continue
                if {[dict exists $manifest entries $relkey]} continue
                if {[dict exists $manifest deletedUpstream $relkey]} continue
                lappend out $relkey
            }
        }
        return $out
    }

    # ── Sync all systems in workgroup ─────────────────────────────────
    #
    # Fetches workgroup manifest to discover systems, then syncs each.
    # Also syncs shared libs.
    #
    proc sync_base {{version "main"}} {
        variable registry_url
        variable registry_workgroup
        variable current

        if {$registry_url eq ""} {
            error "Registry URL not configured"
        }

        # The tree-wide check, and the one that matters most: this is what
        # initial_sync calls at boot. A per-system guard alone would miss
        # half the damage -- a system the borrowed tree does NOT contain has
        # no manifest to disagree with, so our systems would still be
        # written into their tree one clean "pull" at a time.
        _require_tree_workgroup $current(project) "sync"

        set total_pulled 0
        set total_unchanged 0
        set all_errors [list]

        ess_info "Syncing all systems for $registry_workgroup" "sync"

        # Sync shared libs first (systems may depend on them)
        set lib_result [sync_libs]
        incr total_pulled    [dict get $lib_result pulled]
        incr total_unchanged [dict get $lib_result unchanged]
        foreach e [dict get $lib_result errors] {
            lappend all_errors "libs: $e"
        }

        # Get workgroup manifest to discover system names
        set url "${registry_url}/api/v1/ess/manifest/${registry_workgroup}?version=${version}"

        if {[catch {
            set response [https_get $url]
            set data [json_to_dict $response]
        } err]} {
            error "Failed to fetch workgroup manifest: $err"
        }

        foreach sys_manifest [dict get $data systems] {
            set sys_name [dict get $sys_manifest system]

            set result [sync_system $sys_name $version]

            incr total_pulled    [dict get $result pulled]
            incr total_unchanged [dict get $result unchanged]
            foreach e [dict get $result errors] {
                lappend all_errors "$sys_name: $e"
            }
        }

        set nerr [llength $all_errors]
        ess_info "Full sync: $total_pulled pulled, $total_unchanged unchanged, $nerr errors" "sync"

        return [dict create \
            pulled $total_pulled \
            unchanged $total_unchanged \
            errors $all_errors]
    }

    # ── List local lib modules ──────────────────────────────────────
    #
    # Returns a JSON array of {name, version, filename} for all .tm
    # files in the lib directory. Delegates to get_lib_files for the
    # file listing (defined in ess-2.0.tm).
    #
    proc list_libs {} {
        set files [get_lib_files]

        set result [list]
        foreach filename $files {
            set match [regexp {^(.+)-(\d+[\.\d]*)\.tm$} $filename -> name version]
            if {$match} {
                lappend result "{\"name\":\"$name\",\"version\":\"$version\",\"filename\":\"$filename\"}"
            } else {
                set name [file rootname $filename]
                lappend result "{\"name\":\"$name\",\"version\":\"\",\"filename\":\"$filename\"}"
            }
        }

        return "\[[join $result ,]\]"
    }

    # ── Read a lib file ──────────────────────────────────────────────
    #
    # Returns content of a lib .tm file via get_lib_file_content
    # (defined in ess-2.0.tm).
    #
    proc read_lib {filename} {
        return [get_lib_file_content $filename]
    }

    # ── Save a lib file ──────────────────────────────────────────────
    #
    # Delegates to save_lib_file (ess-2.0.tm) which handles
    # validation, backup creation, and ownership.
    #
    proc save_lib {filename content} {
        return [save_lib_file $filename $content]
    }

    # ── Commit a lib from base to registry ───────────────────────────
    #
    # Reads the base lib file and PUTs it to the registry.
    #
    proc commit_lib {filename {comment ""} {user_override ""}} {
        variable system_path
        variable registry_url
        variable registry_workgroup
        variable current

        if {$registry_url eq ""} {
            error "Registry URL not configured"
        }
        if {$registry_workgroup eq ""} {
            error "Workgroup not configured"
        }

        set project $current(project)
        # Pushing has the same pair requirement as pulling, pointed the
        # other way: a lib read out of a borrowed tree would be committed
        # into THIS rig's workgroup under its own name.
        _refuse_foreign_tree "commit $filename" \
            [list [_manifest_workgroup [_base_lib_manifest_path $project]]] \
            [file join $system_path $project lib]

        set base_file [file join $system_path $project lib $filename]
        if {![file exists $base_file]} {
            error "No base lib file: $filename"
        }

        set f [open $base_file r]
        set content [read $f]
        close $f

        # Parse name-version from filename
        set name $filename
        set version "1.0"
        if {[regexp {^(.+)-(\d+[\.\d]*)\.tm$} $filename -> n v]} {
            set name $n
            set version $v
        }

        # Identify user
        set user $user_override
        if {$user eq ""} {
            if {[info exists ::ess::editor_user] && $::ess::editor_user ne ""} {
                set user $::ess::editor_user
            } elseif {[info exists ::env(USER)]} {
                set user $::env(USER)
            }
        }

        # Check role
        if {$user ne ""} {
            set role [_get_user_role $user]
            if {$role eq "viewer"} {
                error "User '$user' has role 'viewer' and cannot commit to registry"
            }
        }

        if {$comment eq ""} {
            set comment "committed from dserv"
        }

        set url "${registry_url}/api/v1/ess/lib/${registry_workgroup}/${name}/${version}"

        set body [dict_to_json [dict create \
            content $content \
            updatedBy $user]]

        if {[catch {
            set response [https_put $url $body]
        } err]} {
            ess_error "Failed to commit lib $filename to registry: $err" "sync"
            error "Commit failed: $err"
        }

        # The push IS a sync point: advance the base so the Sync badge
        # (scripts::dirty) stops counting this lib as unpushed. Without
        # this, a lib pushed alongside a system's scripts stayed dirty
        # until the next pull re-seeded its base entry.
        catch { _base_lib_advance $filename $version $user }

        ess_info "Committed lib $filename to registry ($registry_workgroup)" "sync"
        return "success"
    }

    # ── Seed/push all local libs to registry ──────────────────────────
    #
    # Reads every .tm file from the local lib/ directory and PUTs it
    # to the registry.  Creates new entries or updates existing ones.
    # Compares checksums first so unchanged files are skipped.
    #
    # Optional workgroup arg overrides the configured workgroup,
    # allowing:  ess::seed_libs _templates   (to re-seed templates)
    #
    # Use -force to push all files regardless of checksum match:
    #   ess::seed_libs -force
    #   ess::seed_libs -force _templates
    #
    # Returns dict: pushed <n> unchanged <n> skipped <n> errors <list>
    #
    proc seed_libs {args} {
        variable system_path
        variable registry_url
        variable registry_workgroup
        variable current

        if {$registry_url eq ""} {
            error "Registry URL not configured"
        }

        # Parse args: optional -force flag and optional workgroup
        set force 0
        set target_workgroup ""
        foreach arg $args {
            if {$arg eq "-force"} {
                set force 1
            } else {
                set target_workgroup $arg
            }
        }

        set wg $registry_workgroup
        if {$target_workgroup ne ""} {
            set wg $target_workgroup
        }
        if {$wg eq ""} {
            error "Workgroup not configured"
        }

        set project $current(project)
        set lib_dir [file join $system_path $project lib]

        if {![file isdirectory $lib_dir]} {
            error "Lib directory not found: $lib_dir"
        }

        # Get current registry checksums for comparison
        set reg_checksums [dict create]
        if {[catch {
            set resp [https_get "${registry_url}/api/v1/ess/libs?workgroup=${wg}"]
            set data [json_to_dict $resp]
            foreach lib [dict get $data libs] {
                set fn [dict get $lib filename]
                dict set reg_checksums $fn [dict get $lib checksum]
            }
        }]} {
            # No existing libs or fetch failed — push everything
        }

        set pushed 0
        set unchanged 0
        set skipped 0
        set errors [list]

        ess_info "Seeding libs from $lib_dir to $wg" "sync"

        foreach f [lsort [glob -nocomplain -directory $lib_dir *.tm]] {
            set filename [file tail $f]

            # Parse name-version.tm
            if {![regexp {^(.+)-([0-9]+[._][0-9]+)\.tm$} $filename -> name version]} {
                ess_debug "  Skipping $filename (doesn't match pattern)" "sync"
                incr skipped
                continue
            }
            # Normalize underscores to dots for registry
            set version [string map {_ .} $version]

            # Compare checksum — skip if unchanged (unless -force)
            set local_checksum [sha256 -file $f]
            # Registry stores filename with dots (planko-3.0.tm)
            set reg_filename "${name}-${version}.tm"
            if {!$force && [dict exists $reg_checksums $reg_filename]} {
                if {$local_checksum eq [dict get $reg_checksums $reg_filename]} {
                    incr unchanged
                    continue
                }
            }

            # Read local content
            if {[catch {
                set fh [open $f r]
                set content [read $fh]
                close $fh
            } read_err]} {
                ess_error "  Failed to read $filename: $read_err" "sync"
                lappend errors "$filename: $read_err"
                continue
            }

            # Identify who is pushing
            set user "seed"
            if {[info exists ::env(USER)]} {
                set user $::env(USER)
            }

            # PUT to registry
            set url "${registry_url}/api/v1/ess/lib/${wg}/${name}/${version}"
            set body [dict_to_json [dict create content $content updatedBy $user]]

            if {[catch {
                set response [https_put $url $body]
                incr pushed
                # Only the configured workgroup's base manifest describes
                # this tree — a seed aimed elsewhere (ess::seed_libs
                # _templates) must not touch it.
                if {$wg eq $registry_workgroup} {
                    catch { _base_lib_advance $filename $version $user }
                }
                ess_info "  Pushed: $filename" "sync"
            } put_err]} {
                ess_error "  Failed to push $filename: $put_err" "sync"
                lappend errors "$filename: $put_err"
            }
        }

        ess_info "Seed libs: $pushed pushed, $unchanged unchanged, $skipped skipped" "sync"
        return [dict create pushed $pushed unchanged $unchanged skipped $skipped errors $errors]
    }

    # ── Helper: map internal type to registry API type + protocol ────
    #
    # Internal names: sys_extract, sys_analyze, proto_extract
    # Registry API expects: extract, analyze, extract (with protocol)
    #
    proc _registry_type_mapping {type current_protocol} {
        switch $type {
            sys_extract {
                return [list extract "_"]
            }
            sys_analyze {
                return [list analyze "_"]
            }
            proto_extract {
                return [list extract $current_protocol]
            }
            system {
                return [list system "_"]
            }
            default {
                return [list $type $current_protocol]
            }
        }
    }

    # ── Helper: install viewer plugins to web-accessible directory ────
    #
    # After sync, copies any *_viewer.js files from the system directory
    # to {www_path}/viewers/ where dg_viewer.html can find them.
    # The target filename is {system}.js so the HTML can load via
    # import('./viewers/{system}.js').
    #
    # Uses www_path from dserv (set via -w flag or config) or the
    # viewers_dir variable if explicitly configured.
    #
    proc _install_viewers {system} {
        variable system_path
        variable viewers_dir
        variable current

        # Determine target directory. Priority:
        #   1. Explicit viewers_dir variable (if configured)
        #   2. system/www_path datapoint (published by TclServer, available
        #      from any subprocess via dservGet — more reliable than the
        #      www_path Tcl command which may not be bound in subprocess
        #      interps)
        set target_dir $viewers_dir
        if {$target_dir eq ""} {
            set wp ""
            catch {set wp [dservGet system/www_path]}
            if {$wp eq ""} {
                # Last-ditch fallback: try www_path command (main interp only)
                catch {set wp [www_path]}
            }
            if {$wp eq ""} {
                ess_warning "  _install_viewers: www_path not available (checked dservGet system/www_path and www_path command)" "sync"
                return
            }
            set target_dir [file join $wp viewers]
        }

        set project $current(project)
        set sys_dir [file join $system_path $project $system]

        # Find all candidate viewer files first (system-level and protocol-level)
        set candidates [list]
        foreach viewer_file [glob -nocomplain [file join $sys_dir *_viewer.js]] {
            lappend candidates [list $viewer_file "${system}.js"]
        }
        foreach proto_dir [glob -nocomplain -type d [file join $sys_dir *]] {
            set proto [file tail $proto_dir]
            foreach viewer_file [glob -nocomplain [file join $proto_dir *_viewer.js]] {
                lappend candidates [list $viewer_file "${system}_${proto}.js"]
            }
        }

        if {[llength $candidates] == 0} {
            return
        }

        ess_info "  _install_viewers: target_dir=$target_dir ([llength $candidates] file(s))" "sync"

        # Make target directory if needed
        if {![file exists $target_dir]} {
            if {[catch {file mkdir $target_dir} mk_err]} {
                ess_warning "  Could not create $target_dir: $mk_err" "sync"
                return
            }
        }

        # Copy each viewer file
        foreach c $candidates {
            lassign $c src dst_name
            set target [file join $target_dir $dst_name]
            if {[catch {file copy -force $src $target} err]} {
                ess_warning "  Could not install viewer $src -> $target: $err" "sync"
            } else {
                ess_info "  Installed viewer: $target" "sync"
            }
        }
    }

    # ── Helper: map script type to filename ───────────────────────────
    proc _script_filename {system protocol type} {
        if {$protocol eq ""} {
            switch $type {
                system  { return "${system}.tcl" }
                extract { return "${system}_extract.tcl" }
                viewer  { return "${system}_viewer.js" }
                default { return "${system}_${type}.tcl" }
            }
        } else {
            switch $type {
                protocol { return "${protocol}.tcl" }
                viewer   { return "${protocol}_viewer.js" }
                default  { return "${protocol}_${type}.tcl" }
            }
        }
    }

    # ── Helper: look up a user's role from the registry ───────────
    #
    # Returns role string (admin, editor, viewer) or "" if unknown.
    # Failures are non-fatal — returns "" so commit proceeds
    # (server will enforce if needed).
    #
    proc _get_user_role {username} {
        variable registry_url
        variable registry_workgroup

        if {$registry_url eq "" || $registry_workgroup eq ""} {
            return ""
        }

        set url "${registry_url}/api/v1/ess/user/${registry_workgroup}/${username}"

        if {[catch {
            set response [https_get $url]
            set role [json_get $response role]
            return $role
        } err]} {
            ess_debug "Could not fetch role for $username: $err" "sync"
            return ""
        }
    }

    # ── Scaffold: create new protocol ─────────────────────────────
    #
    # Creates a new protocol in the registry by cloning an existing one
    # or generating from a skeleton (if from_protocol is empty).
    # After creation, syncs the system locally so the new files appear.
    #
    # Usage:
    #   ess::scaffold_protocol new_proto -from colormatch
    #   ess::scaffold_protocol new_proto                    ;# skeleton
    #   ess::scaffold_protocol new_proto -from colormatch -system match_to_sample
    #
    # Returns dict: system, protocols, scripts, forkedFrom
    #
    proc scaffold_protocol {new_protocol args} {
        variable registry_url
        variable registry_workgroup
        variable current

        if {$registry_url eq ""} {
            error "Registry URL not configured (use ess::registry_configure -url ...)"
        }
        if {$registry_workgroup eq ""} {
            error "Workgroup not configured (use ess::registry_configure -workgroup ...)"
        }

        # Parse options
        set from_protocol ""
        set system ""
        set description ""
        foreach {key val} $args {
            switch -- $key {
                -from        { set from_protocol $val }
                -system      { set system $val }
                -description { set description $val }
                default      { error "Unknown option: $key (use -from, -system, -description)" }
            }
        }

        # Default to current system
        if {$system eq ""} {
            if {$current(system) eq ""} {
                error "No system specified and no system loaded"
            }
            set system $current(system)
        }

        # Identify user
        set user "scaffold"
        if {[info exists ::env(USER)]} {
            set user $::env(USER)
        }

        # Build request
        set request [dict create \
            workgroup $registry_workgroup \
            system    $system \
            protocol  $new_protocol \
            createdBy $user]

        if {$from_protocol ne ""} {
            dict set request fromProtocol $from_protocol
        }
        if {$description ne ""} {
            dict set request description $description
        }

        set url "${registry_url}/api/v1/ess/scaffold/protocol"
        set body [dict_to_json $request]

        ess_info "Scaffolding protocol $new_protocol in $system (from: [expr {$from_protocol ne {} ? $from_protocol : {skeleton}}])" "scaffold"

        if {[catch {
            set response [https_post $url $body]
        } err]} {
            ess_error "Scaffold failed: $err" "scaffold"
            error "Scaffold failed: $err"
        }

        # Parse response
        set success [json_get $response success]
        if {$success ne "true"} {
            set errmsg [json_get $response error]
            ess_error "Scaffold failed: $errmsg" "scaffold"
            error "Scaffold failed: $errmsg"
        }

        set result_system  [json_get $response result.system]
        set result_scripts [json_get $response result.scripts]
        set result_forked  [json_get $response result.forkedFrom]

        ess_info "Created protocol $new_protocol ($result_scripts scripts, forked from $result_forked)" "scaffold"

        # Sync locally so the new files appear on disk
        ess_info "Syncing $system to pull new protocol files..." "scaffold"
        set sync_result [sync_system $system]

        return [dict create \
            system     $result_system \
            protocol   $new_protocol \
            scripts    $result_scripts \
            forkedFrom $result_forked \
            sync       $sync_result]
    }

    # ── Scaffold: delete protocol ─────────────────────────────────
    #
    # Removes a protocol and all its scripts from the registry,
    # then removes the local protocol directory.
    #
    # Usage:
    #   ess::delete_protocol testmatch
    #   ess::delete_protocol testmatch -system match_to_sample
    #
    proc delete_protocol {protocol args} {
        variable registry_url
        variable registry_workgroup
        variable system_path
        variable current

        if {$registry_url eq ""} {
            error "Registry URL not configured"
        }
        if {$registry_workgroup eq ""} {
            error "Workgroup not configured"
        }

        set system ""
        foreach {key val} $args {
            switch -- $key {
                -system { set system $val }
                default { error "Unknown option: $key" }
            }
        }

        if {$system eq ""} {
            if {$current(system) eq ""} {
                error "No system specified and no system loaded"
            }
            set system $current(system)
        }

        set request [dict create \
            workgroup $registry_workgroup \
            system    $system \
            protocol  $protocol]

        set url "${registry_url}/api/v1/ess/scaffold/protocol"
        set body [dict_to_json $request]

        ess_info "Deleting protocol $protocol from $system" "scaffold"

        if {[catch {
            set response [https_delete $url $body]
        } err]} {
            ess_error "Delete failed: $err" "scaffold"
            error "Delete failed: $err"
        }

        set deleted [json_get $response deleted]
        ess_info "Deleted protocol $protocol from registry ($deleted scripts removed)" "scaffold"

        # Remove local protocol directory
        set project $current(project)
        set proto_dir [file join $system_path $project $system $protocol]
        if {[file exists $proto_dir]} {
            file delete -force $proto_dir
            ess_info "Removed local directory $proto_dir" "scaffold"
        }

        return [dict create protocol $protocol deleted $deleted]
    }

    # ── Scaffold: delete system ───────────────────────────────────
    #
    # Removes a system and all its scripts from the registry,
    # then removes the local system directory.
    #
    # Usage:
    #   ess::delete_system prf
    #
    proc delete_system {system} {
        variable registry_url
        variable registry_workgroup
        variable system_path
        variable current

        if {$registry_url eq ""} {
            error "Registry URL not configured"
        }
        if {$registry_workgroup eq ""} {
            error "Workgroup not configured"
        }

        set request [dict create \
            workgroup $registry_workgroup \
            system    $system]

        set url "${registry_url}/api/v1/ess/scaffold/system"
        set body [dict_to_json $request]

        ess_info "Deleting system $system" "scaffold"

        if {[catch {
            set response [https_delete $url $body]
        } err]} {
            ess_error "Delete system failed: $err" "scaffold"
            error "Delete system failed: $err"
        }

        set deleted_scripts [json_get $response deletedScripts]
        ess_info "Deleted system $system from registry ($deleted_scripts scripts removed)" "scaffold"

        # Remove local system directory
        set project $current(project)
        set sys_dir [file join $system_path $project $system]
        if {[file exists $sys_dir]} {
            file delete -force $sys_dir
            ess_info "Removed local directory $sys_dir" "scaffold"
        }

        return [dict create system $system deletedScripts $deleted_scripts]
    }

    # ── Delete script: remove a single script from the registry ────
    #
    # Removes one script (by type) from the registry and optionally
    # removes the local base-layer file.
    #
    # Usage:
    #   ess::delete_script protocol          ;# delete current protocol script
    #   ess::delete_script stim              ;# delete stim script
    #   ess::delete_script extract -protocol mymatch  ;# specific protocol extract
    #   ess::delete_script system -system prf         ;# explicit system
    #
    proc delete_script {type args} {
        variable registry_url
        variable registry_workgroup
        variable registry_checksums
        variable system_path
        variable current

        if {$registry_url eq ""} {
            error "Registry URL not configured"
        }
        if {$registry_workgroup eq ""} {
            error "Workgroup not configured"
        }
        if {$current(system) eq ""} {
            error "No system loaded"
        }

        # Parse optional overrides
        set system $current(system)
        set protocol ""
        foreach {key val} $args {
            switch -- $key {
                -system   { set system $val }
                -protocol { set protocol $val }
                default   { error "Unknown option: $key (use -system or -protocol)" }
            }
        }

        # Map local type name to registry API type and protocol
        lassign [_registry_type_mapping $type $current(protocol)] api_type api_protocol

        # Allow explicit -protocol to override
        if {$protocol ne ""} {
            set api_protocol $protocol
        }

        set url "${registry_url}/api/v1/ess/script/${registry_workgroup}/${system}/${api_protocol}/${api_type}"

        ess_info "Deleting script $type ($api_type) from $system/$api_protocol" "sync"

        if {[catch {
            set response [https_delete $url ""]
        } err]} {
            ess_error "Delete script failed: $err" "sync"
            error "Delete script failed: $err"
        }

        # Clear cached checksum for this type
        if {[dict exists $registry_checksums $type]} {
            dict unset registry_checksums $type
        }

        # Remove local base file if it exists
        # Use explicit system/protocol to build path (not current-system context)
        set project $current(project)
        if {$api_protocol eq "_" || $api_protocol eq ""} {
            set filename [_script_filename $system "" $api_type]
            set base_file [file join $system_path $project $system $filename]
        } else {
            set filename [_script_filename $system $api_protocol $api_type]
            set base_file [file join $system_path $project $system $api_protocol $filename]
        }
        if {[file exists $base_file]} {
            file delete $base_file
            ess_info "Removed local file $base_file" "sync"
        }

        # Drop the base-manifest entry so it doesn't linger as a phantom.
        # (delete_system/delete_protocol remove the whole dir, taking the
        # manifest with it; a single-script delete must prune by hand.)
        set manifest_path [_base_manifest_path $project $system]
        if {[file exists $manifest_path]} {
            if {$api_protocol eq "_" || $api_protocol eq ""} {
                set relkey $filename
            } else {
                set relkey [file join $api_protocol $filename]
            }
            set manifest [_base_manifest_read $manifest_path]
            _base_entry_unset manifest $relkey
            _base_manifest_write $manifest_path $manifest
        }

        ess_info "Deleted script $api_type from registry" "sync"
        return [dict create type $api_type protocol $api_protocol deleted 1]
    }


    # ── Scaffold: list available protocols to clone ───────────────
    #
    # Returns info about what's available for scaffolding in a system.
    #
    # Usage:
    #   ess::scaffold_info                              ;# current system
    #   ess::scaffold_info -system match_to_sample
    #
    proc scaffold_info {args} {
        variable registry_url
        variable registry_workgroup
        variable current

        if {$registry_url eq ""} {
            error "Registry URL not configured"
        }

        set system ""
        foreach {key val} $args {
            switch -- $key {
                -system { set system $val }
                default { error "Unknown option: $key" }
            }
        }

        if {$system eq ""} {
            if {$current(system) ne ""} {
                set system $current(system)
            }
        }

        if {$system eq ""} {
            # No system — return templates only
            set url "${registry_url}/api/v1/ess/scaffold/info/"
        } else {
            set url "${registry_url}/api/v1/ess/scaffold/info/${registry_workgroup}/${system}"
        }

        if {[catch {
            set response [https_get $url]
            set data [json_to_dict $response]
        } err]} {
            ess_error "Failed to get scaffold info: $err" "scaffold"
            error "Failed to get scaffold info: $err"
        }

        return $data
    }

    # ── Scaffold: create new system ───────────────────────────────
    #
    # Creates a new system in the registry by cloning an existing one,
    # from a template, or from a built-in skeleton.
    #
    # Usage:
    #   ess::scaffold_system my_task -from match_to_sample
    #   ess::scaffold_system my_task -template match_to_sample
    #   ess::scaffold_system my_task -protocol first_proto    ;# skeleton
    #
    # Returns dict: system, protocols, scripts, forkedFrom, sync
    #
    proc scaffold_system {new_system args} {
        variable registry_url
        variable registry_workgroup

        if {$registry_url eq ""} {
            error "Registry URL not configured"
        }
        if {$registry_workgroup eq ""} {
            error "Workgroup not configured"
        }

        # Parse options
        set from_system ""
        set from_workgroup ""
        set template ""
        set protocol ""
        set description ""
        foreach {key val} $args {
            switch -- $key {
                -from          { set from_system $val }
                -from_workgroup { set from_workgroup $val }
                -template      { set template $val }
                -protocol      { set protocol $val }
                -description   { set description $val }
                default        { error "Unknown option: $key" }
            }
        }

        set user "scaffold"
        if {[info exists ::env(USER)]} {
            set user $::env(USER)
        }

        set request [dict create \
            workgroup $registry_workgroup \
            system    $new_system \
            createdBy $user]

        if {$from_system ne ""} {
            dict set request fromSystem $from_system
        }
        if {$from_workgroup ne ""} {
            dict set request fromWorkgroup $from_workgroup
        }
        if {$template ne ""} {
            dict set request template $template
        }
        if {$protocol ne ""} {
            dict set request protocol $protocol
        }
        if {$description ne ""} {
            dict set request description $description
        }

        set url "${registry_url}/api/v1/ess/scaffold/system"
        set body [dict_to_json $request]

        set source "skeleton"
        if {$from_system ne ""} {
            set source $from_system
        } elseif {$template ne ""} {
            set source "template:$template"
        }

        ess_info "Scaffolding system $new_system (from: $source)" "scaffold"

        if {[catch {
            set response [https_post $url $body]
        } err]} {
            ess_error "Scaffold system failed: $err" "scaffold"
            error "Scaffold system failed: $err"
        }

        set success [json_get $response success]
        if {$success ne "true"} {
            set errmsg [json_get $response error]
            error "Scaffold system failed: $errmsg"
        }

        set result_system  [json_get $response result.system]
        set result_scripts [json_get $response result.scripts]
        set result_forked  [json_get $response result.forkedFrom]

        ess_info "Created system $new_system ($result_scripts scripts)" "scaffold"

        # Sync locally
        ess_info "Syncing $new_system to pull files..." "scaffold"
        set sync_result [sync_system $new_system]

        return [dict create \
            system     $result_system \
            scripts    $result_scripts \
            forkedFrom $result_forked \
            sync       $sync_result]
    }
}
