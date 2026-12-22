#
# test_trialbank.tcl
#
#  lib/trialbank-1.0.tm: banks of trials built offline from a loader (run
#  unchanged under dlsh's ess_test) or a definition's own `make`.
#
#  What matters most is that a bank can be made again from its definition:
#  the same bytes however many processes did the work, and a warning when a
#  generator does not allow that. The first versions got this wrong twice
#  (before 0.62.15 a process's threads shared dlsh's generator; planko starts
#  threads of its own), and only the redo-one-run check showed it.
#
#  Uses a small fake project in a temporary folder. Needs dlsh, no dserv.
#
#  Run as: dlsh tests/test_trialbank.tcl   (or: ctest -R trialbank)
#

set here [file dirname [file normalize [info script]]]
tcl::tm::path add [file join $here .. lib]
package require trialbank
package require json

set trialbank::log_cmd {set ::last_log}
set fails 0
proc check { what ok } {
    puts "  [expr {$ok ? {ok:  } : {FAIL:}}] $what"
    if { !$ok } { incr ::fails }
}
proc fails_with { what pattern script } {
    set code [catch { uplevel 1 $script } err]
    set ok [expr {$code && [string match $pattern $err]}]
    check $what $ok
    if { !$ok } { puts "        got ($code): $err" }
}

set tmp [file tempdir]
proc put { rel text } {
    set path [file join $::tmp $rel]
    file mkdir [file dirname $path]
    set f [open $path w]; fconfigure $f -encoding utf-8; puts $f $text; close $f
    return $path
}

# --- a fake project ----------------------------------------------------
put lib/fakegen-1.0.tm {
    package provide fakegen 1.0
    namespace eval fakegen { variable calls 0 }
    proc fakegen::xs { n } { return [dl_urand $n] }
}
put toy/toy.tcl {}
put toy/dots/dots_loaders.tcl {
    namespace eval toy::dots {
        proc loaders_init { s } {
            $s add_loader setup { nr speed opts } {
                if { [dg_exists stimdg] } { dg_delete stimdg }
                set g [dg_create stimdg]
                dl_set $g:stimtype [dl_fromto 0 $nr]
                dl_set $g:id [dl_repeat [dl_ilist 7] $nr]
                dl_set $g:speed [dl_repeat [dl_flist $speed] $nr]
                dl_set $g:x [dl_urand $nr]
                dl_set $g:z [dl_zrand $nr]
                dl_set $g:r [dl_flist {*}[lmap i [dl_tcllist [dl_fromto 0 $nr]] {expr {rand()}}]]
                dl_set $g:halfx [dl_repeat [dl_flist $screen_halfx] $nr]
                dl_set $g:remaining [dl_ones $nr]
                return $g
            }
            $s add_loader stuck { nr speed opts } { error "no board at speed $speed" }
        }
    }
}
put toy/dots/dots_variants.tcl {
    namespace eval toy::dots {
        variable variants {
            basic { loader_proc setup loader_options { nr {4 8} speed {1 2} opts {{plain {a 1}}} } }
        }
    }
}
proc bankdef { extra } {
    return [put toy/banks/t.bank.tcl "bank name t.dgz\nbank target toy/dots\nbank seed 5\n$extra"]
}
proc build_to { sub args } {
    file mkdir [file join $::tmp $sub]
    return [trialbank::make_file [file join $::tmp $sub] {*}$args]
}

# --- a bank from a loader ----------------------------------------------
puts "a loader, offline"
set std "bank variant toy dots basic\nbank condition speed {1 2.5}\nbank repeat 3\nbank screen 20 11\nbank column x float\nbank unique x z"
trialbank::load [bankdef $std]
set r [build_to a -jobs 4]
set g [dg_read [dict get $r path]]
check "4 rows x 3 runs x 2 speeds" [expr {[dict get $r rows] == 24}]
check "the file reads as a stimdg" [expr {$g eq "stimdg"}]
check "speeds in order, 12 each" [expr {[dl_tcllist $g:speed] eq [concat [lrepeat 12 1.0] [lrepeat 12 2.5]]}]
check "stimtype renumbered 0-23" [expr {[dl_tcllist $g:stimtype] eq [dl_tcllist [dl_fromto 0 24]]}]
check "an id that is not a row number is left alone" [expr {[lsort -unique [dl_tcllist $g:id]] eq "7"}]
check "the loader saw the bank's screen" [expr {[lindex [dl_tcllist $g:halfx] 0] == 20.0}]
check "says it can be repeated" [dict get $r repeatable]
set first12 [lrange [dl_tcllist $g:x] 0 11]
dg_delete $g

