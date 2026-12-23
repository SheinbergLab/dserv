# -*- mode: tcl -*-
#
# ess_scripts-1.0.tm - Script-management engine for the `scripts` subprocess
#
# Runs the registry-facing half of script management (preview, pull, push,
# diff, history) OUTSIDE the ess interp, so registry HTTP and tree hashing
# never stall the experiment interp or the main (client-serving) interp.
# Loaded by config/scriptsconf.tcl into the dedicated `scripts` subprocess.
#
# Every command returns JSON and also publishes it to a datapoint, so a
# client can either wait on `send scripts {...}` for the reply or fire the
# command with sendNoReply and consume the datapoint update:
#
#   scripts::sync_preview ?-fresh?             -> scripts/sync_preview
#   scripts::push_preview <system> ?-fresh?    -> scripts/push_preview
#   scripts::pull_all                          -> scripts/sync_result
#   scripts::pull <system> ?version?           -> scripts/sync_result
#   scripts::push <system> ?-user U? ?-comment C?
#                 ?-include_libs 0|1? ?-add 0|1?  -> scripts/push_result
#   scripts::lib_push <file.tm> ?-user U? ?-force 0|1?  -> scripts/push_result
#   scripts::lib_pull <file.tm>                -> scripts/sync_result
#   scripts::prune <system>|lib <file> ?<file>...?  -> scripts/sync_result
#   scripts::diff <system> <protocol> <type>   -> scripts/diff
#   scripts::lib_diff <filename>               -> scripts/diff
#   scripts::history <system> <protocol> <type> ?limit? -> scripts/history
#   scripts::history_diff <system> <protocol> <type> <checksum> ?<checksum2>?
#                                              -> scripts/history_diff
#   scripts::status                            -> scripts/status
#
# Preview JSON matches the shape the ess_control Sync modal expects:
# per-group {to_pull[] skipped[] extra[] gone[] gone_edited[] unchanged}
# where to_pull entries carry the 3-way decision (pull|conflict|cold) and
# skipped means keep_local. gone / gone_edited are files deleted from the
# registry since this tree synced them (unchanged / edited here); they are
# never in extra, which is files the registry has not had. push_preview: {system systemExists changed[] new[] missing[]
# unchanged libs[]}.
#
# The 3-way base-manifest machinery, file writes, and displacement all
# come from ess_sync (shared with the ess interp and dservctl); this
# module adds the workgroup-manifest cache, preview classification, the
# push engine, diff/history, and datapoint publication.
#
# Requires: dlsh (json_to_dict / dict_to_json / json_get), yajltcl,
#           ess_paths, ess_sync, and the https_* / sha256 / dserv
#           builtins present in every TclServer interp.

package require tcljson
package require yajltcl
package require ess_paths
package require ess_sync

package provide ess_scripts 1.0

# ── ess-namespace support shims ─────────────────────────────────────
#
# ess_sync's procs live in namespace ess and call logging/ownership
# helpers that ess-2.0.tm normally provides. The scripts subprocess
# deliberately does not load ess-2.0, so supply minimal equivalents.
# Guarded so loading this module inside a full ess interp changes nothing.
#
namespace eval ess {
    if {[llength [info procs ::ess::ess_log]] == 0} {
        proc ess_log {level message {category general}} {
            if {[info exists ::env(ESS_CONSOLE_LOG)] && $::env(ESS_CONSOLE_LOG)} {
                puts stderr "SCRIPTS $level: $message"
            }
            set ts [clock format [clock seconds] -format "%H:%M:%S"]
            set formatted "\[$ts\] \[$category\] $message"
            switch -- $level {
                error   { dservSet ess/errorInfo $formatted }
                warning { dservSet ess/warningInfo $formatted }
                info    { dservSet ess/infoLog $formatted }
                debug   { }
                default { dservSet ess/generalLog $formatted }
            }
        }
        proc ess_error   {message {category system}} { ess_log error $message $category }
        proc ess_warning {message {category system}} { ess_log warning $message $category }
        proc ess_info    {message {category system}} { ess_log info $message $category }
        proc ess_debug   {message {category system}} { ess_log debug $message $category }
    }
    if {[llength [info procs ::ess::mkdir_matching_owner]] == 0} {
        proc mkdir_matching_owner {dir} { ess::paths::mkdir_matching_owner $dir }
        proc fix_file_ownership {filepath} { ess::paths::fix_file_ownership $filepath }
    }
}

namespace eval scripts {

    variable state idle              ;# idle | syncing | pushing
    variable manifest_cache {}
    variable manifest_cache_key {}
    variable manifest_cache_time 0
    variable manifest_cache_ttl 60000
    variable retired {}              ;# see "Retired names"
    variable sweep_later {}          ;# {group key} pairs in use at the last sweep

    # ── Initialization ──────────────────────────────────────────────
    #
    # Feeds the ess:: state ess_sync's procs expect. Registry url and
    # workgroup were already read from ESS_REGISTRY_URL / ESS_WORKGROUP
    # by ess_sync at package load; datapoints (published by the ess
    # subprocess) are the fallback for both, re-checked at initial_sync
    # in case this subprocess started first.
    #
    proc init {} {
        if {[info exists ::env(ESS_SYSTEM_PATH)]} {
            set ::ess::system_path $::env(ESS_SYSTEM_PATH)
        } elseif {![info exists ::ess::system_path] || $::ess::system_path eq ""} {
            set ::ess::system_path /usr/local/dserv/systems
        }

        set project ess
        if {[info exists ::env(ESS_PROJECT)] && $::env(ESS_PROJECT) ne ""} {
            set project $::env(ESS_PROJECT)
        }
        catch {
            if {[dservExists ess/project]} {
                set p [dservGet ess/project]
                if {$p ne ""} { set project $p }
            }
        }
        set ::ess::current(project) $project

        _registry_from_dserv

        ess::paths::configure -system_path $::ess::system_path \
            -project $project

        # Follow project switches made in the ess subprocess.
        dservAddExactMatch ess/project
        dpointSetScript ess/project scripts::_project_changed

        catch { dservSet scripts/project $project }
        _set_state idle init
        return "project=$project system_path=$::ess::system_path\
            registry=$::ess::registry_url wg=$::ess::registry_workgroup"
    }

    proc _registry_from_dserv {} {
        if {![info exists ::ess::registry_url] || $::ess::registry_url eq ""} {
            catch {
                if {[dservExists ess/registry/url]} {
                    set ::ess::registry_url [dservGet ess/registry/url]
                }
            }
        }
        if {![info exists ::ess::registry_workgroup] || $::ess::registry_workgroup eq ""} {
            catch {
                if {[dservExists ess/registry/workgroup]} {
                    set ::ess::registry_workgroup [dservGet ess/registry/workgroup]
                }
            }
        }
    }

    proc _project_changed {name value} {
        if {$value eq ""} return
        set ::ess::current(project) $value
        ess::paths::configure -project $value
        _manifest_invalidate
        catch { dservSet scripts/project $value }
    }

