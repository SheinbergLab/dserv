#
# test_ess_queue_marks.tcl
#
#  Which runs of a queue are over, which was cut short, and which is next.
#  A queue without auto_advance waits in between_runs after each run, its
#  file closed; the page could not tell that from a run still open, and a
#  click on any row went to the next one. Now queues/state carries done,
#  stopped and next_position, and queue_next takes -position.
#
#  The real lib/ess_queues-1.0.tm, with ESS, the database and the configs
#  stubbed.
#
#  Run as: tclsh tests/test_ess_queue_marks.tcl  (or: ctest -R ess_queue_marks)
#

set REPO [file normalize [file join [file dirname [info script]] ..]]
array set ::DP {}
proc dservSet { name val } { set ::DP($name) $val }
proc dservGet { name } { return $::DP($name) }
proc send { interp script } {
    switch -glob -- $script {
        "*file_open*"  { incr ::opened; set ::isopen 1; return 1 }
        "*file_close*" { set ::isopen 0; return 1 }
        "*participant_required*" { return 0 }
        "*subject_takes_participant*" { return $::PERSON }
        "ess::start" { incr ::starts; set ::DP(ess/status) running; return 1 }
        default { return 1 }
    }
}
namespace eval ess::configs {
    proc load_blocker {} { return $::BLOCK }
    proc project_active {} { return P }
    proc get { id args } { return [dict create name $id project_name P subject x file_template {}] }
    proc load_sync { config } { lappend ::loaded [dict get $config name] }
    proc effective_subject { c } { return x }
}
source [file join $REPO lib ess_queues-1.0.tm]
namespace eval ess_queues {
    variable flush_delay_ms -1
    proc log { args } {}
    proc get_queue_id { name project } { return 1 }
    proc generate_file_basename_queue { c } { return f }
}
# items: config names; REP: repeats per item; AUTO: auto_advance; PAUSE
proc db { cmd args } {
    set sql [lindex $args 0]
    switch -glob -- $sql {
        "*COUNT(\\*)*" { return [llength $::ITEMS] }
        "*auto_start*" { return [list 1 $::AUTO 1] }
        "*qi.config_id*" {
            set p $::ess_queues::state(position)
            if { $p >= [llength $::ITEMS] } { return "" }
            set c [lindex $::ITEMS $p]
            return [list $c $::REP $::PAUSE $c]
        }
    }
    return ""
}
set ::ess_queues::db db

