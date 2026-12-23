#
# configsconf.tcl - Configs Manager subprocess configuration
#
# Unified management for projects, configs, and queues.
#
# Architecture:
#   - Projects own configs and queues (single ownership)
#   - Configs are complete runnable units (include file_template)
#   - Queues are ordered sequences of config references
#
# Commands via "send configs ...":
#
#   Projects:
#     project_create, project_get, project_list, project_update, project_delete
#     project_activate, project_deactivate, project_active
#     project_export, project_import
#
#   Configs:
#     config_save, config_load, config_run, config_list, config_get
#     config_update, config_archive, config_delete, config_clone
#
#   Queues:
#     queue_create, queue_get, queue_list, queue_update, queue_delete
#     queue_add, queue_remove, queue_clear
#     queue_start, queue_stop, queue_pause, queue_resume
#     queue_skip, queue_next
#
#   Registry Sync:
#     registry_configure, registry_push, registry_pull
#     registry_list_projects, registry_sync_status
#

package require dlsh
package require qpcs
package require tcljson

tcl::tm::add $dspath/lib

errormon enable
proc exit {args} { error "exit not available for this subprocess" }

package require ess_configs
package require ess_queues
package require ess_registry
package require ess_registry_configs

load ${dspath}/modules/dserv_timer[info sharedlibextension]

#=========================================================================
# Initialize
#=========================================================================

set configs_db [file join $dspath db configs.db]
file mkdir [file dirname $configs_db]

ess::configs::init $configs_db
::ess_queues::init [ess::configs::get_db]

# Initialize registry from saved datapoints
ess::registry::init_from_dserv

# Restore the persisted active project BEFORE the initial publish, so the
# interp variable, projects/active, and the published lists all come up
# consistent after any restart (a mismatch here made the GUI render the
# cross-project config union).
ess::configs::restore_active_project

ess::configs::publish_all

#=========================================================================
# Single config queue
#=========================================================================

proc queue_run_config {config_name args} {
    # Start the orchestration timer
    queue_timer_start 500    
    ::ess_queues::run_single $config_name {*}$args
}

#=========================================================================
# Timer-based Queue Orchestration
#=========================================================================

variable queue_timer_running 0

proc queue_tick_callback {dpoint data} {
    ::ess_queues::tick
}

proc queue_timer_setup {} {
    timerPrefix queueTimer
    dservAddExactMatch queueTimer/0
    dpointSetScript queueTimer/0 queue_tick_callback
}

proc queue_timer_start {{interval_ms 500}} {
    variable queue_timer_running
    if {$queue_timer_running} { return }
    timerTickInterval $interval_ms $interval_ms
    set queue_timer_running 1
}

proc queue_timer_stop {} {
    variable queue_timer_running
    if {!$queue_timer_running} { return }
    timerStop
    set queue_timer_running 0
}

queue_timer_setup

#=========================================================================
# Auto-Push (Timer 1) - push local changes to registry after settling
#=========================================================================

variable auto_push_settle_ms 3000
variable auto_push_interval_ms 1000
variable auto_push_retry_s 30

proc auto_push_tick_callback {dpoint data} {
    # every project whose edits have settled, not just the active one
    foreach project [::ess::configs::auto_push_due 3] {
        auto_push_project $project
    }
}

# Push one project's settled edits -- unless the registry holds a newer push
# from another rig. The push replaces the registry's copy wholesale, so
# pushing then would silently delete that rig's changes; hold it as a
# conflict for the user to settle with an explicit Push (keep ours) or Pull
# (take theirs).
proc auto_push_project {project} {
    if {[::ess::configs::auto_push_held $project] ne ""} { return }
    # no registry yet: keep the edits pending until one is configured
    if {[ess::registry::cget -url] eq ""} { return }

    set check [ess::registry::check_registry_status $project -timeout 2000]
    switch -- [dict get $check status] {
        stale {
            ::ess::configs::auto_push_hold $project conflict
            if {$project eq $::ess::configs::active_project} {
                publish_remote_update $check
                dservSet ess/registry/sync_status "conflict"
            }
            puts "configs: auto-push of $project held: [dict get $check message]"
            return
        }
        error {
            # 404 = not on the registry yet; the push creates it
            if {![registry_not_found $check]} {
                auto_push_retry $project [dict get $check message]
                return
            }
        }
    }

    if {[catch { registry_push $project } err]} {
        auto_push_retry $project $err
    }
}