    # True when offline mode is on (local/offline or DSERV_OFFLINE=1, see
    # config/dsconf.tcl) AND the target is not this box. Loopback
    # registries stay usable on an air-gapped machine. TclHttps enforces
    # the same rule at the socket layer; this check just lets callers
    # skip cleanly with a log line instead of catching an error.
    proc _offline_blocked {url} {
        if {![info exists ::env(DSERV_OFFLINE)]} { return 0 }
        set v $::env(DSERV_OFFLINE)
        if {$v eq "" || $v eq "0"} { return 0 }
        if {[regexp {^https?://(localhost|127\.[0-9.]+|\[::1\])(:|/|$)} $url]} { return 0 }
        return 1
    }

    # Deferred boot sync (armed by scriptsconf via dservAfter): dserv
    # boots on the on-disk tree; the workgroup pull lands here seconds
    # later without blocking boot, ess, or any client.
    proc initial_sync {} {
        _registry_from_dserv
        if {![info exists ::ess::registry_url] || $::ess::registry_url eq ""} {
            ess::ess_info "scripts: no registry configured — skipping initial sync" "sync"
            _health off "not configured -- no registry url/workgroup declared"
            return
        }
        if {[_offline_blocked $::ess::registry_url]} {
            ess::ess_info "scripts: offline mode — skipping initial sync" "sync"
            _health off "offline mode -- rig runs on its on-disk scripts"
            return
        }
        if {[catch { pull_all } err]} {
            ess::ess_error "scripts: initial sync failed: $err" "sync"
            _health error "initial sync failed: [string range $err 0 80]"
        }
    }

    # ── Guards / status ─────────────────────────────────────────────

    proc _require_registry {} {
        _registry_from_dserv
        if {![info exists ::ess::registry_url] || $::ess::registry_url eq ""} {
            error "Registry URL not configured"
        }
        if {![info exists ::ess::registry_workgroup] || $::ess::registry_workgroup eq ""} {
            error "Workgroup not configured"
        }
    }

    proc _ess_running {} {
        set r 0
        catch {
            if {[dservExists ess/status]} {
                set r [expr {[dservGet ess/status] eq "running"}]
            }
        }
        return $r
    }

    proc _set_state {s op} {
        variable state
        set state $s
        set obj [yajl create #auto]
        $obj map_open
        $obj string state string $s
        $obj string op string $op
        $obj string ts number [clock seconds]
        $obj map_close
        set json [$obj get]
        $obj delete
        catch { dservSet scripts/status $json }
        return $json
    }

    proc status {} {
        variable state
        return [_set_state $state status]
    }

    # The green light (scripts/health -- see settings-1.0.tm).
    # scripts/status above stays the page-facing JSON state machine; this
    # is the gear's coarse verdict on "are this rig's scripts in step with
    # the registry". Published at the sync RESULTS, not the state flaps.
    proc _health {state {detail ""}} {
        catch { dservSet scripts/health [string trim "$state $detail"] }
    }

    # ── Workgroup manifest cache ────────────────────────────────────
    #
    # GET /api/v1/ess/manifest/<wg> returns every system's script
    # checksums plus the lib checksums — everything both preview kinds
    # need — in one request. Cached with a short TTL; any operation
    # that changes registry state invalidates it.
    #
    proc _manifest_invalidate {} {
        variable manifest_cache {}
        variable manifest_cache_key {}
        variable manifest_cache_time 0
    }

    proc _manifest_fetch {{version main} {force 0}} {
        variable manifest_cache
        variable manifest_cache_key
        variable manifest_cache_time
        variable manifest_cache_ttl

        _require_registry
        set key "$::ess::registry_workgroup|$version"
        set now [clock milliseconds]
        if {!$force && $manifest_cache ne "" && $manifest_cache_key eq $key &&
            ($now - $manifest_cache_time) < $manifest_cache_ttl} {
            return $manifest_cache
        }
        set url "$::ess::registry_url/api/v1/ess/manifest/$::ess::registry_workgroup?version=$version"
        set response [https_get $url]
        # The manifest carries checksums only (no script content), so
        # json_to_dict is safe here.
        set data [json_to_dict $response]
        _retired_note $data
        set manifest_cache $data
        set manifest_cache_key $key
        set manifest_cache_time $now
        return $data
    }

    proc _manifest_libs {data} {
        set out [dict create]
        if {![dict exists $data libs]} { return $out }
        foreach lib [dict get $data libs] {
            if {[dict exists $lib filename] && [dict exists $lib checksum]} {
                dict set out [dict get $lib filename] [dict get $lib checksum]
            }
        }
        return $out
    }

    proc _manifest_find_system {data system} {
        if {[dict exists $data systems]} {
            foreach sys [dict get $data systems] {
                if {[dict exists $sys system] && [dict get $sys system] eq $system} {
                    return [list 1 $sys]
                }
            }
        }
        return [list 0 {}]
    }

    # relkey -> {protocol type filename checksum} for one manifest entry.
    proc _manifest_scripts_of {sys_entry} {
        set out [dict create]
        if {![dict exists $sys_entry scripts]} { return $out }
        foreach s [dict get $sys_entry scripts] {
            set protocol ""; set stype ""; set filename ""; set checksum ""
            catch { set protocol [dict get $s protocol] }
            catch { set stype    [dict get $s type] }
            catch { set checksum [dict get $s checksum] }
            catch { set filename [dict get $s filename] }
            if {$filename eq ""} {
                if {$stype eq ""} continue
                set filename $stype
            }
            dict set out [_relkey $protocol $filename] [dict create \
                protocol $protocol type $stype filename $filename checksum $checksum]
        }
        return $out
    }

    # Same relkey convention as ess_sync's base manifests and dservctl:
    # bare filename for system-level, protocol/filename otherwise.
    proc _relkey {protocol filename} {
        if {$protocol eq "" || $protocol eq "_" || $protocol eq "_system"} {
            return $filename
        }
        return [file join $protocol $filename]
    }

    # ── Local tree scan ─────────────────────────────────────────────
    #
    # relkey -> absolute path for every script file (.tcl/.js) in a
    # system dir: system-level files plus one level of protocol dirs.
    # Dotfiles (including .sync_base.json) and editor backups excluded.
    #
    proc _scan_local {sys_dir} {
        set out [dict create]
        if {![file isdirectory $sys_dir]} { return $out }
        foreach entry [glob -nocomplain -directory $sys_dir *] {
            set tail [file tail $entry]
            if {[string match .* $tail]} continue
            if {[file isdirectory $entry]} {
                foreach sub [glob -nocomplain -directory $entry *] {
                    if {[file isdirectory $sub]} continue
                    set name [file tail $sub]
                    if {[string match .* $name]} continue
                    if {![regexp {\.(tcl|js)$} $name]} continue
                    dict set out [file join $tail $name] $sub
                }
            } else {
                if {![regexp {\.(tcl|js)$} $tail]} continue
                dict set out $tail $entry
            }
        }
        return $out
    }

    # ── Preview classification ──────────────────────────────────────

    # ── Retired names ───────────────────────────────────────────────
    #
    # The registry keeps a list of names it no longer takes (dserv-agent's
    # ess_retired.go): every script or lib deleted there, with the checksums
    # of the versions it had, and patterns retired by hand. It comes with
    # the workgroup manifest, so it is as fresh as the manifest a caller
    # just fetched; an older registry sends none. It adds to what the base
    # records say about deleted files:
    #
    #   - copies with no sync record are recognized, by name and content;
    #   - pull_all and pull move the unedited ones to .trash without being
    #     asked (_retired_sweep), and everything a pattern names;
    #   - none of them is offered for pushing.
    #
    # Paths are <system>/<relkey> or lib/<file>.
    #
    proc _retired_note {data} {
        variable retired {}
        if {![dict exists $data retired]} return
        foreach e [dict get $data retired] {
            if {![dict exists $e path]} continue
            set sums {}; set pattern 0
            catch { set sums [dict get $e sums] }
            catch { set pattern [string is true -strict [dict get $e pattern]] }
            lappend retired [dict create path [dict get $e path] \
                pattern $pattern sums $sums]
        }
    }

    # Whether pattern names path. * and ? stay within one directory level,
    # as on the registry (string match alone would cross the /).
    proc _retired_match {pattern path} {
        set pp [split $pattern /]
        set fp [split $path /]
        if {[llength $pp] != [llength $fp]} { return 0 }
        foreach p $pp f $fp {
            if {![string match $p $f]} { return 0 }
        }
        return 1
    }

    # What the list makes of a file the registry does not have (the caller's
    # to establish). Same rule as dservctl's retiredVerdict:
    #   pattern  a pattern names it
    #   copy     a deleted file, and this is a version the registry had
    #   named    a deleted file's name, but not content we know
    #   ""       not on the list
    proc _retired_verdict {path file} {
        variable retired
        set verdict ""
        foreach e $retired {
            if {[dict get $e pattern]} {
                if {[_retired_match [dict get $e path] $path]} { return pattern }
            } elseif {[dict get $e path] eq $path} {
                set verdict named
                if {[sha256 -file $file] in [dict get $e sums]} { set verdict copy }
            }
        }
        return $verdict
    }

    # Fold the list into a {prune edited vanished} answer. files is
    # key -> path for the group's local files, server what the registry has.
    proc _retired_fold {group gone files server} {
        variable retired
        if {![llength $retired]} { return $gone }
        set prune [dict get $gone prune]
        set edited [dict get $gone edited]
        dict for {key path} $files {
            if {[dict exists $server $key]} continue
            switch -- [_retired_verdict $group/$key $path] {
                pattern - copy {
                    if {$key ni $prune} { lappend prune $key }
                    set edited [lsearch -all -inline -exact -not $edited $key]
                }
                named {
                    if {$key ni $prune && $key ni $edited} { lappend edited $key }
                }
            }
        }
        dict set gone prune [lsort $prune]
        dict set gone edited [lsort $edited]
        return $gone
    }

    # After a pull: move what the registry retired out of the tree, for the
    # named groups (default: every group on the list). Only names on the
    # list go this way, by the same rule as the dialog's Clean up; files
    # deleted from the registry before it kept a list still wait for the
    # button. A file in use is left, and tried again later (_sweep_retry).
    # Uses the manifest just fetched. Returns {cleaned errors}.
    proc _retired_sweep {data {groups {}}} {
        variable retired
        variable sweep_later
        set sweep_later [lmap p $sweep_later {
            if {![llength $groups] || [lindex $p 0] in $groups} continue
            set p
        }]
        set on_list {}
        foreach e $retired {
            lappend on_list [lindex [split [dict get $e path] /] 0]
        }
        set project $::ess::current(project)
        set cleaned 0
        set errors {}
        foreach group [lsort -unique $on_list] {
            if {[llength $groups] && $group ni $groups} continue
            if {![file isdirectory [file join $::ess::system_path $project $group]]} continue
            if {$group eq "lib"} {
                set mpath [ess::_base_lib_manifest_path $project]
                set gone [_gone_libs [_manifest_libs $data]]
            } else {
                set mpath [ess::_base_manifest_path $project $group]
                lassign [_manifest_find_system $data $group] exists sys_entry
                set server {}
                if {$exists} { set server [_manifest_scripts_of $sys_entry] }
                set gone [_gone_scripts $group $server]
            }
            set keys {}
            set busy {}
            foreach key [dict get $gone prune] {
                set file [file join $::ess::system_path $project $group $key]
                if {[_retired_verdict $group/$key $file] eq ""} continue
                if {[_sweep_in_use $group $key]} {
                    lappend busy $key
                    lappend sweep_later [list $group $key]
                } else {
                    lappend keys $key
                }
            }
            if {[llength $busy]} {
                ess::ess_info "Removed from the registry but in use here, left\
                    for later: $group/[join $busy ", $group/"]" "scripts"
            }
            if {![llength $keys]} continue
            if {[catch {
                ess::_refuse_foreign_tree "clean up $group" \
                    [list [ess::_manifest_workgroup $mpath]] $mpath
                lassign [_clean_up $group $mpath $keys] n errs
                incr cleaned $n
                lappend errors {*}$errs
            } err]} { lappend errors "$group: $err" }
        }
        return [list $cleaned $errors]
    }

    # Whether the sweep must leave a file for now. Narrower than _in_use,
    # which keeps the Clean up button off the whole loaded system: a rig
    # that always runs one system would otherwise never be cleaned. What
    # the loaded protocol may still read stays: its own directory, the
    # system's files, and the libs the system requires.
    proc _sweep_in_use {group key} {
        if {[_in_use $group $key] eq ""} { return 0 }
        if {[_ess_running] || $group eq "lib"} { return 1 }
        set parts [file split $key]
        if {[llength $parts] == 1} { return 1 }
        set protocol ""
        catch {
            if {[dservExists ess/protocol]} { set protocol [dservGet ess/protocol] }
        }
        return [expr {$protocol eq "" || [lindex $parts 0] eq $protocol}]
    }

    # From the periodic scan: once something the last sweep left is free,
    # sweep again. Asks the registry only then.
    proc _sweep_retry {} {
        variable sweep_later
        variable state
        if {$state ne "idle"} return
        foreach pair $sweep_later {
            lassign $pair group key
            if {![_sweep_in_use $group $key]} {
                _sweep_after_pull
                return
            }
        }
    }

    # The sweep as a step of pull_all / pull: never fails the pull.
    proc _sweep_after_pull {{groups {}}} {
        if {[catch { _retired_sweep [_manifest_fetch main 1] $groups } res]} {
            return [list 0 [list "clean-up: $res"]]
        }
        return $res
    }

    # Files of one group that were synced here and have since been deleted
    # from the registry: {prune {...} edited {...}}, keyed like the group's
    # base manifest. The rule is ess_sync's (and so dservctl prune's); this
    # adds when it may be asked at all:
    #   - never against an empty registry list, which is far more likely a
    #     bad response than a registry that deleted everything;
    #   - only for version main, the one the base manifest describes;
    #   - never for a system that ships with dserv (.nosync).
    # Names on the retired list count too, synced here or not; the list says
    # what was deleted, so it needs no registry list to be read against.
    #
    proc _gone_scripts {system server_scripts {version main}} {
        set none [dict create prune {} edited {} vanished {}]
        if {$version ne "main" || [_excluded $system]} { return $none }
        set project $::ess::current(project)
        set sys_dir [file join $::ess::system_path $project $system]
        set gone $none
        if {[dict size $server_scripts]} {
            set gone [ess::_scripts_registry_gone $sys_dir \
                [ess::_base_manifest_read [ess::_base_manifest_path $project $system]] \
                $server_scripts]
        }
        return [_retired_fold $system $gone [_scan_local $sys_dir] $server_scripts]
    }

    proc _gone_libs {server_libs} {
        set project $::ess::current(project)
        set lib_dir [file join $::ess::system_path $project lib]
        set gone [dict create prune {} edited {} vanished {}]
        if {[dict size $server_libs]} {
            set gone [ess::_lib_registry_gone $lib_dir \
                [ess::_base_manifest_read [ess::_base_lib_manifest_path $project]] \
                $server_libs]
        }
        set files {}
        foreach f [glob -nocomplain -directory $lib_dir *.tm] {
            dict set files [file tail $f] $f
        }
        return [_retired_fold lib $gone $files $server_libs]
    }

    proc _system_preview {system server_scripts {version main}} {
        set project $::ess::current(project)
        set sys_dir [file join $::ess::system_path $project $system]
        set local [_scan_local $sys_dir]
        set manifest [ess::_base_manifest_read [ess::_base_manifest_path $project $system]]

        set to_pull {}
        set skipped {}
        set extra {}
        set unchanged 0

        dict for {relkey info} $server_scripts {
            set reg_cs [dict get $info checksum]
            set local_cs ""
            if {[dict exists $local $relkey]} {
                set local_cs [sha256 -file [dict get $local $relkey]]
            }
            if {$local_cs eq $reg_cs} { incr unchanged; continue }
            # A missing local file is an unambiguous pull (nothing to lose).
            if {$local_cs eq ""} {
                set decision pull
            } else {
                set decision [ess::_base_decide \
                    [ess::_base_entry_get $manifest $relkey] $local_cs $reg_cs]
            }
            set entry [dict create relpath $relkey \
                protocol [dict get $info protocol] \
                type [dict get $info type] decision $decision]
            if {$decision eq "keep_local"} {
                lappend skipped $entry
            } else {
                lappend to_pull $entry
            }
        }
        set gone [_gone_scripts $system $server_scripts $version]
        set gone_all [concat [dict get $gone prune] [dict get $gone edited]]
        dict for {relkey path} $local {
            if {[dict exists $server_scripts $relkey] || $relkey in $gone_all} continue
            lappend extra $relkey
        }
        return [dict create to_pull $to_pull skipped $skipped extra $extra \
            gone [dict get $gone prune] gone_edited [dict get $gone edited] \
            unchanged $unchanged]
    }

    proc _libs_preview {server_libs} {
        set project $::ess::current(project)
        set lib_dir [file join $::ess::system_path $project lib]
        set manifest [ess::_base_manifest_read [ess::_base_lib_manifest_path $project]]

        set to_pull {}
        set skipped {}
        set unchanged 0

        dict for {filename reg_cs} $server_libs {
            set f [file join $lib_dir $filename]
            set local_cs ""
            if {[file exists $f]} { set local_cs [sha256 -file $f] }
            if {$local_cs eq $reg_cs} { incr unchanged; continue }
            if {$local_cs eq ""} {
                set decision pull
            } else {
                set decision [ess::_base_decide \
                    [ess::_base_entry_get $manifest $filename] $local_cs $reg_cs]
            }
            if {$decision eq "keep_local"} {
                lappend skipped [dict create filename $filename decision $decision]
            } else {
                lappend to_pull [dict create filename $filename decision $decision]
            }
        }
        set extra {}
        set gone [_gone_libs $server_libs]
        set gone_all [concat [dict get $gone prune] [dict get $gone edited]]
        foreach f [glob -nocomplain -directory $lib_dir *.tm] {
            set fname [file tail $f]
            if {[dict exists $server_libs $fname] || $fname in $gone_all} continue
            lappend extra $fname
        }
        return [dict create to_pull $to_pull skipped $skipped extra $extra \
            gone [dict get $gone prune] gone_edited [dict get $gone edited] \
            unchanged $unchanged]
    }

    # ── JSON emission (yajl: dict_to_json cannot express arrays of
    #    objects, so previews are built explicitly) ─────────────────

    proc _obj_array {obj items} {
        $obj array_open
        foreach item $items {
            $obj map_open
            dict for {k v} $item {
                if {$k eq "canonical"} {
                    $obj string $k bool $v
                } else {
                    $obj string $k string $v
                }
            }
            $obj map_close
        }
        $obj array_close
    }

    proc _str_array {obj items} {
        $obj array_open
        foreach s $items { $obj string $s }
        $obj array_close
    }

    proc _group_json {obj p} {
        $obj map_open
        $obj string to_pull
        _obj_array $obj [dict get $p to_pull]
        $obj string skipped
        _obj_array $obj [dict get $p skipped]
        $obj string extra
        _str_array $obj [dict get $p extra]
        $obj string gone
        _str_array $obj [dict get $p gone]
        $obj string gone_edited
        _str_array $obj [dict get $p gone_edited]
        $obj string unchanged number [dict get $p unchanged]
        $obj map_close
    }

    # Generic flat result -> JSON + datapoint. Integer values and the
    # errors list are typed; everything else is a string.
    proc _publish_result {dpname d} {
        set obj [yajl create #auto]
        $obj map_open
        dict for {k v} $d {
            if {$k eq "errors"} {
                $obj string errors
                _str_array $obj $v
            } elseif {[string is integer -strict $v] && [string length $v] < 10} {
                $obj string $k number $v
            } else {
                $obj string $k string $v
            }
        }
        $obj string ts number [clock seconds]
        $obj map_close
        set json [$obj get]
        $obj delete
        catch { dservSet scripts/$dpname $json }
        return $json
    }

    # ── Pull preview (whole workgroup: shared libs + every system) ──

    proc sync_preview {args} {
        set version main
        set force 0
        foreach a $args {
            switch -- $a {
                -fresh - -force { set force 1 }
                default         { set version $a }
            }
        }
        _require_registry
        set data [_manifest_fetch $version $force]

        set libs_p [_libs_preview [_manifest_libs $data]]
        set systems [dict create]
        if {[dict exists $data systems]} {
            foreach sys_m [dict get $data systems] {
                if {![dict exists $sys_m system]} continue
                set name [dict get $sys_m system]
                dict set systems $name \
                    [_system_preview $name [_manifest_scripts_of $sys_m] $version]
            }
        }

        set obj [yajl create #auto]
        $obj map_open
        $obj string workgroup string $::ess::registry_workgroup
        $obj string version string $version
        $obj string ts number [clock seconds]
        $obj string libs
        _group_json $obj $libs_p
        $obj string systems
        $obj map_open
        dict for {name p} $systems {
            $obj string $name
            _group_json $obj $p
        }
        $obj map_close
        $obj map_close
        set json [$obj get]
        $obj delete
        catch { dservSet scripts/sync_preview $json }
        return $json
    }

    # ── Push scan / preview ─────────────────────────────────────────
    #
    # The registry names scripts by (protocol, type) and derives the
    # filename from convention, so only conventionally-named local files
    # can round-trip. New files that don't match the convention are
    # listed with canonical=false and skipped at push time.
    #
    proc _derive_proto_type {system relkey} {
        set parts [file split $relkey]
        if {[llength $parts] == 1} {
            set fname [lindex $parts 0]
            set base [file rootname $fname]
            if {[string match *_viewer $base]}  { return [list "" viewer] }
            # <system>_<type>.tcl: extract, analyze, or a build script. Any
            # other name comes back as "system", which _script_filename turns
            # into another filename, so it counts as not canonical.
            if {[string first "${system}_" $base] == 0} {
                return [list "" [string range $base [string length "${system}_"] end]]
            }
            return [list "" system]
        }
        lassign $parts proto fname
        set base [file rootname $fname]
        if {$base eq $proto} { return [list $proto protocol] }
        if {[string match *_viewer $base]} { return [list $proto viewer] }
        if {[string first "${proto}_" $base] == 0} {
            return [list $proto [string range $base [string length "${proto}_"] end]]
        }
        return [list $proto $base]
    }

    # A dserv-agent without systemScripts in its manifest files a
    # system-level script of any other type under <system>.tcl, and rigs
    # that sync it lose their system script: never send it one.
    proc _registry_takes {data protocol type} {
        if {$protocol ne "" || $type in {system extract analyze viewer}} { return 1 }
        return [expr {[dict exists $data systemScripts] &&
                      [string is true -strict [dict get $data systemScripts]]}]
    }

    proc _push_scan {system {version main} {force 0}} {
        set data [_manifest_fetch $version $force]
        set project $::ess::current(project)
        set sys_dir [file join $::ess::system_path $project $system]

        lassign [_manifest_find_system $data $system] exists sys_entry
        set server_scripts [dict create]
        if {$exists} { set server_scripts [_manifest_scripts_of $sys_entry] }

        set local [_scan_local $sys_dir]
        set changed {}
        set new {}
        set missing {}
        set unchanged 0

        dict for {relkey info} $server_scripts {
            if {![dict exists $local $relkey]} {
                lappend missing $relkey
                continue
            }
            set local_cs [sha256 -file [dict get $local $relkey]]
            if {$local_cs eq [dict get $info checksum]} {
                incr unchanged
            } else {
                lappend changed [dict create relkey $relkey \
                    protocol [dict get $info protocol] \
                    type [dict get $info type] \
                    filename [dict get $info filename] \
                    checksum [dict get $info checksum]]
            }
        }

        # Scripts the registry deleted since this tree synced them are not
        # push candidates: a rig must not send a deleted script back. The
        # base records them in deletedUpstream (ess_sync's sync_system); a
        # live entry the registry no longer lists means the same thing on
        # a tree not synced since the delete (main only: the base is not
        # per-version). Same rule as dservctl push --add
        # (deletedUpstreamKeys). Reported, never pushed.
        set manifest [ess::_base_manifest_read \
            [ess::_base_manifest_path $project $system]]
        set deleted_upstream {}

        set sys_complete [file exists [file join $sys_dir ${system}.tcl]]
        dict for {relkey path} $local {
            if {[dict exists $server_scripts $relkey]} continue
            if {[ess::_base_deleted_upstream $manifest $relkey] ||
                ($exists && $version eq "main" &&
                 [dict exists $manifest entries $relkey]) ||
                ($version eq "main" &&
                 [_retired_verdict $system/$relkey $path] ne "")} {
                lappend deleted_upstream $relkey
                continue
            }
            # Fragments of incomplete protocols/systems are not push
            # candidates (they stay visible as local-only in the sync
            # preview): the protocol file must exist before its other
            # scripts can go up.
            if {!$sys_complete} continue
            set parts [file split $relkey]
            if {[llength $parts] == 2} {
                set p0 [lindex $parts 0]
                if {![file exists [file join $sys_dir $p0 ${p0}.tcl]]} continue
            }
            lassign [_derive_proto_type $system $relkey] proto stype
            set fname [file tail $relkey]
            set canonical [expr {[ess::_script_filename $system $proto $stype] eq $fname
                                 && [_registry_takes $data $proto $stype]}]
            lappend new [dict create relkey $relkey protocol $proto type $stype \
                filename $fname checksum "" canonical $canonical]
        }

        # Dependent shared libs with local changes (see _lib_closure).
        # The registry's lib PUT is a blind overwrite, so each one passes
        # the same guard as a single-lib push (_lib_push_check): libs the
        # registry has moved past this rig's base are held back, with the
        # reason, instead of riding along. No -force here -- a cold lib
        # goes up only through its own confirmed push.
        set libs {}
        set libs_held {}
        set closure [_lib_closure $system]
        if {[llength $closure]} {
            set server_libs [_manifest_libs $data]
            set lib_status [_lib_local_status $server_libs]
            foreach fname $closure {
                if {![dict exists $lib_status $fname]} continue
                set st [dict get $lib_status $fname]
                if {$st eq "modified" || $st eq "local_only"} {
                    if {[catch {_lib_push_check $fname $server_libs 0} why]} {
                        lappend libs_held [dict create filename $fname reason $why]
                    } else {
                        lappend libs $fname
                    }
                }
            }
        }

        return [dict create exists $exists changed $changed new $new \
            missing $missing unchanged $unchanged libs $libs libs_held $libs_held \
            deleted_upstream $deleted_upstream]
    }

    proc push_preview {system args} {
        if {[_excluded $system]} {
            error "'$system' ships with dserv (systems/$system/.nosync) --\
                   it is not local work to push. Delete that file if this rig\
                   has deliberately forked it."
        }
        set version main
        set force 0
        foreach a $args {
            switch -- $a {
                -fresh - -force { set force 1 }
                default         { set version $a }
            }
        }
        _require_registry
        set p [_push_scan $system $version $force]

        set obj [yajl create #auto]
        $obj map_open
        $obj string system string $system
        $obj string systemExists bool [dict get $p exists]
        $obj string changed
        _obj_array $obj [dict get $p changed]
        $obj string new
        _obj_array $obj [dict get $p new]
        $obj string missing
        _str_array $obj [dict get $p missing]
        $obj string deletedUpstream
        _str_array $obj [dict get $p deleted_upstream]
        $obj string unchanged number [dict get $p unchanged]
        $obj string libs
        _str_array $obj [dict get $p libs]
        $obj string libs_held
        _obj_array $obj [dict get $p libs_held]
        $obj string ts number [clock seconds]
        $obj map_close
        set json [$obj get]
        $obj delete
        catch { dservSet scripts/push_preview $json }
        return $json
    }

    # ── System -> shared-lib dependency closure ─────────────────────
    #
    # Push is scoped to one system but shared libs live in the project
    # lib/ dir. Offer only the libs the system actually loads: scan its
    # scripts for `package require`, keep names a project lib provides,
    # resolve each to the file Tcl would load, and recurse through those
    # libs' own requires (planko-3.0 requires thread_pool, which no
    # system names directly).
    #
    proc _lib_files_by_name {lib_dir} {
        set out [dict create]
        foreach f [glob -nocomplain -directory $lib_dir *.tm] {
            set fname [file tail $f]
            if {[regexp {^(.+)-(\d[\d.]*)\.tm$} $fname -> name version]} {
                dict lappend out $name [list $version $fname]
            }
        }
        return $out
    }

    # Tcl's rule: highest version with the same major that satisfies the
    # request (exact when -exact). Empty request takes the highest.
    proc _resolve_lib {versions req exact} {
        set best ""
        set best_v ""
        foreach entry $versions {
            lassign $entry v fname
            if {$req ne ""} {
                if {$exact} {
                    if {[package vcompare $v $req] != 0} continue
                } else {
                    if {[lindex [split $v .] 0] ne [lindex [split $req .] 0]} continue
                    if {[package vcompare $v $req] < 0} continue
                }
            }
            if {$best_v eq "" || [package vcompare $v $best_v] > 0} {
                set best_v $v
                set best $fname
            }
        }
        return $best
    }

    # {name version exact} triples; comment-only lines skipped so doc
    # examples don't register as dependencies.
    proc _scan_requires {path} {
        set found {}
        if {[catch {
            set f [open $path r]
            set content [read $f]
            close $f
        }]} { return $found }
        set re {package\s+require\s+(-exact\s+)?([A-Za-z_][\w:]*)\s*([0-9][\w.]*)?}
        foreach line [split $content \n] {
            if {[string index [string trimleft $line] 0] eq "#"} continue
            foreach {- exact name version} [regexp -all -inline $re $line] {
                lappend found [list $name $version [expr {$exact ne ""}]]
            }
        }
        return $found
    }

    proc _lib_closure {system} {
        set project $::ess::current(project)
        set lib_dir [file join $::ess::system_path $project lib]
        set by_name [_lib_files_by_name $lib_dir]
        if {[dict size $by_name] == 0} { return {} }

        set pending {}
        dict for {relkey path} [_scan_local [file join $::ess::system_path $project $system]] {
            if {[string match *.tcl $relkey]} {
                lappend pending {*}[_scan_requires $path]
            }
        }

        set resolved [dict create]
        set seen [dict create]
        while {[llength $pending]} {
            set req [lindex $pending 0]
            set pending [lrange $pending 1 end]
            lassign $req name version exact
            if {![dict exists $by_name $name]} continue
            set k "$name|$version|$exact"
            if {[dict exists $seen $k]} continue
            dict set seen $k 1
            set fname [_resolve_lib [dict get $by_name $name] $version $exact]
            if {$fname eq "" || [dict exists $resolved $fname]} continue
            dict set resolved $fname 1
            lappend pending {*}[_scan_requires [file join $lib_dir $fname]]
        }
        return [lsort [dict keys $resolved]]
    }

    # filename -> synced|modified|local_only for local lib files.
    proc _lib_local_status {server_libs} {
        set project $::ess::current(project)
        set lib_dir [file join $::ess::system_path $project lib]
        set out [dict create]
        foreach f [glob -nocomplain -directory $lib_dir *.tm] {
            set fname [file tail $f]
            if {[dict exists $server_libs $fname]} {
                if {[sha256 -file $f] eq [dict get $server_libs $fname]} {
                    dict set out $fname synced
                } else {
                    dict set out $fname modified
                }
            } else {
                dict set out $fname local_only
            }
        }
        return $out
    }

    # ── Pull operations ─────────────────────────────────────────────
    #
    # Pulls rewrite files under the loaded system, so they are refused
    # while an experiment is running (the same rule essctrl applies to
    # ess::sync_base). The actual sync work is ess_sync's, complete with
    # 3-way base decisions and displacement of conflicting local edits.
    #
    proc pull_all {} {
        variable state
        # Every invocation ends with exactly one scripts/sync_result
        # publication — guard refusals included — so datapoint-driven
        # clients never wait on an operation that already failed.
        if {[catch {
            _require_registry
            if {[_ess_running]} { error "Cannot pull while an experiment is running" }
            if {$state ne "idle"} { error "scripts subprocess busy ($state)" }
        } err]} {
            _publish_result sync_result [dict create op pull_all \
                pulled 0 unchanged 0 errors [list $err]]
            error $err
        }

        _set_state syncing pull_all
        if {[catch { set result [ess::sync_base] } err]} {
            _set_state idle pull_all
            _publish_result sync_result [dict create op pull_all \
                pulled 0 unchanged 0 errors [list $err]]
            _health error "sync failed: [string range $err 0 80]"
            error $err
        }
        lassign [_sweep_after_pull] cleaned sweep_errors
        dict lappend result errors {*}$sweep_errors
        _manifest_invalidate
        _set_state idle pull_all
        catch { dirty }
        catch { dservSet scripts/last_sync [clock seconds] }
        set _herrs [dict get $result errors]
        if {[llength $_herrs]} {
            _health error "synced with [llength $_herrs] error(s) -- see scripts/sync_result"
        } else {
            _health ok "in step with the registry: [dict get $result pulled] pulled,\
 [dict get $result unchanged] unchanged, [clock format [clock seconds] -format %H:%M:%S]"
        }
        return [_publish_result sync_result [dict create op pull_all \
            pulled [dict get $result pulled] \
            unchanged [dict get $result unchanged] \
            cleaned $cleaned \
            errors [dict get $result errors]]]
    }

    proc pull {system {version main}} {
        variable state
        if {[catch {
            _require_registry
            if {[_ess_running]} { error "Cannot pull while an experiment is running" }
            if {$state ne "idle"} { error "scripts subprocess busy ($state)" }
        } err]} {
            _publish_result sync_result [dict create op pull system $system \
                pulled 0 unchanged 0 errors [list $err]]
            error $err
        }

        _set_state syncing pull
        if {[catch { set result [ess::sync_system $system $version] } err]} {
            _set_state idle pull
            _publish_result sync_result [dict create op pull system $system \
                pulled 0 unchanged 0 errors [list $err]]
            error $err
        }
        set cleaned 0
        if {$version eq "main"} {
            lassign [_sweep_after_pull [list $system]] cleaned sweep_errors
            dict lappend result errors {*}$sweep_errors
        }
        _manifest_invalidate
        _set_state idle pull
        catch { dirty }
        catch { dservSet scripts/last_sync [clock seconds] }
        return [_publish_result sync_result [dict create op pull system $system \
            pulled [dict get $result pulled] \
            unchanged [dict get $result unchanged] \
            cleaned $cleaned \
            errors [dict get $result errors]]]
    }

    # ── One shared lib on its own ───────────────────────────────────
    #
    # A fix confined to a lib (no script edit) otherwise leaves the
    # dialog only through a system push that happens to require it, or
    # `dservctl libs`. These move ONE lib over the same registry
    # endpoints dservctl libs and sync_libs use:
    #
    #   lib_push -> ess::commit_lib  PUT /api/v1/ess/lib/<wg>/<name>/<ver>
    #   lib_pull -> ess::sync_lib    GET the same, 3-way + displacement
    #
    # The registry's lib PUT carries no expectedChecksum (unlike script
    # PUTs), so a blind push would overwrite whatever another rig pushed
    # since this one last synced. _lib_push_check is that check, made
    # here from a fresh manifest: only a lib the cloud has NOT moved past
    # this rig's base goes up. Cold (no base recorded) needs -force 1,
    # which the dialog sends only after the operator confirms.
    #
    proc _valid_lib_name {filename} {
        return [regexp {^[A-Za-z0-9_][A-Za-z0-9_.:-]*-[0-9][0-9.]*\.tm$} $filename]
    }

    # -> new | push | restore (a deleted name, forced) | or an error saying why the push is refused.
    proc _lib_push_check {filename server_libs force} {
        set project $::ess::current(project)
        set f [file join $::ess::system_path $project lib $filename]
        if {![file exists $f]} { error "lib/$filename not found locally" }
        set manifest [ess::_base_manifest_read [ess::_base_lib_manifest_path $project]]
        if {![dict exists $server_libs $filename]} {
            # A base entry means the registry had this lib when it was last
            # synced here: it was deleted, not never pushed. Sending it back
            # would undo the delete for every rig (_push_scan has the same
            # rule for scripts).
            if {[ess::_base_entry_get $manifest $filename] ne "" && !$force} {
                error "lib/$filename was deleted from the registry since this\
                    rig synced it -- not pushed back (lib_push -force 1\
                    restores it on purpose)"
            }
            switch -- [_retired_verdict lib/$filename $f] {
                pattern {
                    error "the registry does not take libs named like lib/$filename"
                }
                copy - named {
                    if {$force} { return restore }
                    error "lib/$filename was deleted from the registry -- not\
                        pushed back (lib_push -force 1 restores it on purpose)"
                }
            }
            return new
        }

        set local_cs [sha256 -file $f]
        set reg_cs [dict get $server_libs $filename]
        set decision [ess::_base_decide \
            [ess::_base_entry_get $manifest $filename] $local_cs $reg_cs]
        switch -- $decision {
            unchanged  { error "lib/$filename is already in sync with the registry" }
            keep_local { return push }
            pull {
                error "lib/$filename has no local edits; the registry copy is\
                    newer -- pull it instead"
            }
            conflict {
                error "lib/$filename changed on the registry since this rig last\
                    synced it -- pull it first (your copy is saved to\
                    .sync_displaced/), then re-apply your edit"
            }
            cold {
                if {$force} { return push }
                error "lib/$filename differs from the registry with no common\
                    ancestor recorded -- pushing would replace the registry copy;\
                    push it on its own (lib_push -force 1) if yours is newer"
            }
        }
        error "lib/$filename: unexpected sync decision '$decision'"
    }

    proc lib_push {filename args} {
        variable state
        # Exactly one scripts/push_result publication per invocation.
        if {[catch {
            _require_registry
            set user ""
            set comment ""
            set force 0
            foreach {k v} $args {
                switch -- $k {
                    -user    { set user $v }
                    -comment { set comment $v }
                    -force   { set force $v }
                    default  { error "lib_push: unknown option $k" }
                }
            }
            if {![_valid_lib_name $filename]} {
                error "'$filename' is not a <name>-<version>.tm lib"
            }
            if {$user eq ""} {
                catch {
                    if {[dservExists ess/registry/user]} {
                        set user [dservGet ess/registry/user]
                    }
                }
            }
            if {$user eq "" && [info exists ::env(USER)]} { set user $::env(USER) }
            if {$user ne "" && [ess::_get_user_role $user] eq "viewer"} {
                error "User '$user' has role 'viewer' and cannot push"
            }
            if {$state ne "idle"} { error "scripts subprocess busy ($state)" }
        } err]} {
            _publish_result push_result [dict create op lib_push filename $filename \
                pushed 0 added 0 errors [list $err]]
            error $err
        }

        _set_state pushing lib_push
        if {[catch {
            set kind [_lib_push_check $filename \
                [_manifest_libs [_manifest_fetch main 1]] $force]
            if {$kind eq "restore"} {
                https_delete "$::ess::registry_url/api/v1/ess/retired/$::ess::registry_workgroup?path=lib/$filename"
                set kind new
            }
            ess::commit_lib $filename $comment $user
        } err]} {
            _set_state idle lib_push
            _publish_result push_result [dict create op lib_push filename $filename \
                pushed 0 added 0 errors [list $err]]
            error $err
        }
        _manifest_invalidate
        _set_state idle lib_push
        catch { dirty }
        return [_publish_result push_result [dict create op lib_push \
            filename $filename \
            pushed [expr {$kind eq "push"}] added [expr {$kind eq "new"}] \
            errors {}]]
    }

    proc lib_pull {filename} {
        variable state
        if {[catch {
            _require_registry
            if {[_ess_running]} { error "Cannot pull while an experiment is running" }
            if {$state ne "idle"} { error "scripts subprocess busy ($state)" }
        } err]} {
            _publish_result sync_result [dict create op lib_pull filename $filename \
                pulled 0 unchanged 0 errors [list $err]]
            error $err
        }

        _set_state syncing lib_pull
        if {[catch { set result [ess::sync_lib $filename] } err]} {
            _set_state idle lib_pull
            _publish_result sync_result [dict create op lib_pull filename $filename \
                pulled 0 unchanged 0 errors [list $err]]
            error $err
        }
        _manifest_invalidate
        _set_state idle lib_pull
        catch { dirty }
        return [_publish_result sync_result [dict create op lib_pull \
            filename $filename \
            pulled [dict get $result pulled] \
            unchanged [dict get $result unchanged] \
            decision [dict get $result decision] \
            errors [dict get $result errors]]]
    }

    # ── Push engine ─────────────────────────────────────────────────
    #
    # Pushes one system's changed scripts (and, with -add 1, new ones —
    # creating the system on the registry if needed), then dependent
    # changed libs when -include_libs 1. Each PUT carries the base-
    # manifest ancestor as expectedChecksum so a concurrent edit on the
    # registry surfaces as a per-file conflict (HTTP 409) instead of a
    # silent overwrite; successful pushes advance the base.
    #
    proc push {system args} {
        variable state
        # Like pull_all: exactly one scripts/push_result publication per
        # invocation, whether the push ran, was refused, or failed.
        if {[catch {
            _require_registry

            set user ""
            set comment ""
            set include_libs 0
            set add_new 0
            foreach {k v} $args {
                switch -- $k {
                    -user         { set user $v }
                    -comment      { set comment $v }
                    -include_libs { set include_libs $v }
                    -add          { set add_new $v }
                    default       { error "push: unknown option $k" }
                }
            }
            if {$user eq ""} {
                catch {
                    if {[dservExists ess/registry/user]} {
                        set user [dservGet ess/registry/user]
                    }
                }
            }
            if {$user eq "" && [info exists ::env(USER)]} { set user $::env(USER) }
            if {$user ne ""} {
                set role [ess::_get_user_role $user]
                if {$role eq "viewer"} {
                    error "User '$user' has role 'viewer' and cannot push"
                }
            }
            if {$comment eq ""} { set comment "pushed from dserv" }
            if {$state ne "idle"} { error "scripts subprocess busy ($state)" }
            # The (workgroup, tree) pair, pointed at the push direction:
            # scripts read out of a borrowed tree would be committed into
            # THIS rig's workgroup under their own names. Refused here so
            # the refusal publishes push_result like every other one.
            ess::_require_system_workgroup $::ess::current(project) $system \
                "push $system"
        } err]} {
            _publish_result push_result [dict create op push system $system \
                pushed 0 added 0 lib_pushed 0 errors [list $err]]
            error $err
        }

        _set_state pushing $system
        if {[catch {
            set result [_push_engine $system $user $comment $include_libs $add_new]
        } err]} {
            _set_state idle push
            _publish_result push_result [dict create op push system $system \
                pushed 0 added 0 lib_pushed 0 errors [list $err]]
            error $err
        }
        _manifest_invalidate
        _set_state idle push
        catch { dirty }
        return [_publish_result push_result $result]
    }

    proc _push_engine {system user comment include_libs add_new} {
        # Fresh scan so we never push from a stale view of the registry.
        set p [_push_scan $system main 1]
        set exists [dict get $p exists]
        set changed [dict get $p changed]
        set new [dict get $p new]

        set pushed 0
        set added 0
        set lib_pushed 0
        set errors {}

        if {!$exists} {
            if {!$add_new} {
                error "System '$system' not on registry — push with -add 1 to create it"
            }
            if {[llength $new] || [llength $changed]} {
                set first_proto "_"
                foreach e $new {
                    set pr [dict get $e protocol]
                    if {$pr ne "" && $pr ne "_"} { set first_proto $pr; break }
                }
                set url "$::ess::registry_url/api/v1/ess/scaffold/system"
                set body [dict_to_json [dict create \
                    workgroup $::ess::registry_workgroup system $system \
                    protocol $first_proto createdBy $user]]
                https_post $url $body
            }
        }

        # Non-canonical filenames (utility scripts, backups) can't round-trip
        # through the registry's (protocol, type) naming — they are skipped,
        # not errors: the push preview already lists them as not pushable.
        set skipped {}
        set to_push $changed
        if {$add_new} {
            foreach e $new {
                if {![dict get $e canonical]} {
                    lappend skipped [dict get $e relkey]
                    continue
                }
                lappend to_push $e
            }
        }

        set project $::ess::current(project)
        set mpath [ess::_base_manifest_path $project $system]
        set manifest [ess::_base_manifest_read $mpath]
        set dirty 0

        foreach entry $to_push {
            set relkey [dict get $entry relkey]
            if {[catch {
                set cs [_put_script $system $project $entry $user $comment $manifest]
            } err]} {
                lappend errors "$relkey: $err"
                continue
            }
            ess::_base_entry_set manifest $relkey $cs main $user
            set dirty 1
            if {[dict get $entry checksum] eq ""} { incr added } else { incr pushed }
        }
        if {$dirty} { ess::_base_manifest_write $mpath $manifest }

        if {$include_libs} {
            foreach fname [dict get $p libs] {
                if {[catch { ess::commit_lib $fname $comment $user } lerr]} {
                    lappend errors "lib/$fname: $lerr"
                } else {
                    incr lib_pushed
                }
            }
            # Held back by the overwrite guard (see _push_scan): reported,
            # never pushed.
            foreach h [dict get $p libs_held] {
                lappend errors "held back: [dict get $h reason]"
            }
        }

        return [dict create op push system $system pushed $pushed added $added \
            lib_pushed $lib_pushed skipped [llength $skipped] errors $errors]
    }

    proc _put_script {system project entry user comment manifest} {
        set relkey [dict get $entry relkey]
        set protocol [dict get $entry protocol]
        set stype [dict get $entry type]

        set local_file [file join $::ess::system_path $project $system $relkey]
        if {![file exists $local_file]} { error "local file missing" }
        set f [open $local_file r]
        set content [read $f]
        close $f

        # Ancestor for optimistic concurrency: prefer the recorded base,
        # fall back to the registry checksum from the scan. Empty (a new
        # script) means no conflict check — the server has nothing yet.
        set expected [ess::_base_entry_get $manifest $relkey]
        if {$expected eq ""} { set expected [dict get $entry checksum] }

        set api_proto $protocol
        if {$api_proto eq "" || $api_proto eq "_system"} { set api_proto "_" }
        set url "$::ess::registry_url/api/v1/ess/script/$::ess::registry_workgroup/$system/$api_proto/$stype"
        set body [dict_to_json [dict create content $content updatedBy $user \
            comment $comment expectedChecksum $expected]]
        set response [https_put $url $body]

        set new_cs ""
        catch { set new_cs [json_get $response checksum] }
        if {$new_cs eq ""} { set new_cs [sha256 $content] }
        return $new_cs
    }

    # ── Per-file status / push (divergence mitigation) ──────────────
    #
    # file_status: the 3-way decision for ONE script — what a preview
    # computes per file, served from the manifest cache. The variant
    # editor uses it to warn before editing a stale/diverged file and
    # to decide whether auto-push is safe (only when "unchanged").
    #
    # push_file: push ONE script with expectedChecksum concurrency, for
    # the dialog's push-after-save. Never scaffolds, never touches
    # other files or libs — the whole point is a minimal, safe push.
    #

    proc file_status {system protocol type args} {
        set force 0
        foreach a $args { if {$a in {-fresh -force}} { set force 1 } }
        _require_registry
        set data [_manifest_fetch main $force]

        set filename [ess::_script_filename $system $protocol $type]
        set relkey [_relkey $protocol $filename]
        set project $::ess::current(project)
        set local_file [file join $::ess::system_path $project $system $relkey]

        lassign [_manifest_find_system $data $system] sys_exists sys_entry
        set reg_cs ""
        if {$sys_exists} {
            set server_scripts [_manifest_scripts_of $sys_entry]
            if {[dict exists $server_scripts $relkey]} {
                set reg_cs [dict get $server_scripts $relkey checksum]
            }
        }

        set local_cs ""
        if {[file exists $local_file]} { set local_cs [sha256 -file $local_file] }

        if {$reg_cs eq ""} {
            set decision [expr {$local_cs eq "" ? "missing" : "local_only"}]
        } elseif {$local_cs eq ""} {
            set decision pull
        } elseif {$local_cs eq $reg_cs} {
            set decision unchanged
        } else {
            set manifest [ess::_base_manifest_read \
                [ess::_base_manifest_path $project $system]]
            set decision [ess::_base_decide \
                [ess::_base_entry_get $manifest $relkey] $local_cs $reg_cs]
        }

        set obj [yajl create #auto]
        $obj map_open
        $obj string system string $system
        $obj string protocol string $protocol
        $obj string type string $type
        $obj string relkey string $relkey
        $obj string decision string $decision
        $obj string registryExists bool [expr {$reg_cs ne ""}]
        $obj string localExists bool [expr {$local_cs ne ""}]
        $obj string ts number [clock seconds]
        $obj map_close
        set json [$obj get]
        $obj delete
        return $json
    }

    proc push_file {system protocol type args} {
        if {[_excluded $system]} {
            error "'$system' ships with dserv (systems/$system/.nosync) --\
                   it is not local work to push. Delete that file if this rig\
                   has deliberately forked it."
        }
        _require_registry
        set user ""
        set comment ""
        foreach {k v} $args {
            switch -- $k {
                -user    { set user $v }
                -comment { set comment $v }
                default  { error "push_file: unknown option $k" }
            }
        }
        if {$user eq ""} {
            catch {
                if {[dservExists ess/registry/user]} {
                    set user [dservGet ess/registry/user]
                }
            }
        }
        if {$user eq "" && [info exists ::env(USER)]} { set user $::env(USER) }
        if {$user ne ""} {
            set role [ess::_get_user_role $user]
            if {$role eq "viewer"} {
                error "User '$user' has role 'viewer' and cannot push"
            }
        }
        if {$comment eq ""} { set comment "pushed from dserv" }

        set data [_manifest_fetch main 1]
        lassign [_manifest_find_system $data $system] sys_exists sys_entry
        if {!$sys_exists} {
            error "system '$system' not on the registry — push it from Sync Tasks first"
        }
        if {![_registry_takes $data $protocol $type]} {
            error "the registry's dserv-agent is too old to keep a system-level '$type' script"
        }

        set filename [ess::_script_filename $system $protocol $type]
        set relkey [_relkey $protocol $filename]
        set project $::ess::current(project)
        set local_file [file join $::ess::system_path $project $system $relkey]
        if {![file exists $local_file]} { error "local file missing: $relkey" }

        set server_scripts [_manifest_scripts_of $sys_entry]
        set reg_cs ""
        if {[dict exists $server_scripts $relkey]} {
            set reg_cs [dict get $server_scripts $relkey checksum]
        }
        if {$reg_cs ne "" && [sha256 -file $local_file] eq $reg_cs} {
            return [_publish_result push_result [dict create op push_file \
                system $system relkey $relkey pushed 0 unchanged 1 errors {}]]
        }

        set entry [dict create relkey $relkey protocol $protocol type $type \
            filename $filename checksum $reg_cs]
        set mpath [ess::_base_manifest_path $project $system]
        set manifest [ess::_base_manifest_read $mpath]
        if {$reg_cs eq "" && ([ess::_base_entry_get $manifest $relkey] ne "" ||
                              [ess::_base_deleted_upstream $manifest $relkey])} {
            error "$relkey was deleted from the registry since this rig synced\
                it -- not pushed back"
        }
        if {$reg_cs eq ""} {
            switch -- [_retired_verdict $system/$relkey $local_file] {
                pattern { error "the registry does not take files named like $relkey" }
                copy - named {
                    error "$relkey was deleted from the registry -- not pushed back\
                        (dservctl retired restore $system/$relkey allows it again)"
                }
            }
        }
        set cs [_put_script $system $project $entry $user $comment $manifest]
        ess::_base_entry_set manifest $relkey $cs main $user
        ess::_base_manifest_write $mpath $manifest

        _manifest_invalidate
        dirty
        ess::ess_info "Pushed $system/$relkey to registry" "sync"
        return [_publish_result push_result [dict create op push_file \
            system $system relkey $relkey pushed 1 unchanged 0 errors {}]]
    }

    # ── Unpushed-changes scan (the Sync badge) ──────────────────────
    #
    # Purely LOCAL: compares tracked files against their .sync_base
    # entries (modified/deleted since last sync or push) and counts
    # canonical local-new files (the pushable ones — utility scripts
    # and backups are excluded so the badge can reach zero). No
    # network. Publishes scripts/dirty; _dirty_periodic re-arms itself
    # so out-of-band edits (an LLM writing files) surface within a few
    # minutes.
    #

    proc _dirty_scan_system {system files_var} {
        upvar 1 $files_var files
        set project $::ess::current(project)
        set sys_dir [file join $::ess::system_path $project $system]
        set manifest [ess::_base_manifest_read \
            [ess::_base_manifest_path $project $system]]
        set entries [dict get $manifest entries]
        set local [_scan_local $sys_dir]

        dict for {relkey e} $entries {
            if {![dict exists $local $relkey]} {
                lappend files "$system/$relkey (deleted)"
            } elseif {[sha256 -file [dict get $local $relkey]] ne \
                          [dict get $e checksum]} {
                lappend files "$system/$relkey"
            }
        }
        # A new file counts only when it belongs to something loadable:
        # the system file must exist, and for protocol-level files the
        # protocol file too — a canonically-named fragment in an
        # incomplete protocol (a stray stim file, say) is clutter to
        # ignore, not work to push.
        set sys_complete [file exists [file join $sys_dir ${system}.tcl]]
        dict for {relkey path} $local {
            if {[dict exists $entries $relkey]} continue
            # Deleted from the registry since the sync: not work to push
            # (_push_scan holds it back), so it must not hold the badge up.
            # The retired list is the one of the last manifest seen.
            if {[ess::_base_deleted_upstream $manifest $relkey]} continue
            if {[_retired_verdict $system/$relkey $path] ne ""} continue
            if {!$sys_complete} continue
            set parts [file split $relkey]
            if {[llength $parts] == 2} {
                set proto [lindex $parts 0]
                if {![file exists [file join $sys_dir $proto ${proto}.tcl]]} continue
            }
            lassign [_derive_proto_type $system $relkey] proto stype
            if {[ess::_script_filename $system $proto $stype] eq \
                    [file tail $relkey]} {
                lappend files "$system/$relkey (new)"
            }
        }
    }

    #
    # A system that SHIPS WITH DSERV is not local work.
    #
    # blinky is installed under systems/, so on a rig whose ESS_SYSTEM_PATH
    # is that same tree it looks exactly like something someone wrote here
    # and never pushed: the Sync badge lights, and pushing would put a copy
    # of the bootstrap into the registry for every rig to pull back.
    #
    # A marker file in the system's own directory, rather than a name list
    # in here: the exclusion travels with the thing excluded, works whatever
    # the tree is called, and a rig that deliberately forks blinky can push
    # its fork simply by deleting the file.
    #
    proc _excluded {system} {
        set d [file join $::ess::system_path $::ess::current(project) $system]
        return [file exists [file join $d .nosync]]
    }

    proc dirty {} {
        set project $::ess::current(project)
        set root [file join $::ess::system_path $project]
        set files {}

        # The periodic scan is the only thing that looks at the tree on its
        # own schedule, so it is where a mismatched (workgroup, tree) pair
        # becomes VISIBLE instead of waiting to be discovered by a refused
        # sync. Without this the badge is worse than silent: every foreign
        # file reads as unpushed, because a foreign base manifest is ignored
        # and each file decides cold.
        set foreign [list]
        catch {
            foreach wg [ess::_tree_workgroups $project] {
                if {$wg ne $::ess::registry_workgroup} { lappend foreign $wg }
            }
        }
        if {[llength $foreign]} {
            _health warn "tree at $root belongs to [join $foreign {, }],\
 not $::ess::registry_workgroup -- sync and push are refused"
            set obj [yajl create #auto]
            $obj map_open
            $obj string count number 0
            $obj string files
            _str_array $obj {}
            $obj string foreign_workgroup string [lindex $foreign 0]
            $obj string ts number [clock seconds]
            $obj map_close
            set json [$obj get]
            $obj delete
            catch { dservSet scripts/dirty $json }
            return $json
        }

        foreach d [glob -nocomplain -type d [file join $root *]] {
            set name [file tail $d]
            if {[string match .* $name] || $name eq "lib"} continue
            if {[_excluded $name]} continue
            catch { _dirty_scan_system $name files }
        }

        # shared libs vs their base manifest + canonical local-new libs
        catch {
            set lib_dir [file join $root lib]
            set manifest [ess::_base_manifest_read \
                [ess::_base_lib_manifest_path $project]]
            set entries [dict get $manifest entries]
            dict for {fname e} $entries {
                set f [file join $lib_dir $fname]
                if {![file exists $f]} {
                    lappend files "lib/$fname (deleted)"
                } elseif {[sha256 -file $f] ne [dict get $e checksum]} {
                    lappend files "lib/$fname"
                }
            }
            foreach f [glob -nocomplain -directory $lib_dir *.tm] {
                set fname [file tail $f]
                if {![dict exists $entries $fname] &&
                    [regexp {^(.+)-(\d[\d.]*)\.tm$} $fname] &&
                    [_retired_verdict lib/$fname $f] eq ""} {
                    lappend files "lib/$fname (new)"
                }
            }
        }

        set files [lsort $files]
        set obj [yajl create #auto]
        $obj map_open
        $obj string count number [llength $files]
        $obj string files
        _str_array $obj [lrange $files 0 49]
        $obj string ts number [clock seconds]
        $obj map_close
        set json [$obj get]
        $obj delete
        catch { dservSet scripts/dirty $json }
        return $json
    }

    # Self-re-arming periodic dirty scan. Armed ONCE at boot (see
    # scriptsconf); scripts::dirty itself never re-arms, so on-demand
    # calls don't stack timers.
    proc _dirty_periodic {} {
        catch { _sweep_retry }
        catch { dirty }
        catch { _trash_expire }
        catch { dservAfter 300000 scripts::_dirty_periodic }
    }

    # ── Stash (trash can for local-only files) ──────────────────────
    #
    # Moves an untracked file out of the tree into <project>/.trash/
    # (dotdir — invisible to every scan and to ess), named
    # <timestamp>_<flattened-relpath> like .sync_displaced entries.
    # Files synced with the registry are refused: stash is for local
    # leftovers (old _settings files, abandoned fragments), not for
    # deleting tracked scripts. A file the registry has since deleted is a
    # leftover too, edited or not. scripts::prune moves the unedited ones
    # of a system in one go. The periodic scan empties trash entries
    # older than ~30 days; scripts::trash_list shows what's waiting.
    # Restore by hand: mv the file back and rename.
    #

    proc stash {relpath} {
        set project $::ess::current(project)
        set root [file join $::ess::system_path $project]

        if {[file pathtype $relpath] ne "relative" ||
            [lsearch -exact [file split $relpath] ".."] >= 0} {
            error "invalid path '$relpath'"
        }
        set src [file join $root $relpath]
        if {![file isfile $src]} { error "not a file: $relpath" }

        # Refuse anything the registry has (tracked in a base manifest) --
        # those are managed by sync, not the trash can. A tracked file the
        # registry no longer has may go; its record goes with it.
        set parts [file split $relpath]
        set group [lindex $parts 0]
        if {$group eq "lib"} {
            set mpath [ess::_base_lib_manifest_path $project]
            set key [file tail $relpath]
        } else {
            set mpath [ess::_base_manifest_path $project $group]
            set key [join [lrange $parts 1 end] /]
        }
        set manifest [ess::_base_manifest_read $mpath]
        set tracked [expr {[ess::_base_entry_get $manifest $key] ne ""}]
        if {$tracked} {
            set gone {prune {} edited {}}
            catch { set gone [_gone_now $group] }
            if {$key ni [concat [dict get $gone prune] [dict get $gone edited]]} {
                error "$relpath is synced with the registry — delete it through\
                    sync tools, not the trash"
            }
        }
        if {$tracked || [ess::_base_deleted_upstream $manifest $key] ||
            [_retired_verdict $group/$key $src] ne ""} {
            set why [_in_use $group $key]
            if {$why ne ""} { error $why }
            set tracked 1
        }

        set dst [_trash_move $relpath]
        if {$tracked} {
            ess::_base_entry_unset manifest $key
            ess::_base_manifest_write $mpath $manifest
        }

        catch { dirty }
        ess::ess_info "Stashed $relpath -> .trash/[file tail $dst]" "scripts"

        set obj [yajl create #auto]
        $obj map_open
        $obj string op string stash
        $obj string path string $relpath
        $obj string trash string [file tail $dst]
        $obj string ts number [clock seconds]
        $obj map_close
        set json [$obj get]
        $obj delete
        return $json
    }

    # Move <project>/<relpath> into .trash; returns the new path. The rename
    # refuses to replace an existing trash entry.
    proc _trash_move {relpath} {
        set root [file join $::ess::system_path $::ess::current(project)]
        set trash_dir [file join $root .trash]
        if {![file exists $trash_dir]} {
            ess::paths::mkdir_matching_owner $trash_dir
        }
        set stamp [clock format [clock seconds] -format "%Y%m%d_%H%M%S"]
        set dst [file join $trash_dir "${stamp}_[string map {/ _} $relpath]"]
        file rename [file join $root $relpath] $dst
        return $dst
    }

    # ── Clean up files the registry deleted ─────────────────────────
    #
    # Sync never deletes a local file, so a script or lib deleted from the
    # registry stays in every tree that synced it. prune moves the UNEDITED
    # copies to .trash (as stash does: recoverable for ~30 days) and drops
    # their base records. It is the Sync dialog's `dservctl scripts prune` /
    # `libs prune`, by the same rule.
    #
    # The caller names the files, normally the ones the operator was shown.
    # Each is checked again here against a fresh registry manifest, and one
    # that is no longer prunable (edited since, back on the registry) is
    # left alone and reported.
    #
    # Files on the registry's retired list also go without the button, after
    # a pull (_retired_sweep).
    #

    # The gone files of a group ("lib" or a system) as of a fresh manifest.
    proc _gone_now {group} {
        set data [_manifest_fetch main 1]
        if {$group eq "lib"} {
            set libs [_manifest_libs $data]
            if {[dict size $libs] == 0} {
                error "the registry lists no libs; refusing to clean up\
                    against an empty list"
            }
            return [_gone_libs $libs]
        }
        lassign [_manifest_find_system $data $group] exists sys_entry
        if {!$exists} { error "system '$group' is not on the registry" }
        set scripts [_manifest_scripts_of $sys_entry]
        if {[dict size $scripts] == 0} {
            error "the registry lists no scripts for $group; refusing to\
                clean up against an empty list"
        }
        return [_gone_scripts $group $scripts]
    }

    # Why a file must stay put for now, or "": an experiment is running, or
    # the file belongs to the loaded system (or is a lib it requires).
    proc _in_use {group key} {
        if {[_ess_running]} {
            return "Cannot clean up while an experiment is running"
        }
        set loaded ""
        catch {
            if {[dservExists ess/system]} { set loaded [dservGet ess/system] }
        }
        if {$loaded eq ""} { return "" }
        if {$group eq $loaded} {
            return "$group is loaded -- load another system first"
        }
        if {$group eq "lib" && $key in [_lib_closure $loaded]} {
            return "lib/$key is used by the loaded system ($loaded)"
        }
        return ""
    }

    proc prune {group args} {
        variable state
        # Exactly one scripts/sync_result publication per invocation.
        if {[catch {
            _require_registry
            if {![llength $args]} { error "prune: name the files to clean up" }
            if {$group eq "" || [string match .* $group] ||
                [llength [file split $group]] != 1} {
                error "invalid system '$group'"
            }
            if {$state ne "idle"} { error "scripts subprocess busy ($state)" }
            set project $::ess::current(project)
            if {$group eq "lib"} {
                set mpath [ess::_base_lib_manifest_path $project]
            } else {
                set mpath [ess::_base_manifest_path $project $group]
                set why [_in_use $group ""]
                if {$why ne ""} { error $why }
            }
            ess::_refuse_foreign_tree "clean up $group" \
                [list [ess::_manifest_workgroup $mpath]] $mpath
            if {[_ess_running]} {
                error "Cannot clean up while an experiment is running"
            }
            set gone [_gone_now $group]
        } err]} {
            _publish_result sync_result [dict create op prune system $group \
                pruned 0 errors [list $err]]
            error $err
        }

        set errors {}
        set keys {}
        foreach key [lsort -unique $args] {
            if {$key in [dict get $gone prune]} {
                lappend keys $key
            } elseif {$key in [dict get $gone edited]} {
                lappend errors "$key: edited here, left in place"
            } else {
                lappend errors "$key: not a removed file, left in place"
            }
        }
        lassign [_clean_up $group $mpath $keys] pruned errs
        lappend errors {*}$errs
        catch { dirty }
        return [_publish_result sync_result [dict create op prune system $group \
            pruned $pruned errors $errors]]
    }

    # Move files of a group to .trash and drop their base records. The
    # caller has checked each one, and that the group may be touched.
    # Returns {moved errors}.
    proc _clean_up {group mpath keys} {
        set project $::ess::current(project)
        set manifest [ess::_base_manifest_read $mpath]
        set before $manifest
        set pruned 0
        set errors {}
        foreach key $keys {
            if {$group eq "lib"} {
                set why [_in_use lib $key]
                if {$why ne ""} { lappend errors $why; continue }
            }
            if {[catch { _trash_move $group/$key } err]} {
                lappend errors "$key: $err"
                continue
            }
            ess::_base_entry_unset manifest $key
            incr pruned
            ess::ess_info "Cleaned up $group/$key -> .trash/[file tail $err]" "scripts"
            # A protocol directory this emptied goes too. Without -force
            # `file delete` refuses a directory that still holds anything.
            if {$group ne "lib" && [llength [file split $key]] > 1} {
                catch {
                    file delete [file dirname [file join $::ess::system_path \
                        $project $group $key]]
                }
            }
        }
        if {$manifest ne $before} { ess::_base_manifest_write $mpath $manifest }
        return [list $pruned $errors]
    }

    proc trash_list {} {
        set root [file join $::ess::system_path $::ess::current(project) .trash]
        set now [clock seconds]
        set obj [yajl create #auto]
        $obj map_open
        $obj string files array_open
        foreach f [lsort [glob -nocomplain -directory $root *]] {
            if {![file isfile $f]} continue
            $obj map_open
            $obj string name string [file tail $f]
            $obj string ageDays number [expr {($now - [file mtime $f]) / 86400}]
            $obj string size number [file size $f]
            $obj map_close
        }
        $obj array_close
        $obj string ts number $now
        $obj map_close
        set json [$obj get]
        $obj delete
        return $json
    }

    proc _trash_expire {{max_age_days 30}} {
        set root [file join $::ess::system_path $::ess::current(project) .trash]
        set cutoff [expr {[clock seconds] - $max_age_days * 86400}]
        foreach f [glob -nocomplain -directory $root *] {
            if {![file isfile $f]} continue
            # Age from the STASH timestamp in the filename — never the
            # file's own mtime, which rename preserves: an old leftover
            # would otherwise expire at the first sweep instead of 30
            # days after stashing. (Learned the hard way.)
            set t 0
            if {[regexp {^(\d{8})_(\d{6})_} [file tail $f] -> d hms]} {
                catch { set t [clock scan "${d}${hms}" -format %Y%m%d%H%M%S] }
            }
            if {$t == 0} { set t [file mtime $f] }
            if {$t < $cutoff} {
                catch { file delete $f }
                ess::ess_info "Trash expired: [file tail $f]" "scripts"
            }
        }
    }

    # ── Local-first cloning (new protocol / new system) ─────────────
    #
    # Creation is LOCAL: clone an existing protocol or system directory
    # with the identifier renamed throughout (plain global substring
    # replace — the same transform used when hand-copying a protocol).
    # Only canonical files are cloned; utility scripts and backups in
    # the source are reported as skipped. Nothing touches the registry:
    # the clone appears as local-new files in the sync preview and is
    # pushed (with -add) once tested. The GUI follows a successful
    # clone with a guarded ess::load_system to land on the new copy.
    #

    proc _valid_script_name {name} {
        # existing corpus includes digit-first names (9point)
        return [regexp {^[A-Za-z0-9][A-Za-z0-9_-]*$} $name]
    }

    proc _clone_read_transform_write {src dst from to} {
        set f [open $src r]
        set content [read $f]
        close $f
        set f [open $dst w]
        puts -nonewline $f [string map [list $from $to] $content]
        close $f
        ess::paths::fix_file_ownership $dst
    }

    proc _clone_result_json {op fields files skipped} {
        set obj [yajl create #auto]
        $obj map_open
        $obj string op string $op
        foreach {k v} $fields { $obj string $k string $v }
        $obj string files
        _str_array $obj $files
        $obj string skipped
        _str_array $obj $skipped
        $obj string ts number [clock seconds]
        $obj map_close
        set json [$obj get]
        $obj delete
        catch { dservSet scripts/clone_result $json }
        return $json
    }

    proc clone_protocol {system from_proto new_proto} {
        set project $::ess::current(project)
        set sys_dir [file join $::ess::system_path $project $system]
        if {![file isdirectory $sys_dir]} { error "system '$system' not found" }
        set src [file join $sys_dir $from_proto]
        if {![file isdirectory $src]} {
            error "protocol '$from_proto' not found in $system"
        }
        if {![_valid_script_name $new_proto]} {
            error "invalid protocol name '$new_proto' (letters, digits, _ and - only)"
        }
        if {$new_proto eq $from_proto} { error "new name equals source name" }
        set dst [file join $sys_dir $new_proto]
        if {[file exists $dst]} { error "protocol '$new_proto' already exists" }

        set canonical [dict create]
        foreach suffix {"" _loaders _variants _stim _extract} {
            dict set canonical ${from_proto}${suffix}.tcl ${new_proto}${suffix}.tcl
        }
        dict set canonical ${from_proto}_viewer.js ${new_proto}_viewer.js

        ess::paths::mkdir_matching_owner $dst
        set files {}
        set skipped {}
        foreach f [glob -nocomplain -directory $src *] {
            if {[file isdirectory $f]} continue
            set tail [file tail $f]
            if {[dict exists $canonical $tail]} {
                set newname [dict get $canonical $tail]
                _clone_read_transform_write $f [file join $dst $newname] \
                    $from_proto $new_proto
                lappend files $newname
            } else {
                lappend skipped $tail
            }
        }
        if {![llength $files]} {
            file delete -force $dst
            error "no canonical protocol files ([join [dict keys $canonical] {, }])\
                found in $from_proto"
        }
        ess::ess_info "Cloned protocol $system/$from_proto -> $new_proto\
            ([llength $files] files)" "scripts"
        return [_clone_result_json clone_protocol \
            [list system $system from $from_proto new $new_proto] \
            [lsort $files] [lsort $skipped]]
    }

    proc clone_system {from_system new_system {protocols {}}} {
        set project $::ess::current(project)
        set src [file join $::ess::system_path $project $from_system]
        if {![file isdirectory $src]} { error "system '$from_system' not found" }
        if {![_valid_script_name $new_system]} {
            error "invalid system name '$new_system' (letters, digits, _ and - only)"
        }
        if {$new_system eq $from_system} { error "new name equals source name" }
        set dst [file join $::ess::system_path $project $new_system]
        if {[file exists $dst]} { error "system '$new_system' already exists" }

        set sys_canonical [dict create]
        foreach suffix {"" _extract _analyze} {
            dict set sys_canonical ${from_system}${suffix}.tcl ${new_system}${suffix}.tcl
        }
        dict set sys_canonical ${from_system}_viewer.js ${new_system}_viewer.js

        ess::paths::mkdir_matching_owner $dst
        set files {}
        set skipped {}

        foreach f [glob -nocomplain -directory $src *] {
            set tail [file tail $f]
            if {[file isdirectory $f]} {
                # protocol subdir: keep the protocol's own name, transform
                # the system identifier inside its canonical files
                if {[llength $protocols] && [lsearch -exact $protocols $tail] < 0} {
                    lappend skipped "$tail/"
                    continue
                }
                set proto $tail
                set pdst [file join $dst $proto]
                foreach pf [glob -nocomplain -directory $f *] {
                    if {[file isdirectory $pf]} continue
                    set ptail [file tail $pf]
                    set ok 0
                    foreach suffix {"" _loaders _variants _stim _extract} {
                        if {$ptail eq "${proto}${suffix}.tcl"} { set ok 1; break }
                    }
                    if {$ptail eq "${proto}_viewer.js"} { set ok 1 }
                    if {$ok} {
                        if {![file exists $pdst]} {
                            ess::paths::mkdir_matching_owner $pdst
                        }
                        _clone_read_transform_write $pf [file join $pdst $ptail] \
                            $from_system $new_system
                        lappend files $proto/$ptail
                    } else {
                        lappend skipped $proto/$ptail
                    }
                }
            } else {
                if {[dict exists $sys_canonical $tail]} {
                    set newname [dict get $sys_canonical $tail]
                    _clone_read_transform_write $f [file join $dst $newname] \
                        $from_system $new_system
                    lappend files $newname
                } else {
                    lappend skipped $tail
                }
            }
        }
        if {![llength $files]} {
            file delete -force $dst
            error "no canonical system files found in $from_system"
        }
        ess::ess_info "Cloned system $from_system -> $new_system\
            ([llength $files] files)" "scripts"
        return [_clone_result_json clone_system \
            [list from $from_system new $new_system] \
            [lsort $files] [lsort $skipped]]
    }

    # ── Workgroup user roster (registry passthrough) ────────────────
    #
    # Routed through this subprocess (rather than browser → registry
    # directly) so the GUI works even when the browser can't reach the
    # registry host — the rig's outbound HTTPS is the only requirement.
    # Responses are the registry's own JSON, republished on scripts/users.
    #
    proc users {} {
        _require_registry
        set url "$::ess::registry_url/api/v1/ess/users?workgroup=$::ess::registry_workgroup"
        set response [https_get $url]
        catch { dservSet scripts/users $response }
        return $response
    }

    proc user_add {username {fullName ""} {email ""} {role editor}} {
        _require_registry
        if {$username eq ""} { error "username required" }
        set url "$::ess::registry_url/api/v1/ess/user/$::ess::registry_workgroup/$username"
        set body [dict_to_json [dict create username $username \
            fullName $fullName email $email role $role]]
        https_post $url $body
        return [users]
    }

    proc user_remove {username} {
        _require_registry
        if {$username eq ""} { error "username required" }
        set url "$::ess::registry_url/api/v1/ess/user/$::ess::registry_workgroup/$username"
        https_delete $url
        return [users]
    }

    # ── Diff (local vs registry) ────────────────────────────────────
    #
    # Unified diff of the local working copy against the registry HEAD,
    # labeled registry/<relkey> vs local/<relkey> — what a pull would
    # change (reversed, what a push would send).
    #
    proc diff {system protocol type args} {
        _require_registry
        set version ""
        foreach {k v} $args {
            switch -- $k {
                -version { set version $v }
                default  { error "diff: unknown option $k" }
            }
        }
        set project $::ess::current(project)
        set filename [ess::_script_filename $system $protocol $type]
        set relkey [_relkey $protocol $filename]
        set local_file [file join $::ess::system_path $project $system $relkey]

        set api_proto $protocol
        if {$api_proto eq "" || $api_proto eq "_system"} { set api_proto "_" }
        set url "$::ess::registry_url/api/v1/ess/script/$::ess::registry_workgroup/$system/$api_proto/$type"
        if {$version ne ""} { append url "?version=$version" }

        set reg_exists 1
        set reg_content ""
        if {[catch { set response [https_get $url] } err]} {
            if {[string match "HTTP 404*" $err]} {
                set reg_exists 0
            } else {
                error $err
            }
        } else {
            set reg_content [json_get $response content]
        }

        set local_exists [file exists $local_file]
        set local_content ""
        if {$local_exists} {
            set f [open $local_file r]
            set local_content [read $f]
            close $f
        }

        set difftext [_unified_diff $reg_content $local_content \
            "registry/$relkey" "local/$relkey"]

        return [_diff_json $system $protocol $type $relkey \
            $reg_exists $local_exists $difftext]
    }

    proc lib_diff {filename} {
        _require_registry
        if {![regexp {^(.+)-(\d[\d.]*)\.tm$} $filename -> name version]} {
            error "lib_diff: '$filename' is not a name-version.tm lib filename"
        }
        set project $::ess::current(project)
        set local_file [file join $::ess::system_path $project lib $filename]

        set url "$::ess::registry_url/api/v1/ess/lib/$::ess::registry_workgroup/$name/$version"
        set reg_exists 1
        set reg_content ""
        if {[catch { set response [https_get $url] } err]} {
            if {[string match "HTTP 404*" $err]} {
                set reg_exists 0
            } else {
                error $err
            }
        } else {
            set reg_content [json_get $response content]
        }

        set local_exists [file exists $local_file]
        set local_content ""
        if {$local_exists} {
            set f [open $local_file r]
            set local_content [read $f]
            close $f
        }

        set difftext [_unified_diff $reg_content $local_content \
            "registry/lib/$filename" "local/lib/$filename"]

        return [_diff_json "" "" lib "lib/$filename" $reg_exists $local_exists $difftext]
    }

    proc _diff_json {system protocol type relkey reg_exists local_exists difftext} {
        set obj [yajl create #auto]
        $obj map_open
        $obj string system string $system
        $obj string protocol string $protocol
        $obj string type string $type
        $obj string relkey string $relkey
        $obj string registryExists bool $reg_exists
        $obj string localExists bool $local_exists
        $obj string changed bool [expr {$difftext ne ""}]
        $obj string diff string $difftext
        $obj string ts number [clock seconds]
        $obj map_close
        set json [$obj get]
        $obj delete
        catch { dservSet scripts/diff $json }
        return $json
    }

    # Unified diff via the system diff(1) (BSD and GNU both take -u/-L).
    # Exit 0 = identical, 1 = differences, anything else = real error.
    proc _unified_diff {a b la lb} {
        set fa [file tempfile pa scripts_diff_a]
        puts -nonewline $fa $a
        close $fa
        set fb [file tempfile pb scripts_diff_b]
        puts -nonewline $fb $b
        close $fb
        set rc [catch { exec diff -u -L $la -L $lb $pa $pb } out opts]
        file delete $pa $pb
        if {$rc == 0} { return "" }
        set ec [dict get $opts -errorcode]
        if {[lindex $ec 0] eq "CHILDSTATUS" && [lindex $ec 2] == 1} {
            # exec appends its exit-status complaint to captured output
            regsub {\nchild process exited abnormally$} $out {} out
            return $out
        }
        error "diff failed: $out"
    }

    # ── History (registry version history for one script) ───────────
    #
    # The registry keeps full content per saved version. scripts::history
    # returns metadata only (checksum/author/date/comment per version);
    # history_diff fetches content lazily to render an actual diff.
    #
    proc _history_url {system protocol type} {
        set api_proto $protocol
        if {$api_proto eq "" || $api_proto eq "_system"} { set api_proto "_" }
        return "$::ess::registry_url/api/v1/ess/history/$::ess::registry_workgroup/$system/$api_proto/$type"
    }

    proc history {system protocol type {limit 20}} {
        _require_registry
        set response [https_get [_history_url $system $protocol $type]]

        set filename [ess::_script_filename $system $protocol $type]
        set relkey [_relkey $protocol $filename]

        # Response bodies carry script content, which json_to_dict can't
        # digest — use indexed json_get access (ess_sync's idiom).
        set obj [yajl create #auto]
        $obj map_open
        $obj string system string $system
        $obj string protocol string $protocol
        $obj string type string $type
        $obj string relkey string $relkey
        $obj string current
        $obj map_open
        $obj string checksum string [json_get $response script.checksum]
        $obj string updatedAt string [json_get $response script.updatedAt]
        $obj string updatedBy string [json_get $response script.updatedBy]
        $obj map_close
        $obj string history
        $obj array_open
        for {set i 0} {$i < $limit} {incr i} {
            set cs [json_get $response history.$i.checksum]
            if {$cs eq ""} break
            $obj map_open
            $obj string checksum string $cs
            $obj string savedAt string [json_get $response history.$i.savedAt]
            $obj string savedBy string [json_get $response history.$i.savedBy]
            $obj string comment string [json_get $response history.$i.comment]
            $obj map_close
        }
        $obj array_close
        $obj string ts number [clock seconds]
        $obj map_close
        set json [$obj get]
        $obj delete
        catch { dservSet scripts/history $json }
        return $json
    }

    # Diff two historical versions by checksum; with one checksum, diff
    # that version against the current registry HEAD.
    proc history_diff {system protocol type checksum {checksum2 ""}} {
        _require_registry
        set response [https_get [_history_url $system $protocol $type]]

        set filename [ess::_script_filename $system $protocol $type]
        set relkey [_relkey $protocol $filename]

        set content1 ""
        set found1 0
        for {set i 0} {$i < 100} {incr i} {
            set cs [json_get $response history.$i.checksum]
            if {$cs eq ""} break
            if {!$found1 && [string match "$checksum*" $cs]} {
                set content1 [json_get $response history.$i.content]
                set found1 1
                set checksum $cs
            }
            if {$checksum2 ne "" && [string match "$checksum2*" $cs]} {
                set checksum2 $cs
            }
        }
        if {!$found1} { error "history_diff: no version with checksum $checksum" }

        if {$checksum2 eq ""} {
            set content2 [json_get $response script.content]
            set label2 "current"
        } else {
            set content2 ""
            set found2 0
            for {set i 0} {$i < 100} {incr i} {
                set cs [json_get $response history.$i.checksum]
                if {$cs eq ""} break
                if {$cs eq $checksum2} {
                    set content2 [json_get $response history.$i.content]
                    set found2 1
                    break
                }
            }
            if {!$found2} { error "history_diff: no version with checksum $checksum2" }
            set label2 [string range $checksum2 0 7]
        }

        set difftext [_unified_diff $content1 $content2 \
            "$relkey@[string range $checksum 0 7]" "$relkey@$label2"]

        set obj [yajl create #auto]
        $obj map_open
        $obj string system string $system
        $obj string protocol string $protocol
        $obj string type string $type
        $obj string relkey string $relkey
        $obj string from string $checksum
        $obj string to string [expr {$checksum2 eq "" ? "current" : $checksum2}]
        $obj string changed bool [expr {$difftext ne ""}]
        $obj string diff string $difftext
        $obj string ts number [clock seconds]
        $obj map_close
        set json [$obj get]
        $obj delete
        catch { dservSet scripts/history_diff $json }
        return $json
    }
}