# --- the same bank, made again -----------------------------------------
puts "made again"
set sum [trialbank::sha256 [dict get $r path]]
foreach j {1 3} {
    check "same bytes with $j process(es)" \
        [expr {[trialbank::sha256 [dict get [build_to b$j -jobs $j] path]] eq $sum}]
}
trialbank::load [bankdef "$std\nbank param nr 4"]
trialbank::load [bankdef [string map {{{1 2.5}} {{1 2.5 9}}} $std]]
set g [dict get [trialbank::build -jobs 4] dg]
check "another condition value leaves the others' trials alone" [expr {[lrange [dl_tcllist $g:x] 0 11] eq $first12}]
trialbank::load [bankdef [string map {{repeat 3} {repeat 4}} $std]]
set g [dict get [trialbank::build -jobs 4] dg]
check "so does another repeat" [expr {[lrange [dl_tcllist $g:x] 0 11] eq $first12}]
trialbank::load [bankdef "$std\nbank param opts {b 2}"]
trialbank::load [put toy/banks/u.bank.tcl "bank name t.dgz\nbank seed 6\n$std"]
set g [dict get [trialbank::build -jobs 4] dg]
check "another seed gives other trials" [expr {[lrange [dl_tcllist $g:x] 0 11] ne $first12}]
foreach { what body } {
    "a clock"            {dl_set $g:x [dl_repeat [dl_flist [expr {[clock microseconds] % 1000003}]] 2]}
    "state left behind"  {dl_set $g:x [dl_repeat [dl_ilist [incr ::fakegen::calls]] 2]}
} {
    trialbank::load [bankdef "bank repeat 3\nbank require fakegen\nbank make {p} {set g \[dg_create\]; $body; return \$g}"]
    check "a generator using $what is caught" [expr {![dict get [trialbank::build -jobs 1] repeatable]}]
}

# --- make --------------------------------------------------------------
puts "a definition's own make"
set mk {bank make {p} { set g [dg_create]; set x [fakegen::xs [dict get $p n]]; dl_set $g:x $x; return $g }}
trialbank::load [bankdef "bank require fakegen\nbank param n 3\nbank condition side {0 1}\nbank condition tag {a b}\n$mk"]
set r [trialbank::build -jobs 2]
set g [dict get $r dg]
check "conditions it does not return become columns" \
    [expr {[dl_tcllist $g:side] eq "0 0 0 0 0 0 1 1 1 1 1 1" && [dl_datatype $g:tag] eq "string"}]
check "its dg is named after the bank, not stimdg" [expr {$g eq "t"}]
check "preview is the first run of each condition" [expr {
    [dl_tcllist $g:x] eq [dl_tcllist [trialbank::preview -jobs 2]:x]}]

# --- failures ----------------------------------------------------------
puts "failures are reported, and write nothing"
trialbank::load [bankdef "bank loader toy dots stuck\nbank param nr 2\nbank param opts {}\nbank condition speed {1 2}"]
fails_with "a failing run names its condition" "2 of 2 runs failed; run 0 (speed=1): no board at speed 1" { build_to f }
check "no file was written" [expr {![llength [glob -nocomplain -directory [file join $tmp f] * .t*]]}]
trialbank::load [bankdef "bank variant toy dots basic\nbank param sped 3"]
fails_with "a misspelled argument" "*no argument sped (it takes: nr speed opts)*" { trialbank::preview }
trialbank::load [bankdef "bank make {p} {set g \[dg_create\]; dl_set \$g:a \[dl_ilist 1 2\]; dl_set \$g:b \[dl_ilist 1\]; return \$g}"]
fails_with "columns of different lengths" "*column b has 1 rows, a has 2*" { trialbank::preview }
trialbank::load [bankdef "bank make {p} { exit 3 }"]
fails_with "a worker that dies" "*did not finish*worker 0*" { trialbank::preview }
fails_with "two generators" "*already has variant*" { trialbank::load [bankdef "$std\n$mk"] }
fails_with "an unknown directive" "*bank sead: unknown*" { trialbank::load [bankdef "bank sead 3"] }
fails_with "a name with a path in it" "*bank name ../x.dgz*" { trialbank::load [bankdef "bank name ../x.dgz"] }
fails_with "a check that fails" "*failed its check*no column nope*" {
    trialbank::load [bankdef "$std\nbank column nope float"]; build_to f }