# The registry could not be reached: keep the edits pending and retry in
# auto_push_retry_s, rather than every tick (each try can block this
# interp for its whole HTTP timeout).
proc auto_push_retry {project err} {
    variable auto_push_retry_s
    ::ess::configs::auto_push_hold $project retry \
        [expr {[clock seconds] + $auto_push_retry_s}]
    if {$project eq $::ess::configs::active_project} {
        dservSet ess/registry/sync_status "error"
    }
    puts "configs: auto-push of $project failed (retry in ${auto_push_retry_s}s): $err"
}

proc registry_not_found {check} {
    string match "HTTP 404*" [dict get $check message]
}

proc publish_remote_update {check} {
    dservSet ess/registry/remote_update [dict create \
        pushed_by [dict get $check pushed_by] \
        source_rig [dict get $check source_rig] \
        pushed_at [dict get $check pushed_at]]
}

# Recompute ess/registry/sync_status for the ACTIVE project from scratch:
# its pending edits and a live registry check. Called by the poll and
# directly whenever the answer may have changed (startup, project switch,
# registry configured, pull) -- the light used to carry the previous
# project's state, and nothing set it at all until the first push.
#   ""            no active project, or no registry configured
#   synced        registry and local agree
#   modified      local edits waiting for the auto-push
#   stale         another rig pushed since our last sync (pull to update)
#   conflict      both: local edits AND a newer push elsewhere (held)
#   never_synced  the project is not on the registry
#   error         the registry could not be reached
proc refresh_sync_status {} {
    set project $::ess::configs::active_project
    if {$project eq "" || [ess::registry::cget -url] eq ""} {
        dservSet ess/registry/sync_status ""
        return ""
    }

    set pending [::ess::configs::auto_push_is_pending $project]
    set check [ess::registry::check_registry_status $project -timeout 2000]
    switch -- [dict get $check status] {
        stale {
            publish_remote_update $check
            if {$pending} {
                ::ess::configs::auto_push_hold $project conflict
                set status conflict
            } else {
                set status stale
            }
        }
        current {
            # in step with the registry again (a pull merged, or the other
            # rig's push was ours after all): a conflict hold is moot
            if {[::ess::configs::auto_push_held $project] eq "conflict"} {
                ::ess::configs::auto_push_release $project
            }
            set status [expr {$pending ? "modified" : "synced"}]
        }
        default {
            if {[registry_not_found $check]} {
                set status [expr {$pending ? "modified" : "never_synced"}]
            } else {
                set status error
            }
        }
    }
    dservSet ess/registry/sync_status $status
    return $status
}

proc auto_push_timer_setup {} {
    dservAddExactMatch queueTimer/1
    dpointSetScript queueTimer/1 auto_push_tick_callback
}

proc auto_push_timer_start {{interval_ms 1000}} {
    variable auto_push_interval_ms
    set auto_push_interval_ms $interval_ms
    timerTickInterval 1 $interval_ms $interval_ms
    puts "configs: Auto-push polling started (${interval_ms}ms)"
}

auto_push_timer_setup

#=========================================================================
# Registry Poll (Timer 2) - check for remote changes
#=========================================================================

variable registry_poll_interval_ms 30000

proc registry_poll_callback {dpoint data} {
    if {[catch { refresh_sync_status } err]} {
        puts "configs: registry poll failed: $err"
    }
}

proc registry_poll_setup {} {
    dservAddExactMatch queueTimer/2
    dpointSetScript queueTimer/2 registry_poll_callback
}

proc registry_poll_start {{interval_ms 30000}} {
    variable registry_poll_interval_ms
    set registry_poll_interval_ms $interval_ms
    timerTickInterval 2 $interval_ms $interval_ms
    puts "configs: Registry polling started (${interval_ms}ms)"
}

registry_poll_setup

#=========================================================================
# ESS State Monitoring
#=========================================================================

proc on_ess_run_state_change {dpoint data} {
    ::ess_queues::on_ess_run_state $data
}

dservAddExactMatch ess/run_state
dpointSetScript ess/run_state on_ess_run_state_change

