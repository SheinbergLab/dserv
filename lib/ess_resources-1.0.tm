# -*- mode: tcl -*-
#
# ess_resources - data resources: files a protocol needs that are not
# scripts (generated trial banks, precomputed worlds).
#
# The registry keeps scripts as text and every rig pulls all of them, so
# generated data does not belong there (a 2 MB cap now refuses it). It is
# published as a resource instead -- `dservctl resources push FILE
# SYSTEM[/PROTOCOL]` -- which the registry stores by SHA-256 beside the
# scripts. This module is the rig's side:
#
#   ess::sync_resources SYSTEM
#       Fetch the system's resources into the local cache, by hash, and
#       write the system's index. ess::sync_system calls it after the
#       scripts, so a rig synced while online can run offline.
#
#   ess::resource NAME ?-protocol P? ?-system S?
#       From a loader: the local path of resource NAME for the current
#       system/protocol (a protocol's own resource first, then the system's).
#       The name and hash are recorded in ess/resources, which every data
#       file gets at open, so a session can always be matched to the exact
#       bytes it ran with.
#
#   A file in <protocol>/data/NAME (or <system>/data/NAME) that has not been
#   published is used, with a warning, when the registry has no NAME: the
#   way to try a new bank on one rig before publishing it.
#
# Layout under system_path (outside any project's git tree):
#   .resources/<sha256>                        the bytes, read-only, by hash
#   .resources/index/<project>/<system>.tcl    name -> hash, written by sync
#

package provide ess_resources 1.0

namespace eval ess {

    variable resources_used [dict create]   ;# key -> {sha256 size source}

    proc _resource_root {} {
        variable system_path
        return [file join $system_path .resources]
    }

    proc _resource_index_path {project system} {
        return [file join [_resource_root] index $project $system.tcl]
    }

    proc _resource_blob_path {sum} {
        return [file join [_resource_root] $sum]
    }

    proc _resource_index_read {project system} {
        set path [_resource_index_path $project $system]
        if {![file exists $path]} { return {} }
        set f [open $path r]
        set d [read $f]
        close $f
        if {[catch {dict size $d}]} { return {} }
        return $d
    }

    proc _resource_index_write {project system index} {
        set path [_resource_index_path $project $system]
        set dir [file dirname $path]
        if {![file exists $dir]} { mkdir_matching_owner $dir }
        set tmp $path.tmp
        set f [open $tmp w]
        puts -nonewline $f $index
        close $f
        file rename -force $tmp $path
        catch {fix_file_ownership $path}
    }

    # Download one blob into the cache, verifying its hash.
    proc _resource_fetch {sum {label ""}} {
        variable registry_url
        set dst [_resource_blob_path $sum]
        if {[file exists $dst]} { return $dst }
        set dir [file dirname $dst]
        if {![file exists $dir]} { mkdir_matching_owner $dir }
        set tmp $dst.part
        if {[catch {
            https_get "${registry_url}/api/v1/ess/blob/$sum" -outfile $tmp -timeout 600000
        } err]} {
            file delete -force $tmp
            error "download of $label failed: $err"
        }
        set got [sha256 -file $tmp]
        if {$got ne $sum} {
            file delete -force $tmp
            error "download of $label corrupted (sha256 $got, want $sum)"
        }
        file rename -force $tmp $dst
        catch {file attributes $dst -permissions 0444}
        catch {fix_file_ownership $dst}
        return $dst
    }

