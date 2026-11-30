# test_dpoint_script_timestamp.tcl -- inside a datapoint script,
# `dservTimestamp $dpoint` is the stamp of the delivery being handled, not
# the newest one in the table.
#
# Run by ctest as: dserv -c tests/test_dpoint_script_timestamp.tcl
#
# The two sets below happen while this config script holds the interp, so
# both deliveries queue and run only after it returns -- by which time the
# table already holds the second stamp. Before the fix the first delivery's
# script read that second stamp alongside the first value (2026-11-30: an
# on-time comparator fall read its following rise's time, 4.3 ms later).

puts "Start dpoint script timestamp test."

set failures {}
proc assert {ok what} {
    if {$ok} { puts "  ok: $what" } else {
        puts "  FAIL: $what"
        lappend ::failures $what
    }
}

set seen {}
proc on_ts { dpoint data } {
    lappend ::seen [list $data [dservTimestamp $dpoint]]
    if { $data ne "b" } return
    lassign [lindex $::seen 0] v1 s1
    lassign [lindex $::seen 1] v2 s2
    assert [expr {[llength $::seen] == 2}]  "both deliveries ran"
    assert [expr {$v1 eq "a" && $s1 == $::t1}] "first delivery: its own stamp ($s1 vs $::t1, newest $::t2)"
    assert [expr {$v2 eq "b" && $s2 == $::t2}] "second delivery: its own stamp"
    # any other name still reads the table
    assert [expr {[dservTimestamp test/other] == $::t3}] "other datapoint reads the table"
    if { [llength $::failures] } {
        puts "DPOINT SCRIPT TIMESTAMP TEST: FAIL ($::failures)"
    } else {
        puts "DPOINT SCRIPT TIMESTAMP TEST: ALL PASS"
    }
    exit
}

dservAddExactMatch test/ts
dpointSetScript test/ts on_ts

dservSet test/other x
set t3 [dservTimestamp test/other]
dservSet test/ts a
set t1 [dservTimestamp test/ts]
after 3
dservSet test/ts b
set t2 [dservTimestamp test/ts]
assert [expr {$t2 > $t1}] "the two sets have distinct stamps"

puts "End dpoint script timestamp test setup."