# time for a person to get from this page to the display
proc queue_start_delay_check {v} {
    if {![string is integer -strict $v] || $v < 0 || $v > 60} {
        error "whole seconds, 0 to 60"
    }
    return $v
}
proc queue_start_delay_apply {v} { set ::ess_queues::start_delay_s $v }

package require settings
settings::declare queue start_delay -default 5 -type int \
    -doc "seconds a queue waits, data file open, before it starts a run whose
subject is a person (one who takes a participant id): time to get
from the control page to the display. Go starts at once, Close Run
cancels. 0 is no wait. Other subjects never wait." \
    -validate {queue_start_delay_check} -apply {queue_start_delay_apply}
queue_start_delay_apply [settings::get queue start_delay]

# a held run (juice low, no stim) shows on the Queues tab
proc on_ess_hold_change {dpoint data} {
    ::ess_queues::on_ess_hold $data
}

dservAddExactMatch ess/hold
dpointSetScript ess/hold on_ess_hold_change

# a queue waiting on a participant id continues when one is bound
proc on_ess_participant_change {dpoint data} {
    ::ess_queues::on_ess_participant $data
}

dservAddExactMatch ess/participant
dpointSetScript ess/participant on_ess_participant_change

#=========================================================================
# Participant Watchdog (Timer 3) - end an idle participant binding
#=========================================================================
#
# ESS owns the rule (ess::participant_expire) and publishes when the binding
# would lapse; this only supplies the clock, and reads a datapoint each tick
# so nothing is sent to ess until there is something to expire.
#
proc participant_watchdog_callback {dpoint data} {
    if {![dservExists ess/participant_expires]} { return }
    set expires [dservGet ess/participant_expires]
    if {![string is integer -strict $expires] || $expires <= 0} { return }
    if {[clock seconds] < $expires} { return }
    catch { send ess ::ess::participant_expire }
}

dservAddExactMatch queueTimer/3
dpointSetScript queueTimer/3 participant_watchdog_callback
timerTickInterval 3 30000 30000

proc on_ess_snapshot_change {dpoint_name value} {
    if {$value ne "" && [json_get $value source] eq "config"} {
        # Config load completed on ESS side - finalize bookkeeping
        ess::configs::load_complete
        return
    }
    # Manual load (not from config) - clear current config
    ess::configs::load_clear
    ess::configs::clear_current
}

dservAddExactMatch ess/snapshot
dpointSetScript ess/snapshot on_ess_snapshot_change

# every param change re-judges whether the setup still matches its config
proc on_ess_params_change {dpoint_name value} {
    ess::configs::publish_current_modified
}
dservAddExactMatch ess/params
dpointSetScript ess/params on_ess_params_change

# every variant load describes its params; keep that per variant so the
# config manager can show types and defaults for systems not loaded
proc on_ess_param_schema_change {dpoint_name value} {
    catch { ess::configs::schema_store $value }
}
dservAddExactMatch ess/param_schema
dpointSetScript ess/param_schema on_ess_param_schema_change

# a failed load publishes no snapshot; release an async config load's flag
proc on_ess_load_error {dpoint_name value} {
    if {$value ne "" && [json_get $value severity] eq "error"} {
        ess::configs::load_failed
    }
}
dservAddExactMatch ess/load_error
dpointSetScript ess/load_error on_ess_load_error

#=========================================================================
# Project Commands
#=========================================================================

proc project_create {name args} { ess::configs::project_create $name {*}$args }
proc project_get {name} { ess::configs::project_get $name }
proc project_list {} { ess::configs::project_list }
proc project_update {name args} { ess::configs::project_update $name {*}$args }
proc project_delete {name} {
    set was_active [expr {$name eq $::ess::configs::active_project}]
    ess::configs::project_delete $name
    if {$was_active} { catch { refresh_sync_status } }
}
proc project_exists {name} { ess::configs::project_exists $name }

# the sync light describes the active project: recompute it on a switch
proc project_activate {name} {
    ess::configs::project_activate $name
    catch { refresh_sync_status }
}
proc project_deactivate {} { project_activate "" }
proc project_active {} { ess::configs::project_active }

#=========================================================================
# Config Commands
#=========================================================================

proc config_publish_all {} { ess::configs::publish_all }

