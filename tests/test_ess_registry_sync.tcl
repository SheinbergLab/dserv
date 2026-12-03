#
# test_ess_registry_sync.tcl
#
#  The project sync light (ess/registry/sync_status) and the auto-push
#  behind it. It used to go wrong four ways:
#    1. a project switch left the PREVIOUS project's state on the light;
#    2. one global "pending" flag pushed whichever project was active when
#       it fired -- edit A, switch to B, and A's edits were never pushed;
#    3. nothing set the light at startup, and the poll only ever set
#       "stale" or cleared it, so "error"/"never_synced" never appeared;
#    4. the auto-push did not look before it pushed, so local edits made
#       while another rig's newer push was unseen replaced that push.
#  Also: pull_project stamped last_sync_at with the rig's clock, which the
#  staleness check compares with the registry's; registry_time_seconds
#  turns the bundle's exportedAt into seconds on the registry clock.
#
#  A UNIT test: the real procs are pulled from lib/ess_configs-1.0.tm,
#  config/configsconf.tcl and lib/ess_registry_configs-1.0.tm and run under
#  plain tclsh, with the registry and datapoints stubbed.
#
#  Run as: tclsh tests/test_ess_registry_sync.tcl   (or: ctest -R ess_registry_sync)
#

set ::REPO [file normalize [file join [file dirname [info script]] ..]]

array set ::DP {}
proc dservSet { name val } { set ::DP($name) $val }
proc dservGet { name } { if {[info exists ::DP($name)]} { return $::DP($name) }; return "" }
proc puts_log { args } {}

proc readfile { rel } {
    set fh [open [file join $::REPO {*}$rel]]
    set s [read $fh]
    close $fh
    return $s
}
set ::cfg_src  [readfile {lib ess_configs-1.0.tm}]
set ::conf_src [readfile {config configsconf.tcl}]
set ::reg_src  [readfile {lib ess_registry_configs-1.0.tm}]

# a proc inside a `namespace eval` block (4-space indent)
proc pull_ns { name ns src } {
    set text [set $src]
    set start [string first "\n    proc $name " $text]
    if { $start < 0 } { puts "FAIL: could not find $name"; exit 1 }
    set end [string first "\n    \}\n" $text $start]
    namespace eval $ns [string range $text [expr {$start + 1}] [expr {$end + 6}]]
}
# a top-level proc in configsconf.tcl
proc pull_top { name } {
    set start [string first "\nproc $name " $::conf_src]
    if { $start < 0 } { puts "FAIL: could not find $name"; exit 1 }
    set end [string first "\n\}\n" $::conf_src $start]
    uplevel #0 [string range $::conf_src [expr {$start + 1}] [expr {$end + 2}]]
}

namespace eval ess::configs {
    variable active_project ""
    variable auto_push_pending [dict create]
    variable auto_push_hold [dict create]
    proc project_activate { name } { variable active_project; set active_project $name }
}
foreach p {mark_modified auto_push_held auto_push_hold auto_push_release
           auto_push_due auto_push_is_pending auto_push_clear note_synced
           list} {
    # `list` too: the real namespace shadows Tcl's list with the config
    # lister, and a bare [list ...] in these procs must not reach it
    pull_ns $p ::ess::configs ::cfg_src
}
pull_ns registry_time_seconds ::ess::registry ::reg_src

# the registry, as the configs subprocess sees it
set ::URL "http://registry:8080"
set ::REG {}            ;# project -> check_registry_status result
set ::CHECKS 0
set ::PUSHED {}
set ::PUSH_FAILS 0
namespace eval ess::registry {
    proc cget { opt } { return $::URL }
    proc check_registry_status { project args } {
        incr ::CHECKS
        if {[dict exists $::REG $project]} { return [dict get $::REG $project] }
        return [dict create status current message "Up to date"]
    }
    # the real push_project ends in note_synced on success
    proc push_project { project args } {
        if {$::PUSH_FAILS} { error "HTTP 0: connection refused" }
        lappend ::PUSHED $project
        ::ess::configs::note_synced $project
        return [dict create success 1]
    }
}

foreach p {auto_push_tick_callback auto_push_project auto_push_retry
           registry_not_found publish_remote_update refresh_sync_status
           project_activate registry_push} {
    pull_top $p
}
set ::auto_push_retry_s 30
# configsconf logs to stdout; keep the test output readable
rename puts real_puts
proc puts { args } { if {[string match "configs:*" [lindex $args end]]} return; real_puts {*}$args }

set FAIL 0
proc check { label got want } {
    if { $got eq $want } { puts "  ok   $label" } else {
        puts "  FAIL $label: got '$got' want '$want'"; set ::FAIL 1
    }
}
proc light {} { dservGet ess/registry/sync_status }
# make a project's pending edit old enough to have settled
proc settle { project } {
    dict set ::ess::configs::auto_push_pending $project [expr {[clock seconds] - 10}]
}
proc reset {} {
    set ::ess::configs::auto_push_pending [dict create]
    set ::ess::configs::auto_push_hold [dict create]
    set ::REG {}
    set ::PUSHED {}
    set ::CHECKS 0
    set ::PUSH_FAILS 0
    set ::URL "http://registry:8080"
    array unset ::DP
}
set STALE [dict create status stale message "Registry updated by kim on rig2" \
               pushed_by kim source_rig rig2 pushed_at 1000]