# --- check, on a file made elsewhere -----------------------------------
puts "a file made elsewhere"
trialbank::load [bankdef "bank condition side {0 1}\nbank condition gain {0.1 0.3}\nbank column x list/float\nbank unique x"]
proc outside { side gain x } {
    if { [dg_exists out] } { dg_delete out }
    dg_create out
    dl_set out:side [dl_ilist {*}$side]; dl_set out:gain [dl_flist {*}$gain]
    dl_set out:x [dl_llist {*}[lmap v $x {dl_flist {*}$v}]]
    set path [file join $::tmp t.dgz]
    file delete $path
    dg_write out $path
    return $path
}
proc errors { path } { return [join [dict get [trialbank::check_file $path] errors] "; "] }
set good [outside {0 0 1 1} {.1 .3 .1 .3} {{1 2} 3 4 5}]
check "a good one passes (0.3 matches its float32)" [expr {[errors $good] eq ""}]
check "a missing condition" [string match "*no rows with side=1 gain=0.3*" [errors [outside {0 0 1} {.1 .3 .1} {1 2 3}]]]
check "a value outside the conditions" [string match "*side has the value 2*" [errors [outside {0 0 1 1 2} {.1 .3 .1 .3 .1} {1 2 3 4 5}]]]
check "repeated rows, named" [string match "*1 rows repeat*3=0*" [errors [outside {0 0 1 1} {.1 .3 .1 .3} {{1 2} 3 4 {1 2}}]]]
check "a column of another type" [string match "*column x is float, not list/float*" [errors [
    outside {0 0 1 1} {.1 .3 .1 .3} {1 2 3 4}; dl_set out:x [dl_flist 1 2 3 4]
    file delete $good; dg_write out $good; set good]]]
fails_with "there is nothing to build" "*only describes a file made elsewhere*" { trialbank::build }
set good [outside {0 0 1 1} {.1 .3 .1 .3} {{1 2} 3 4 5}]
set cmd [trialbank::publish_command $good -m "first try"]
check "publish command" [expr {[lrange $cmd 0 6] eq [list dservctl resources push $good toy/dots --name t.dgz]
    && [lrange $cmd end-1 end] eq {-m {first try}}}]
check "its record says where it came from" [expr {[dict get [json::json2dict [lindex $cmd 8]] source] eq "external"}]

# --- publishing a built bank -------------------------------------------
puts "the record"
trialbank::load [bankdef "$std\nbank param opts {say \"hi\" {b\\c} caf\u00e9}"]
set r [build_to p -jobs 4]
set meta [json::json2dict [lindex [trialbank::publish_command [dict get $r path]] 8]]
check "seed, source, screen and rows" [expr {[dict get $meta seed] == 5 && [dict get $meta rows] == 24 &&
    [dict get $meta source] eq "variant toy dots basic" && [dict get $meta screen] eq "20 11"}]
check "awkward characters survive" [expr {[dict get $meta params opts] eq "say \"hi\" {b\\c} caf\u00e9"}]
check "the loader and variants files are hashed" [expr {
    [lsort [dict keys [dict get $meta inputs]]] eq {dots_loaders.tcl dots_variants.tcl toy.tcl}}]
file copy -force $good [dict get $r path]
trialbank::load [bankdef ""]
fails_with "a record for a different file is refused" "*describes a different file*" {
    trialbank::publish_command [dict get $r path] }

file delete -force $tmp
puts [expr {$fails ? "$fails checks FAILED" : "all checks passed"}]
exit [expr {$fails > 0}]