proc config_create {name system protocol variant args} {
    set project $::ess::configs::active_project
    ess::configs::create $project $name $system $protocol $variant {*}$args
}

# Save current ESS state
# Usage: config_save "name" ?-description text? ?-tags {t1 t2}? ?-file_template "{subject}_{date}"?
proc config_save {name args} {
    ess::configs::save_current $name {*}$args
}

# Load config into ESS (setup only)
# Usage: config_load "name" ?-project "proj"?
proc config_load {name_or_id args} {
    ess::configs::load $name_or_id {*}$args
}

# Run config (load + open file + start)
# Usage: config_run "name" ?-project "proj"? ?-auto_start 1?
proc config_run {name_or_id args} {
    ess::configs::run $name_or_id {*}$args
}

# List configs (in active project by default)
# Usage: config_list ?-project "proj"? ?-tags {t1}? ?-system "sys"? ?-all 1?
proc config_list {args} {
    ess::configs::list {*}$args
}

# Get full config details
# Usage: config_get "name" ?-project "proj"?
proc config_get {name_or_id args} {
    ess::configs::get $name_or_id {*}$args
}

proc config_get_json {name args} {
    set config [ess::configs::get $name {*}$args]
    if {$config eq ""} {
        return "{}"
    }
    return [dict_to_json $config]
}

# Check if config exists
proc config_exists {name_or_id args} {
    ess::configs::exists $name_or_id {*}$args
}

# Clone config
# Usage: config_clone "source" "newname" ?-to_project "proj"? ?-subject "new_subj"?
proc config_clone {source new_name args} {
    ess::configs::clone $source $new_name {*}$args
}

# Update config
# Usage: config_update "name" -description "text" -file_template "..."
proc config_update {name_or_id args} {
    ess::configs::update $name_or_id {*}$args
}

# Write the running setup's params and variant args into an existing config
# (keeps its name, description, subject, tags and file template). Refused
# unless the config's system/protocol/variant is the one loaded.
# Usage: config_update_from_current "name" ?-project "proj"?
proc config_update_from_current {name_or_id args} {
    ess::configs::update_from_current $name_or_id {*}$args
}

# One config plus its variant's cached param schema, as JSON (config manager)
# Usage: config_detail_json "name" ?-project "proj"?
proc config_detail_json {name_or_id args} {
    ess::configs::detail_json $name_or_id {*}$args
}

# Several configs' params and schemas as JSON, for a bulk edit preview
# Usage: config_bulk_json {name1 name2 ...} ?-project "proj"?
proc config_bulk_json {names args} {
    ess::configs::bulk_json $names {*}$args
}

# Store (or with -unset 1, stop storing) one param in several configs
# Usage: config_set_param_bulk {name1 name2 ...} param value ?-unset 1?
proc config_set_param_bulk {names param value args} {
    ess::configs::set_param_bulk $names $param $value {*}$args
}

# Archive (soft delete) - fails if config is in any queue
proc config_archive {name_or_id args} {
    ess::configs::archive $name_or_id {*}$args
}

# Hard delete - fails if config is in any queue
proc config_delete {name_or_id args} {
    ess::configs::delete $name_or_id {*}$args
}


# Local mirror of ::ess::strip_comments — this subprocess does not load the
# full ess package. Removes comment lines from a Tcl block while preserving
# multi-line braced values, so '#' lines embedded in variant script blocks
# don't corrupt the dict parsing below.
proc strip_comments {body} {
    set out {}
    set accum {}
    foreach line [split $body \n] {
        if {$accum eq ""} { set accum $line } else { append accum \n $line }
        if {[info complete $accum]} {
            if {[string index [string trimleft $accum] 0] ne "#"} {
                append out $accum \n
            }
            set accum {}
        }
    }
    return $out
}