set DOWN  [dict create status error message "HTTP 0: connection timed out"]
set GONE  [dict create status error message {HTTP 404: {"error":"project not found: lab/b"}}]

puts "1. the light follows the active project"
reset
project_activate a
::ess::configs::mark_modified
check "an edit shows modified" [light] modified
project_activate b
check "switching to an untouched, current project shows synced" [light] synced
project_activate a
check "switching back to the edited one shows modified" [light] modified
project_activate ""
check "no active project: no light" [light] ""

puts "2. each project's edits are pushed, not the active project's"
reset
project_activate a
::ess::configs::mark_modified
project_activate b
settle a
auto_push_tick_callback queueTimer/1 {}
check "A's edits went to the registry" $::PUSHED a
check "nothing left pending for A" [::ess::configs::auto_push_is_pending a] 0
check "B's light was not touched by A's push" [light] synced
::ess::configs::mark_modified a
check "an edit to a non-active project leaves the light alone" [light] synced
::ess::configs::mark_modified b
settle a; settle b
auto_push_tick_callback queueTimer/1 {}
check "two settled projects both push" [lsort $::PUSHED] {a a b}

puts "3. the light is computed, not inherited"
reset
project_activate a
check "startup / current: synced" [refresh_sync_status] synced
dict set ::REG a $GONE
check "not on the registry: never_synced" [refresh_sync_status] never_synced
dict set ::REG a $DOWN
check "registry unreachable: error" [refresh_sync_status] error
dict set ::REG a $STALE
check "another rig pushed: stale" [refresh_sync_status] stale
check "...and says who" [dict get [dservGet ess/registry/remote_update] source_rig] rig2
set ::URL ""
check "no registry configured: no light" [refresh_sync_status] ""

puts "4. no auto-push over a newer push from another rig"
reset
project_activate a
dict set ::REG a $STALE
::ess::configs::mark_modified
settle a
auto_push_tick_callback queueTimer/1 {}
check "the push is held" $::PUSHED {}
check "the light shows the conflict" [light] conflict
check "held as a conflict" [::ess::configs::auto_push_held a] conflict
set ::CHECKS 0
auto_push_tick_callback queueTimer/1 {}
check "a held conflict is not re-checked every tick" $::CHECKS 0
check "...nor pushed" $::PUSHED {}
::ess::configs::mark_modified
check "more edits keep the conflict showing" [light] conflict
refresh_sync_status
check "the poll keeps it a conflict while the registry is newer" [light] conflict
registry_push a
check "an explicit Push resolves it" [light] synced
check "...and releases the hold" [::ess::configs::auto_push_held a] ""

reset
project_activate a
::ess::configs::mark_modified
dict set ::REG a $STALE
check "the poll alone spots a conflict" [refresh_sync_status] conflict
dict set ::REG a [dict create status current message "Up to date"]
check "once in step again (a merge pull), back to modified" [refresh_sync_status] modified
settle a
auto_push_tick_callback queueTimer/1 {}
check "...and the auto-push goes ahead" $::PUSHED a

puts "5. an unreachable registry backs off"
reset
project_activate a
dict set ::REG a $DOWN
::ess::configs::mark_modified
settle a
auto_push_tick_callback queueTimer/1 {}
check "no push while unreachable" $::PUSHED {}
check "the light says so" [light] error
check "edits still pending" [::ess::configs::auto_push_is_pending a] 1
set ::CHECKS 0
auto_push_tick_callback queueTimer/1 {}
check "no new check until the retry time" $::CHECKS 0
dict set ::ess::configs::auto_push_hold a [list retry [expr {[clock seconds] - 1}]]
dict set ::REG a [dict create status current message "Up to date"]
auto_push_tick_callback queueTimer/1 {}
check "after the retry time it pushes" $::PUSHED a
check "...and the light is green" [light] synced

reset
project_activate a
dict set ::REG a [dict create status current message "Up to date"]
set ::PUSH_FAILS 1
::ess::configs::mark_modified
settle a
auto_push_tick_callback queueTimer/1 {}
check "a failing push is held for retry too" [::ess::configs::auto_push_held a] retry
check "...and shows as an error" [light] error

puts "6. a project not yet on the registry is created by the auto-push"
reset
project_activate a
dict set ::REG a $GONE
::ess::configs::mark_modified
settle a
auto_push_tick_callback queueTimer/1 {}
check "a 404 does not block the first push" $::PUSHED a

puts "7. registry times"
set want [clock scan "2026-12-03 16:20:00" -format "%Y-%m-%d %H:%M:%S" -gmt 1]
check "UTC with nanoseconds" [ess::registry::registry_time_seconds 2026-12-03T16:20:00.123456789Z] $want
check "an offset" [ess::registry::registry_time_seconds 2026-12-03T11:20:00-05:00] $want
check "no fraction" [ess::registry::registry_time_seconds 2026-12-03T16:20:00Z] $want
check "junk is empty" [ess::registry::registry_time_seconds 0001-01-01] ""
check "missing is empty" [ess::registry::registry_time_seconds ""] ""

if { $FAIL } { puts "SOME CHECKS FAILED"; exit 1 }
puts "all checks passed"