    # ── Sync: registry -> cache + index ────────────────────────────────
    #
    # Returns dict: fetched <n> present <n> errors <list>. A registry that
    # predates resources answers 404; that is not an error.
    #
    proc sync_resources {system {project {}}} {
        variable registry_url
        variable registry_workgroup
        variable current
        if {$project eq {}} { set project $current(project) }
        if {$registry_url eq "" || $registry_workgroup eq ""} {
            error "Registry not configured (use ess::registry_configure)"
        }

        set fetched 0
        set present 0
        set errors {}
        set url "${registry_url}/api/v1/ess/resources/${registry_workgroup}/${system}"
        if {[catch {https_get $url -timeout 15000} response]} {
            if {[string match "HTTP 404*" $response]} {
                return [dict create fetched 0 present 0 errors {}]
            }
            ess_warning "Resource list for $system failed: $response" "sync"
            return [dict create fetched 0 present 0 errors [list "list: $response"]]
        }

        set index [dict create]
        for {set i 0} {1} {incr i} {
            set name [json_get $response resources.$i.name]
            if {$name eq ""} break
            set protocol [json_get $response resources.$i.protocol]
            set sum      [json_get $response resources.$i.sha256]
            set size     [json_get $response resources.$i.size]
            set key [expr {$protocol eq "" ? "_/$name" : "$protocol/$name"}]
            dict set index $key [dict create sha256 $sum size $size \
                kind [json_get $response resources.$i.kind] \
                filename [json_get $response resources.$i.filename] \
                updated_at [json_get $response resources.$i.updatedAt] \
                updated_by [json_get $response resources.$i.updatedBy]]
            if {[file exists [_resource_blob_path $sum]]} {
                incr present
                continue
            }
            ess_info "  Fetching resource $system/$key ([format %.1f [expr {$size/1048576.0}]] MB)" "sync"
            if {[catch {_resource_fetch $sum $system/$key} err]} {
                ess_error "  $err" "sync"
                lappend errors "$key: $err"
            } else {
                incr fetched
            }
        }
        _resource_index_write $project $system $index
        if {$fetched || [llength $errors]} {
            ess_info "Resources $system: $fetched fetched, $present present\
                [expr {[llength $errors] ? ", [llength $errors] failed" : ""}]" "sync"
        }
        return [dict create fetched $fetched present $present errors $errors]
    }

    # ── Resolve: name -> local path (for loaders) ─────────────────────
    proc resource {name args} {
        variable system_path
        variable current
        variable resources_used

        set system $current(system)
        set protocol $current(protocol)
        set project $current(project)
        foreach {opt val} $args {
            switch -- $opt {
                -system   { set system $val }
                -protocol { set protocol $val }
                -project  { set project $val }
                default   { error "ess::resource: unknown option $opt (-system, -protocol, -project)" }
            }
        }
        if {$system eq ""} { error "ess::resource $name: no system loaded (give -system)" }

        set keys [list _/$name]
        if {$protocol ne ""} { set keys [list $protocol/$name _/$name] }

        # 1. published: the index sync wrote
        set index [_resource_index_read $project $system]
        foreach key $keys {
            if {![dict exists $index $key]} continue
            set entry [dict get $index $key]
            set sum [dict get $entry sha256]
            set path [_resource_blob_path $sum]
            if {![file exists $path]} {
                # indexed but not cached (an earlier fetch failed): try now
                if {[catch {_resource_fetch $sum $system/$key} err]} {
                    error "resource $system/$key is published but not on this rig,\
                        and fetching it failed: $err"
                }
            }
            _resource_record $key $sum [dict get $entry size] registry
            return $path
        }

        # 2. unpublished, on this rig only
        set sys_dir [file join $system_path $project $system]
        set local {}
        if {$protocol ne ""} { lappend local $protocol/$name [file join $sys_dir $protocol data $name] }
        lappend local _/$name [file join $sys_dir data $name]
        foreach {key path} $local {
            if {[file exists $path]} {
                ess_warning "resource $system/$key: using unpublished local file $path\
                    (publish it: dservctl resources push $path\
                    $system[expr {$key eq "_/$name" ? "" : "/$protocol"}])" "system"
                _resource_record $key [sha256 -file $path] [file size $path] local
                return $path
            }
        }

        error "resource $name not found for $system/$protocol: publish it with\
            `dservctl resources push FILE $system/$protocol --name $name`\
            and sync, or put it in [file join $sys_dir $protocol data] to try it locally"
    }

    # Record a resolved resource for the data file (ess/resources, JSON).
    proc _resource_record {key sum size source} {
        variable resources_used
        dict set resources_used $key [dict create sha256 $sum size $size source $source]
        set parts {}
        dict for {k v} $resources_used {
            lappend parts [format {"%s":{"sha256":"%s","size":%s,"source":"%s"}} \
                $k [dict get $v sha256] [dict get $v size] [dict get $v source]]
        }
        dservSet ess/resources "\{[join $parts ,]\}"
    }

    # Forget what was resolved: called when a system loads.
    proc resources_reset {} {
        variable resources_used
        set resources_used [dict create]
        dservSet ess/resources "{}"
    }
}