proc config_get_variant_options {system protocol variant} {
    set system_path [dservGet ess/system_path]
    if {$system_path eq ""} {
        return "{\"error\":\"System path not available\"}"
    }
    
    set project [dservGet ess/project]
    if {$project eq ""} {
        set project "ess"
    }
    
    set variants_file [file join $system_path $project $system $protocol ${protocol}_variants.tcl]
    
    if {![file exists $variants_file]} {
        return "{\"error\":\"Variants file not found: $variants_file\"}"
    }
    
    set fd [::open $variants_file r]
    set contents [::read $fd]
    ::close $fd
    
    set safe [interp create]
    
    $safe eval {
	lappend auto_path [zipfs root]/dlsh/lib
	package require dlsh
        proc namespace {cmd args} {
            if {$cmd eq "eval"} {
                uplevel #0 [lindex $args end]
            }
        }
        
        proc package {args} {}
        
        proc variable {name args} {
            if {[llength $args] == 1} {
                uplevel 1 [list set $name [lindex $args 0]]
            }
        }
    }
    
    if {[catch {$safe eval $contents} err]} {
        interp delete $safe
        return "{\"error\":\"Could not parse file: $err\"}"
    }
    
    if {[catch {set variants_body [$safe eval {set variants}]} err]} {
        interp delete $safe
        return "{\"error\":\"Could not find variants definition\"}"
    }
    
    interp delete $safe
    
    if {$variants_body eq ""} {
        return "{\"error\":\"Could not find variants definition\"}"
    }

    set variants_body [strip_comments $variants_body]
    if {[catch {set variants_dict [dict create {*}$variants_body]} err]} {
        return "{\"error\":\"Could not parse variants: $err\"}"
    }

    if {![dict exists $variants_dict $variant]} {
        return "{\"error\":\"Variant '$variant' not found\"}"
    }

    set variant_def [strip_comments [dict get $variants_dict $variant]]

    set loader_options {}
    if {[dict exists $variant_def loader_options]} {
        set loader_options [strip_comments [dict get $variant_def loader_options]]
    }
    
    package require yajltcl
    set obj [yajl create #auto]
    
    $obj map_open
    $obj string "loader_options" map_open
    
    dict for {arg_name options_list} $loader_options {
        $obj string $arg_name array_open
        
        foreach opt $options_list {
            $obj map_open
            
            if {[llength $opt] == 2} {
                set lbl [lindex $opt 0]
                set val [lindex $opt 1]
                if {[llength $val] > 1} {
                    set val [list {*}$val]
                }
            } else {
                set lbl $opt
                set val $opt
            }
            
            $obj string "label" string $lbl
            $obj string "value" string $val
            
            $obj map_close
        }
        
        $obj array_close
    }
    
    $obj map_close
    $obj map_close
    
    set result [$obj get]
    $obj delete
    return $result
}

#=========================================================================
# Queue Commands
#=========================================================================

# Create queue in active project
# Usage: queue_create "name" ?-project "proj"? ?-description text? ?-auto_start 1?
proc queue_create {name args} {
    ::ess_queues::queue_create $name {*}$args
}

# Get queue details
proc queue_get {name args} {
    ::ess_queues::queue_get $name {*}$args
}


# JSON wrapper for queue_get (for JS clients)  
proc queue_get_json {name args} {
    ::ess_queues::queue_get_json $name {*}$args
}

proc queue_publish_list {} { ::ess_queues::publish_list }

# List queues (in active project by default)
proc queue_list {args} {
    ::ess_queues::queue_list {*}$args
}

# Update queue settings
proc queue_update {name args} {
    ::ess_queues::queue_update $name {*}$args
}

# Delete queue
proc queue_delete {name args} {
    ::ess_queues::queue_delete $name {*}$args
}

# Return list of queue names that reference the given config
proc config_queues_using {config_name args} {
    ::ess_queues::config_queues_using $config_name {*}$args
}

#=========================================================================
# Queue Item Commands
#=========================================================================

# Add config to queue (by name, looked up in same project)
# Usage: queue_add "queue" "config" ?-repeat N? ?-pause_after N? ?-notes text?
proc queue_add_item {queue_name config_name args} {
    ::ess_queues::queue_add_item $queue_name $config_name {*}$args
}

# Remove item from queue by position
proc queue_remove_item {queue_name position args} {
    ::ess_queues::queue_remove_item $queue_name $position {*}$args
}

# Update item from queue by position
proc queue_update_item {queue_name position args} {
    ::ess_queues::queue_update_item $queue_name $position {*}$args
}

proc queue_clear_items {queue_name args} {
    ::ess_queues::queue_clear_items $queue_name {*}$args
}

#=========================================================================
# Queue Run Control
#=========================================================================

proc run_close {} {
    ::ess_queues::run_close
}

# Start running a queue
proc queue_start {name args} {
    queue_timer_start 500
    ::ess_queues::queue_start $name {*}$args
}

# Stop queue entirely
proc queue_stop {} {
    ::ess_queues::queue_stop
    queue_timer_stop
}

# Pause queue
proc queue_pause {} {
    ::ess_queues::queue_pause
}

# Resume paused queue
proc queue_resume {} {
    ::ess_queues::queue_resume
}

# Skip current item (ignore remaining repeats)
proc queue_skip {} {
    ::ess_queues::queue_skip
}

# Advance to next run (respects repeats)
proc queue_next {args} {
    ::ess_queues::queue_next {*}$args
}

# Reset queue to beginning (position 0, idle state)
proc queue_reset {} {
    ::ess_queues::queue_reset
}

# Get current queue state
proc queue_status {} {
    return [list \
        status [dservGet queues/status] \
        active [dservGet queues/active] \
        project [dservGet queues/project] \
        position [dservGet queues/position] \
        total [dservGet queues/total] \
        current_config [dservGet queues/current_config] \
        run_count [dservGet queues/run_count] \
        repeat_count [dservGet queues/repeat_count]]
}

#=========================================================================
# Registry Sync Commands
#=========================================================================

# Configure registry connection
# Usage: registry_configure -url "http://server:8080" -workgroup "mylab" ?-user "dave"?
proc registry_configure {args} {
    ess::registry::configure {*}$args
    
    # Publish config for UI
    dservSet registry/config [dict create \
        url [ess::registry::cget -url] \
        workgroup [ess::registry::cget -workgroup] \
        user [ess::registry::cget -user]]

    catch { refresh_sync_status }
}

# Push local project to registry
# Usage: registry_push "project_name"
proc registry_push {project_name} {
    set result [ess::registry::push_project $project_name]
    
    # Publish result for UI
    dservSet registry/last_operation [dict create \
        action "push" \
        project $project_name \
        success [dict get $result success] \
        timestamp [clock seconds]]
    
    return $result
}

# Pull project from registry to local
# Usage: registry_pull "project_name" ?-overwrite 1?
proc registry_pull {project_name args} {
    set overwrite 0
    foreach {opt val} $args {
        if {$opt eq "-overwrite"} {
            set overwrite $val
        }
    }
    
    set result [ess::registry::pull_project $project_name -overwrite $overwrite]
    
    # Publish result for UI
    dservSet registry/last_operation [dict create \
        action "pull" \
        project $project_name \
        success [dict get $result success] \
        timestamp [clock seconds]]
    
    # Refresh UI lists
    ess::configs::publish_all

    # a merge (no -overwrite) or a rolled-back import is not simply
    # "synced": ask the registry
    if {$project_name eq $::ess::configs::active_project} {
        catch { refresh_sync_status }
    }

    return $result
}

# List projects available on registry
# Usage: registry_list_projects
proc registry_list_projects {} {
    ess::registry::list_projects
}

# List projects available on registry as JSON
# Usage: registry_list_projects_json
proc registry_list_projects_json {} {
    ess::registry::list_projects_json
}

# Get project from registry (without importing)
# Usage: registry_get_project "project_name"
proc registry_get_project {name} {
    ess::registry::get_project $name
}

# Check sync status of local project
# Usage: registry_sync_status "project_name"
proc registry_sync_status {project_name} {
    ess::registry::project_sync_status $project_name
}

# Get current registry configuration
proc registry_config {} {
    dict create \
        url [ess::registry::cget -url] \
        workgroup [ess::registry::cget -workgroup] \
        user [ess::registry::cget -user]
}

#=========================================================================
# Startup Complete
#=========================================================================

# Start auto-push and registry polling timers
auto_push_timer_start 1000
registry_poll_start 30000

# set the sync light now rather than at the first 30 s poll
catch { refresh_sync_status }

puts "Configs Manager subprocess ready"
puts "  Database: $configs_db"
puts "  Project: project_create, project_activate, project_list"
puts "  Config:  config_save, config_load, config_run, config_list"
puts "  Queue:   queue_create, queue_add, queue_start, queue_stop"
puts "  Registry: registry_configure, registry_push, registry_pull"
puts "  Auto-push: enabled (1s check, 3s settle)"
puts "  Registry poll: enabled (30s interval)"