set FAIL 0
proc check { label got want } {
    if { $got eq $want } { puts "  ok   $label" } else {
        puts "  FAIL $label: got '$got' want '$want'"; set ::FAIL 1
    }
}
proc J { key } {
    regexp "\"$key\":(\\\[\[0-9,\]*\\\]|-?\[0-9\]+|\"\[^\"\]*\")" $::DP(queues/state) -> v
    return [string trim $v \"]
}
# status, done, stopped, next: as the page gets them
proc S {} { list [J status] [J done] [J stopped] [J next_position] }
proc complete {} { ::ess_queues::on_ess_run_state complete; ::ess_queues::tick }
proc begin { args } {
    array set ::DP {ess/participant h001 ess/run_state idle}
    set ::DP(ess/status) stopped; set ::PERSON 0; set ::starts 0
    set ::BLOCK ""; set ::REP 1; set ::AUTO 0; set ::PAUSE 0
    set ::ITEMS {practice r1 r2 r3}
    foreach { k v } $args { set ::$k $v }
    set ::loaded {}; set ::opened 0; set ::isopen 0
    ::ess_queues::queue_stop
}

puts "a queue started at its second row, one run at a time:"
begin
::ess_queues::queue_start q -position 1
check "open: running, nothing done"  [S] {running {[]} {[]} 2}
complete
check "over: closed, done, r2 next"  [concat [S] $::isopen] {between_runs {[1]} {[]} 2 0}
::ess_queues::queue_next
check "next goes to r2"              [list [J position] $::loaded] {2 {r1 r2}}
complete
::ess_queues::queue_next
complete
check "the last run finishes the queue, skipped rows or not" [S] {finished {[1,2,3]} {[]} -1}

puts "\nthe row clicked is the row run:"
begin
::ess_queues::queue_start q
complete
::ess_queues::queue_next -position 2
check "from between_runs"            [list [J position] $::loaded] {2 {practice r2}}
complete
check "next is still what follows"   [S] {between_runs {[0,2]} {[]} 3}
::ess_queues::queue_next -position 1
complete
check "going back: next skips what is done" [S] {between_runs {[0,1,2]} {[]} 3}
::ess_queues::queue_next -position 3
complete
check "finished"                     [J status] finished
::ess_queues::queue_next -position 1
check "a finished queue takes one more run" [list [J status] [J position]] {running 1}
complete
check "and is finished after it"     [S] {finished {[0,1,2,3]} {[]} -1}
foreach bad { 4 -1 x } {
    check "no row $bad"  [catch { ::ess_queues::queue_next -position $bad }] 1
}
set ::BLOCK "ESS is running"
check "not while ESS is busy"        [catch { ::ess_queues::queue_next -position 0 }] 1
check "...and nothing moved"         [list [J status] [J position]] {finished 1}

puts "\nclosed before its last trial:"
begin
::ess_queues::queue_start q
::ess_queues::run_close
check "Close asks ESS's own way out" $::DP(ess/run_state) complete
complete
check "stopped, not done"            [S] {between_runs {[]} {[0]} 1}
::ess_queues::queue_next -position 0
complete
check "run again to the end: done"   [S] {between_runs {[0]} {[]} 1}
::ess_queues::queue_next
::ess_queues::queue_skip
check "skipping an open run stops it" [list [J stopped] [J position]] {{[1]} 2}

puts "\nrepeats: done after the last one:"
begin REP 2
::ess_queues::queue_start q
complete
check "one of two: still on it"      [list [J status] [J done] [J run_count]] {running {[]} 2}
complete
check "two of two"                   [S] {between_runs {[0]} {[]} 1}

puts "\nunattended queues go on as before:"
begin AUTO 1
::ess_queues::queue_start q -position 2
complete
check "advances by itself"           [list [J status] [J position] [J done]] {running 3 {[2]}}
complete
check "ends"                         [list [J status] [J done]] {finished {[2,3]}}
begin AUTO 0 PAUSE 1 ITEMS r1
::ess_queues::queue_start q
complete
check "pause after the last run"     [J status] between_runs
set ::ess_queues::state(pause_until) 1
::ess_queues::tick
check "...then finished"             [J status] finished

puts "\nmarks belong to one pass by one participant:"
begin
::ess_queues::queue_start q
complete
::ess_queues::on_ess_participant ""
::ess_queues::on_ess_participant h001
check "same id bound again: kept"    [J done] {[0]}
::ess_queues::on_ess_participant h002
check "someone else: cleared"        [J done] {[]}
::ess_queues::queue_next
complete
::ess_queues::queue_reset
check "reset clears"                 [S] {idle {[]} {[]} 1}
::ess_queues::queue_start q
complete
::ess_queues::queue_stop
check "stop clears"                  [J done] {[]}

puts "\na person gets time to reach the display:"
proc left {} { J pause_remaining }
proc sooner { s } { incr ::ess_queues::state(start_at) [expr {-1000*$s}]; ::ess_queues::tick }
begin
::ess_queues::queue_start q
check "an animal does not wait"      [list $::starts [left]] {1 0}
begin PERSON 1
::ess_queues::queue_start q
check "file open, not started"       [list [J status] $::isopen $::starts [left]] {running 1 0 5}
sooner 2
check "counts down"                  [list $::starts [left]] {0 3}
sooner 3
check "then starts, once"            [list $::starts [left]] {1 0}
::ess_queues::tick
check "and only once"                $::starts 1
complete
set ::DP(ess/status) stopped
::ess_queues::queue_next
check "the next run waits too"       [list $::starts [left]] {1 5}
set ::DP(ess/status) running
::ess_queues::tick
sooner 10
check "Go cuts it short"             [list $::starts [left]] {1 0}
complete
set ::DP(ess/status) stopped
::ess_queues::queue_next
::ess_queues::run_close
sooner 10
check "Close cancels it"             $::starts 1
complete
check "...and closes the file"       [list [J status] $::isopen [J stopped]] {between_runs 0 {[2]}}
set ::ess_queues::start_delay_s 0
::ess_queues::queue_next
check "a rig can turn it off"        [list $::starts [left]] {2 0}

puts ""
if { $FAIL } { puts "FAILED"; exit 1 } else { puts "all checks passed" }
