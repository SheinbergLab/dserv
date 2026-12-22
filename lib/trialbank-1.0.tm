# -*- mode: tcl -*-
#
# trialbank - build, check and publish banks of trials made offline
#
# A bank is a dg file of ready-made trials (or worlds, or configurations)
# that a protocol's loader reads with `dg_read [ess::resource NAME]`
# instead of computing them when it loads. This module makes one from a
# DEFINITION: a short Tcl file saying what to run, over which conditions,
# from which seed, and what the result must look like.
#
# An ESS loader is already a trial generator, so the usual definition just
# names one and the loader runs unchanged, offline (dlsh's ess_test):
#
#     bank name      bounce_standard.dgz
#     bank target    planko/bounce            ;# SYSTEM or SYSTEM/PROTOCOL
#     bank seed      1729
#     bank variant   planko bounce standard   ;# its loader and default args
#     bank param     nr 10                    ;# override an argument
#     bank condition nplanks {4 8}            ;# cross these values
#     bank repeat    5                        ;# runs of each condition
#
# `bank make {p} {...}` replaces the loader when none does the job: it gets
# a dict of the params and conditions and returns a dg. A definition with
# neither is a contract for a file made elsewhere (Python, MATLAB, R):
# `check` and `publish` work the same on it.
#
# REPEATABLE: the unit of work is a RUN, one call of the loader or make.
# Each has its own seed, derived from the bank's seed, its condition and its
# number, so the result does not depend on how many processes did the work,
# and adding a condition or repeats leaves the existing runs as they were.
# A build redoes one run by itself and compares, and says so if it differs.
#
# NOT here: any UI. `scripts/trialbank` is the command line; the dlsh page
# or a GUI button can call load / preview / build / check the same way.
#
# Needs dlsh. Documentation: docs/trialbanks.md
#

package provide trialbank 1.0
package require dlsh

namespace eval trialbank {
    variable def {}            ;# the loaded definition (dict)
    variable log_cmd {puts}    ;# where messages go: {cmd ...} message
    variable self [info script]
}

# ======================================================================
# Definition
# ======================================================================

proc trialbank::log { msg } {
    variable log_cmd
    {*}$log_cmd $msg
}

# Load a definition file. -systems overrides the project root (the folder
# holding <system>/ and lib/); by default it is found above the file.
proc trialbank::load { file args } {
    set file [file normalize $file]
    set f [open $file r]
    fconfigure $f -encoding utf-8
    set text [read $f]
    close $f
    set root ""
    foreach { k v } $args {
        switch -- $k {
            -systems { set root [file normalize $v] }
            default { error "trialbank::load: unknown option $k (-systems)" }
        }
    }
    if { $root eq "" } { set root [_find_root $file] }
    return [_define $text $file $root]
}

# The nearest folder above FILE with a lib/ of Tcl modules is its project.
proc trialbank::_find_root { file } {
    set d [file dirname $file]
    while { 1 } {
        if { [llength [glob -nocomplain -directory [file join $d lib] *.tm]] } { return $d }
        set up [file dirname $d]
        if { $up eq $d } break
        set d $up
    }
    return [file normalize [file join $::env(HOME) systems ess]]
}

# Evaluate definition TEXT. It runs in trialbank::def, so helper procs it
# defines are its own and go away with the next definition.
proc trialbank::_define { text file root } {
    variable def
    set def [dict create file $file root $root text $text \
        name "" target "" doc "" seed "" repeat 1 rows "" screen {16.0 9.0} \
        source "" params {} conditions {} columns {} unique {} \
        requires {} setup "" has_show 0]
    if { [namespace exists ::trialbank::def] } { namespace delete ::trialbank::def }
    namespace eval ::trialbank::def {}
    interp alias {} ::trialbank::def::bank {} ::trialbank::_bank
    if { [catch { namespace eval ::trialbank::def $text } err opts] } {
        set def {}
        return -options $opts "[file tail $file]: $err"
    }
    if { [dict get $def name] eq "" } { error "[file tail $file]: no `bank name`" }
    foreach c [dict keys [dict get $def conditions]] {
        if { [dict exists $def params $c] } {
            error "[file tail $file]: $c is both a param and a condition"
        }
    }
    return [dict get $def name]
}

proc trialbank::_bank { what args } {
    variable def
    set n [llength $args]
    set want { name 1 target 1 doc 1 seed 1 repeat 1 rows 1 param 2 condition 2
        screen 2 loader 3 variant 3 make 2 show 2 setup 1 column 2 unique - require - }
    if { ![dict exists $want $what] } {
        error "bank $what: unknown (use [join [dict keys $want] {, }])"
    }
    set w [dict get $want $what]
    if { $w ne "-" && $n != $w } { error "bank $what takes $w argument[expr {$w == 1 ? {} : {s}}], got $n" }
    lassign $args a b c
    switch -- $what {
        name {
            if { ![regexp {^[A-Za-z0-9][A-Za-z0-9._-]*\.dgz?$} $a] } {
                error "bank name $a: letters, digits, . _ - and ending in .dgz (or .dg)"
            }
            dict set def name $a
        }
        target {
            if { ![regexp {^[A-Za-z0-9_-]+(/[A-Za-z0-9_-]+)?$} $a] } {
                error "bank target $a: SYSTEM or SYSTEM/PROTOCOL"
            }
            dict set def target $a
        }
        seed - repeat - rows {
            if { ![string is integer -strict $a] || $a < 1 } { error "bank $what $a: a whole number, 1 or more" }
            dict set def $what $a
        }
        doc - setup { dict set def $what $a }
        param { dict set def params $a $b }
        condition {
            if { ![llength $b] } { error "bank condition $a: no values" }
            if { [llength [lsort -unique $b]] != [llength $b] } { error "bank condition $a: repeated value" }
            dict set def conditions $a $b
        }
        screen {
            if { ![string is double -strict $a] || ![string is double -strict $b] } {
                error "bank screen: half-width and half-height in degrees"
            }
            dict set def screen [list $a $b]
        }
        loader - variant {
            _one_source $what
            dict set def source [list $what $a $b $c]
        }
        make {
            _one_source $what
            proc ::trialbank::def::_make $a $b
            dict set def source make
        }
        show {
            proc ::trialbank::def::_show $a $b
            dict set def has_show 1
        }
        column { dict set def columns $a $b }
        unique { dict set def unique $args }
        require { dict lappend def requires $args }
    }
    return
}

proc trialbank::_one_source { what } {
    variable def
    if { [dict get $def source] ne "" } {
        error "bank $what: the definition already has [lindex [dict get $def source] 0]"
    }
}

proc trialbank::_need_def {} {
    variable def
    if { ![dict size $def] } { error "no definition loaded (trialbank::load FILE)" }
}

# ======================================================================
# Runs
# ======================================================================

# Every combination of the conditions, as dicts; first varies slowest.
proc trialbank::cells {} {
    variable def
    _need_def
    set cells {{}}
    dict for { name values } [dict get $def conditions] {
        set next {}
        foreach cell $cells { foreach v $values { lappend next [dict merge $cell [dict create $name $v]] } }
        set cells $next
    }
    return $cells
}

# The seed of run K of a condition. Depends on the condition's VALUES, not
# its position, so adding conditions leaves the others' runs unchanged.
proc trialbank::_seed { cell k } {
    variable def
    set key "[dict get $def seed]"
    foreach name [lsort [dict keys $cell]] { append key "|$name=[dict get $cell $name]" }
    set s [expr {[zlib crc32 [encoding convertto utf-8 "$key|$k"]] & 0x7fffffff}]
    return [expr {$s ? $s : 1}]
}

proc trialbank::_jobs { repeat } {
    set jobs {}
    foreach cell [cells] {
        for { set k 0 } { $k < $repeat } { incr k } {
            lappend jobs [list [llength $jobs] $cell $k [_seed $cell $k]]
        }
    }
    return $jobs
}

# Load what the runs need: the project's modules, the packages named by
# `bank require`, and the loader. Once per interpreter.
proc trialbank::_prepare {} {
    variable def
    set root [dict get $def root]
    set lib [file join $root lib]
    if { [file isdirectory $lib] && $lib ni [tcl::tm::path list] } { tcl::tm::path add $lib }
    foreach r [dict get $def requires] { uplevel #0 [list package require {*}$r] }
    set src [dict get $def source]
    if { [lindex $src 0] in {loader variant} } {
        lassign $src kind system protocol which
        package require ess_test
        lassign [dict get $def screen] hx hy
        ess_test::config -systems_root $root -screen_halfx $hx -screen_halfy $hy
        ess_test::load_loaders $system $protocol
    }
    if { [dict get $def setup] ne "" } { uplevel #0 [dict get $def setup] }
}

# The loader's name and its arguments for one condition, in order.
proc trialbank::_loader_call { cell } {
    variable def
    lassign [dict get $def source] kind system protocol which
    set given [dict merge [dict get $def params] $cell]
    if { $kind eq "variant" } {
        lassign [ess_test::variant_args $system $protocol $which] loader vals
        set args {}
        foreach p [ess_test::loader_params $loader] v $vals { dict set args $p $v }
    } else {
        set loader $which
        set args {}
    }
    set names [list {*}[ess_test::loader_params $loader]]
    foreach k [dict keys $given] {
        if { $k ni $names } { error "loader $loader has no argument $k (it takes: $names)" }
    }
    set args [dict merge $args $given]
    set vals {}
    foreach p $names {
        if { ![dict exists $args $p] } { error "loader $loader needs a value for $p (bank param $p ...)" }
        lappend vals [dict get $args $p]
    }
    return [list $loader $vals]
}

# One run. Returns the name of a dg whose columns all have the same length.
proc trialbank::_run { cell seed } {
    variable def
    if { [dg_exists stimdg] } { dg_delete stimdg }
    expr { srand($seed) }
    dl_srand $seed
    if { [dict get $def source] eq "make" } {
        set g [::trialbank::def::_make [dict merge [dict get $def params] $cell]]
    } else {
        lassign [_loader_call $cell] loader vals
        set g [ess_test::run_loader $loader $vals]
        if { [dg_exists stimdg] } { set g stimdg }
        set why [ess_test::degraded_reason]
        if { $why ne "" } { error "loader $loader made no trials: $why" }
    }
    if { $g eq "" || ![dg_exists $g] } { error "returned \"$g\", not a dg" }
    set n [_rows $g]
    if { $n == 0 } { error "made no rows" }
    # a condition the result does not already carry becomes a column
    foreach name [dict keys $cell] {
        if { [dl_exists $g:$name] } continue
        # through a variable: before dlsh 0.62.15, `dl_set $g:c [proc]`
        # loses a list the proc made and returned
        set col [_constant [dict get $cell $name] $n $name]
        dl_set $g:$name $col
    }
    return $g
}

proc trialbank::_rows { g } {
    set n ""
    foreach c [dg_tclListnames $g] {
        set len [dl_length $g:$c]
        if { $n eq "" } { set n $len; set first $c }
        if { $len != $n } { error "column $c has $len rows, $first has $n" }
    }
    return [expr {$n eq "" ? 0 : $n}]
}

# N copies of V, typed by ALL the values of its condition: {1 2.5} is float
# in every run, or the runs could not be joined.
proc trialbank::_constant { v n name } {
    variable def
    set all [dict get $def conditions $name]
    set int 1; set num 1
    foreach x $all {
        if { ![string is integer -strict $x] } { set int 0 }
        if { ![string is double -strict $x] } { set num 0 }
    }
    if { $int } { return [dl_repeat [dl_ilist $v] $n] }
    if { $num } { return [dl_repeat [dl_flist $v] $n] }
    return [dl_repeat [dl_slist $v] $n]
}

# --- processes --------------------------------------------------------
#
# Runs are spread over separate dlsh PROCESSES, not threads: before 0.62.15
# dlsh's random generator (dl_srand, dl_urand, ...) was one per process, so
# threads seeding it at the same time overwrote each other and nothing
# repeated.

proc trialbank::_cpus {} {
    foreach cmd { {sysctl -n hw.physicalcpu} nproc } {
        if { ![catch { exec {*}$cmd } n] && [string is integer -strict $n] && $n > 0 } { return $n }
    }
    return 4
}

proc trialbank::_dlsh {} {
    set me [info nameofexecutable]
    if { [string match dlsh* [file tail $me]] } { return $me }
    set found [auto_execok dlsh]
    if { $found eq "" } { error "no dlsh on the PATH (needed to run the trial generator)" }
    return [lindex $found 0]
}

# A worker process: take jobs from the shared folder until none are left.
# Creating claim.<i> exclusively is what gives job i to one worker.
proc trialbank::_worker { dir } {
    # The runs are already parallel. A generator that also starts threads
    # (planko does, when it can load Thread) would not repeat, for the
    # reason above; make Thread fail to load so it runs serially.
    package ifneeded Thread 99.0 { error "no threads inside a trialbank run" }
    set f [open [file join $dir work] r]
    fconfigure $f -encoding utf-8
    set a [read $f]
    close $f
    set ready 0
    foreach job [dict get $a jobs] {
        lassign $job i cell k seed
        if { [catch { close [open [file join $dir claim.$i] {WRONLY CREAT EXCL}] }] } continue
        if { [catch {
            if { !$ready } {
                _define [dict get $a text] [dict get $a file] [dict get $a root]
                _prepare
                set ready 1
            }
            set g [_run $cell $seed]
            dg_write $g [file join $dir run$i.dg]
            dg_delete $g
            close [open [file join $dir done.$i] w]
        } err] } {
            _write [file join $dir error.$i] $err
        }
    }
}

# Do JOBS in N processes; returns their dgs (PREFIX<index>) in order.
proc trialbank::_run_jobs { jobs n verbose {prefix _tb_run} } {
    variable def
    variable self
    set dlsh [_dlsh]
    set dir [file tempdir]
    try {
        _write [file join $dir work] [dict create text [dict get $def text] \
            file [dict get $def file] root [dict get $def root] jobs $jobs]
        _write [file join $dir worker.tcl] \
            "close stdout; open \[file join [list $dir] log.\[lindex \$argv 0\]\] w
             source [list [file normalize $self]]
             trialbank::_worker [list $dir]"
        set pipes {}
        for { set w 0 } { $w < min($n, [llength $jobs]) } { incr w } {
            lappend pipes [open |[list $dlsh [file join $dir worker.tcl] $w 2>@1] r]
        }
        set died ""
        set w 0
        foreach p $pipes {
            set err [string trim [read $p]]     ;# ends when the worker exits
            if { [catch { close $p } why] } { set died "worker $w: $why $err" }
            if { $verbose && [file exists [file join $dir log.$w]] } {
                set f [open [file join $dir log.$w] r]
                log [string trim [read $f]]
                close $f
            }
            incr w
        }
        set failed {}
        foreach job $jobs {
            set i [lindex $job 0]
            if { [file exists [file join $dir error.$i]] } { lappend failed $job }
        }
        if { [llength $failed] } {
            lassign [lindex $failed 0] i cell
            set f [open [file join $dir error.$i] r]; fconfigure $f -encoding utf-8
            set err [string trim [read $f]]; close $f
            error "[llength $failed] of [llength $jobs] runs failed; run $i ([_cell_text $cell]): $err"
        }
        set gs {}
        foreach job $jobs {
            set i [lindex $job 0]
            if { ![file exists [file join $dir done.$i]] } {
                error "run $i ([_cell_text [lindex $job 1]]) did not finish. $died"
            }
            set g [dg_read [file join $dir run$i.dg]]
            if { [dg_exists $prefix$i] } { dg_delete $prefix$i }
            dg_rename $g $prefix$i
            lappend gs $prefix$i
        }
        return $gs
    } finally {
        file delete -force $dir
    }
}

proc trialbank::_cell_text { cell } {
    if { ![dict size $cell] } { return "no conditions" }
    set out {}
    dict for { k v } $cell { lappend out "$k=$v" }
    return [join $out " "]
}

# The dg's own name, kept in the file: what `dg_read` calls it. A loader's
# result IS a stimdg. Anything else is named after the bank, so that reading
# it inside a loader cannot replace the stimdg being built there.
proc trialbank::_dg_name {} {
    variable def
    if { [lindex [dict get $def source] 0] in {loader variant} } { return stimdg }
    return [regsub -all {[^A-Za-z0-9_]} [file rootname [dict get $def name]] _]
}

# Join the runs' dgs into one, called NAME, and delete them.
proc trialbank::_join { gs name } {
    set cols [lsort [dg_tclListnames [lindex $gs 0]]]
    # id / stimtype are usually row numbers, which restart in every run
    set index {}
    foreach c { id stimtype } {
        if { $c ni $cols } continue
        set is 1
        foreach g $gs {
            set want {}
            for { set i 0 } { $i < [dl_length $g:$c] } { incr i } { lappend want $i }
            if { [dl_tcllist $g:$c] ne $want } { set is 0; break }
        }
        if { $is } { lappend index $c }
    }
    if { [dg_exists $name] } { dg_delete $name }
    set i 0
    foreach g $gs {
        set have [lsort [dg_tclListnames $g]]
        if { $have ne $cols } { error "run $i has columns $have; run 0 has $cols" }
        foreach c $cols {
            if { [dl_datatype $g:$c] ne [dl_datatype [lindex $gs 0]:$c] } {
                error "column $c is [dl_datatype $g:$c] in run $i and\
                    [dl_datatype [lindex $gs 0]:$c] in run 0"
            }
        }
        incr i
    }
    dg_rename [lindex $gs 0] $name
    foreach g [lrange $gs 1 end] { dg_append $name $g; dg_delete $g }
    foreach c $index { dl_set $name:$c [dl_fromto 0 [dl_length $name:$c]] }
    return $name
}

proc trialbank::_same { g h } {
    set cols [lsort [dg_tclListnames $g]]
    if { $cols ne [lsort [dg_tclListnames $h]] } { return 0 }
    foreach c $cols { if { [dl_tcllist $g:$c] ne [dl_tcllist $h:$c] } { return 0 } }
    return 1
}

# ======================================================================
# Preview, build
# ======================================================================

proc trialbank::_need_source {} {
    variable def
    _need_def
    if { [dict get $def source] eq "" } {
        error "[dict get $def name] has no loader, variant or make: it only describes a\
            file made elsewhere, so there is nothing to run (use check and publish)"
    }
    if { [dict get $def seed] eq "" } { error "[dict get $def name]: no `bank seed`" }
}

proc trialbank::_options { proc given allowed } {
    foreach { k v } $given {
        if { ![dict exists $allowed $k] } { error "$proc: unknown option $k ([join [dict keys $allowed] {, }])" }
        dict set allowed $k $v
    }
    return $allowed
}

# The first run of every condition: exactly the rows a build starts each
# condition with. Returns the dg's name.
proc trialbank::preview { args } {
    _need_source
    set o [_options preview $args [dict create -jobs [_cpus] -verbose 0]]
    set gs [_run_jobs [_jobs 1] [dict get $o -jobs] [dict get $o -verbose]]
    return [_join $gs [_dg_name]]
}

# Draw row I of dg G with the definition's `bank show`.
proc trialbank::show { g i } {
    variable def
    _need_def
    if { ![dict get $def has_show] } { error "[dict get $def name] has no `bank show {g i} {...}`" }
    _prepare
    ::trialbank::def::_show $g $i
}

# The whole bank. Returns a dict: dg (its name), rows, seconds,
# repeatable (1, or 0 when redoing one run by itself gave other values).
proc trialbank::build { args } {
    variable def
    _need_source
    set o [_options build $args [dict create -jobs [_cpus] -verbose 0]]
    set jobs [_jobs [dict get $def repeat]]
    log "[dict get $def name]: [llength $jobs] runs ([llength [cells]] conditions x\
        [dict get $def repeat]) in [expr {min([dict get $o -jobs], [llength $jobs])}] processes"
    set t0 [clock milliseconds]
    set gs [_run_jobs $jobs [dict get $o -jobs] [dict get $o -verbose]]

    # Redo the last run alone, in a fresh interpreter. It had other runs
    # before it, so this also catches a generator that carries state over.
    set again [_run_jobs [list [lindex $jobs end]] 1 [dict get $o -verbose] _tb_again]
    set repeatable [_same [lindex $gs end] $again]
    dg_delete $again
    set g [_join $gs [_dg_name]]
    set secs [expr {([clock milliseconds] - $t0) / 1000.0}]
    return [dict create dg $g rows [_rows $g] seconds $secs repeatable $repeatable]
}

# ======================================================================
# Check
# ======================================================================

# Compare dg G with the definition. Returns a dict: errors <list> (do not
# publish) and notes <list>. Knows nothing of how G was made.
proc trialbank::check { g } {
    variable def
    _need_def
    set errors {}
    set notes {}
    if { [catch { _rows $g } n] } { return [dict create errors [list $n] notes {}] }
    if { $n == 0 } { return [dict create errors {{no rows}} notes {}] }
    set cols [dg_tclListnames $g]
    if { [dict get $def rows] ne "" && $n != [dict get $def rows] } {
        lappend errors "$n rows, the definition says [dict get $def rows]"
    }

    dict for { c type } [dict get $def columns] {
        if { $c ni $cols } { lappend errors "no column $c ($type)"; continue }
        set is [_type $g:$c]
        if { ![string match $type $is] } { lappend errors "column $c is $is, not $type" }
    }
    foreach c $cols {
        if { [regexp {int64|double} [_type $g:$c]] } {
            lappend notes "column $c is 64-bit ([_type $g:$c]): needs dlsh 0.17 or later on every rig"
        }
    }

    # every condition present, in rows that say so
    set conds [dict get $def conditions]
    set usable {}
    dict for { c values } $conds {
        if { $c ni $cols } { lappend errors "no column for condition $c"; continue }
        if { [string match list* [_type $g:$c]] } {
            lappend notes "condition $c is a list column: its values were not checked"
            continue
        }
        lappend usable $c
        set col($c) [dl_tcllist $g:$c]
        foreach v [lsort -unique $col($c)] {
            if { [_match $v $values] eq "" } { lappend errors "condition $c has the value $v, not one of: $values" }
        }
    }
    if { [llength $usable] } {
        array set count {}
        for { set i 0 } { $i < $n } { incr i } {
            set key {}
            foreach c $usable { lappend key $c [_match [lindex $col($c) $i] [dict get $conds $c]] }
            incr count($key)
        }
        set sizes {}
        foreach cell [cells] {
            set key {}
            foreach c $usable { lappend key $c [dict get $cell $c] }
            if { ![info exists count($key)] } {
                lappend errors "no rows with [_cell_text $key]"
            } else { lappend sizes $count($key) }
        }
        set sizes [lsort -integer $sizes]
        if { [llength $sizes] && [lindex $sizes 0] != [lindex $sizes end] } {
            lappend notes "uneven: [lindex $sizes 0] to [lindex $sizes end] rows per condition"
        } elseif { [llength $sizes] } {
            lappend notes "[lindex $sizes 0] rows in each of [llength $sizes] conditions"
        }
    }

    set uniq [dict get $def unique]
    foreach c $uniq { if { $c ni $cols } { lappend errors "no column $c (bank unique)"; set uniq {} } }
    if { [llength $uniq] } {
        foreach c $uniq { set vals($c) [dl_tcllist $g:$c] }
        array set seen {}
        set dups {}
        for { set i 0 } { $i < $n } { incr i } {
            set key {}
            foreach c $uniq { lappend key [lindex $vals($c) $i] }
            if { [info exists seen($key)] } { lappend dups "$i=$seen($key)" } else { set seen($key) $i }
        }
        if { [llength $dups] } {
            lappend errors "[llength $dups] rows repeat another ([join $uniq {, }]):\
                rows [join [lrange $dups 0 4] {, }][expr {[llength $dups] > 5 ? { ...} : {}}]"
        }
    }
    return [dict create errors $errors notes $notes]
}

# "long", "float", ... or "list/float" for a list column (from its first row)
proc trialbank::_type { dl } {
    set t [dl_datatype $dl]
    if { $t eq "list" && [dl_length $dl] } { append t /[dl_datatype $dl:0] }
    return $t
}

# The condition value V stands for ("" if none); numbers match across the
# float32 a column stores and the decimal the definition wrote.
proc trialbank::_match { v values } {
    foreach w $values {
        if { $v eq $w } { return $w }
        if { [string is double -strict $v] && [string is double -strict $w] &&
             abs($v - $w) <= 1e-5 * max(1.0, abs($w)) } { return $w }
    }
    return ""
}

# ======================================================================
# Files and provenance
# ======================================================================

proc trialbank::sha256 { file } {
    foreach cmd { {shasum -a 256} sha256sum } {
        if { ![catch { exec {*}$cmd $file } out] && [regexp {^\\?([0-9a-f]{64})} $out -> h] } { return $h }
    }
    package require sha256
    return [string tolower [sha2::sha256 -hex -file $file]]
}

proc trialbank::_json { s } {
    set out ""
    foreach ch [split $s {}] {
        switch -- $ch {
            \" { append out {\"} }
            \\ { append out {\\} }
            \n { append out {\n} }
            \t { append out {\t} }
            \r { append out {\r} }
            default {
                scan $ch %c u
                append out [expr {$u < 32 ? [format {\u%04x} $u] : $ch}]
            }
        }
    }
    return "\"$out\""
}

proc trialbank::_json_obj { d } {
    set out {}
    dict for { k v } $d { lappend out "[_json $k]:[_json $v]" }
    return "{[join $out ,]}"
}

# The scripts a build depends on, by file name: hash. Not every file a
# loader can reach, but its own, its system's, and the named packages.
proc trialbank::_inputs {} {
    variable def
    set files {}
    set src [dict get $def source]
    if { [lindex $src 0] in {loader variant} } {
        lassign $src kind system protocol which
        set d [file join [dict get $def root] $system]
        lappend files [file join $d $system.tcl] [file join $d $protocol ${protocol}_loaders.tcl]
        if { $kind eq "variant" } { lappend files [file join $d $protocol ${protocol}_variants.tcl] }
    }
    foreach r [dict get $def requires] {
        set pkg [lindex $r 0]
        foreach f [glob -nocomplain -directory [file join [dict get $def root] lib] $pkg-*.tm] {
            # several versions may be there: take the one that loads
            if { ![catch { package present $pkg } v] && [file tail $f] ne "$pkg-$v.tm" } continue
            lappend files $f
        }
    }
    set out {}
    foreach f $files { if { [file exists $f] } { dict set out [file tail $f] [sha256 $f] } }
    return $out
}

# The build's record, as JSON: enough to say how the bank was made and to
# make it again. It goes beside the bank and to the registry with it.
proc trialbank::_record { file rows repeatable } {
    variable def
    variable self
    _prepare
    set conds {}
    dict for { k v } [dict get $def conditions] { dict set conds $k [join $v { }] }
    set src [dict get $def source]
    lassign [dict get $def screen] hx hy
    set kv {}
    lappend kv "\"tool\":[_json "trialbank 1.0"]"
    lappend kv "\"definition\":[_json [file tail [dict get $def file]]]"
    lappend kv "\"definition_sha256\":[_json [_text_sha [dict get $def file] [dict get $def text]]]"
    lappend kv "\"source\":[_json [join $src { }]]"
    lappend kv "\"seed\":[dict get $def seed]" "\"repeat\":[dict get $def repeat]"
    lappend kv "\"params\":[_json_obj [dict get $def params]]"
    lappend kv "\"conditions\":[_json_obj $conds]"
    if { $src ne "make" } { lappend kv "\"screen\":\[$hx,$hy\]" }
    lappend kv "\"inputs\":[_json_obj [_inputs]]"
    lappend kv "\"rows\":$rows" "\"repeatable\":[expr {$repeatable ? {true} : {false}}]"
    lappend kv "\"platform\":[_json "$::tcl_platform(os) $::tcl_platform(machine)"]"
    lappend kv "\"built\":[_json [clock format [clock seconds] -format %Y-%m-%dT%H:%M:%SZ -gmt 1]]"
    lappend kv "\"bank_sha256\":[_json [sha256 $file]]"
    return "{[join $kv ",\n "]}"
}

# The definition's hash: of the file, unless it changed since it was loaded.
proc trialbank::_text_sha { file text } {
    if { [file exists $file] } {
        set f [open $file r]; fconfigure $f -encoding utf-8; set now [read $f]; close $f
        if { $now eq $text } { return [sha256 $file] }
    }
    error "[file tail $file] changed while the bank was being built: build again"
}

proc trialbank::_write { path text } {
    set f [open $path w]
    fconfigure $f -encoding utf-8
    puts $f $text
    close $f
}

# Build, check, and write DIR/NAME with its record DIR/NAME.json. Nothing
# is written if the check fails.
proc trialbank::make_file { dir args } {
    variable def
    set r [build {*}$args]
    set g [dict get $r dg]
    set c [check $g]
    if { [llength [dict get $c errors]] } {
        error "[dict get $def name] failed its check:\n  [join [dict get $c errors] "\n  "]"
    }
    set path [file join $dir [dict get $def name]]
    # the final name only once it is complete, record included
    set tmp [file join $dir .[file rootname [dict get $def name]].new[file extension $path]]
    dg_write $g $tmp
    if { [catch { _record $tmp [dict get $r rows] [dict get $r repeatable] } json] } {
        file delete -force $tmp
        error $json
    }
    file rename -force $tmp $path
    _write $path.json $json
    return [dict merge $r $c [dict create path $path]]
}

# Check FILE against the definition, whatever made it.
proc trialbank::check_file { file } {
    if { ![file exists $file] } { error "no file $file" }
    set g [dg_read $file]
    set code [catch { check $g } r]
    set n [expr {[catch { _rows $g } x] ? 0 : $x}]
    dg_delete $g
    if { $code } { error $r }
    return [dict merge $r [dict create rows $n]]
}

# The command that publishes FILE. Refuses a file that fails its check or
# does not match the record beside it.
proc trialbank::publish_command { file args } {
    variable def
    set o [_options publish $args [dict create -m "" -target [dict get $def target]]]
    set target [dict get $o -target]
    if { $target eq "" } { error "[dict get $def name] has no `bank target SYSTEM/PROTOCOL`" }
    set c [check_file $file]
    if { [llength [dict get $c errors]] } {
        error "[file tail $file] fails its check:\n  [join [dict get $c errors] "\n  "]"
    }
    if { [file exists $file.json] } {
        set f [open $file.json r]; fconfigure $f -encoding utf-8; set json [read $f]; close $f
        if { ![regexp {"bank_sha256":"([0-9a-f]+)"} $json -> want] || $want ne [sha256 $file] } {
            error "[file tail $file].json describes a different file: build again,\
                or remove it if this file was made another way"
        }
    } elseif { [dict get $def source] ne "" } {
        error "no [file tail $file].json: build the bank with this definition first"
    } else {
        set json "{\"tool\":[_json "trialbank 1.0"],\"source\":\"external\",\"definition\":[_json \
            [file tail [dict get $def file]]],\"rows\":[dict get $c rows],\"doc\":[_json [dict get $def doc]]}"
    }
    set json [string map {"\n " ""} [string trim $json]]
    if { [string length [encoding convertto utf-8 $json]] > 16384 } {
        error "the build record is over the registry's 16 KB limit: shorten the params"
    }
    set cmd [list dservctl resources push $file $target --name [dict get $def name] --meta $json]
    if { [dict get $o -m] ne "" } { lappend cmd -m [dict get $o -m] }
    return $cmd
}

# ======================================================================
# Preview page
# ======================================================================

# Write an HTML page drawing rows ROWS of dg G with `bank show`, using the
# renderer the web pages use.
proc trialbank::write_html { g rows out } {
    variable def
    variable self
    set f [open [file join [file dirname [file normalize $self]] .. www js GraphicsRenderer.js] r]
    fconfigure $f -encoding utf-8
    set js [read $f]
    close $f
    set items {}
    foreach i $rows {
        clearwin
        show $g $i
        set label "row $i"
        foreach c [dict keys [dict get $def conditions]] {
            if { [dl_exists $g:$c] } { append label "  $c=[lindex [dl_tcllist $g:$c] $i]" }
        }
        lappend items "{label:[string map {< \\u003c} [_json $label]],frame:[dumpwin json]}"
    }
    set html [string map [list @JS@ $js @DATA@ "\[[join $items ,]\]" @TITLE@ [dict get $def name]] {<!doctype html>
<html><head><meta charset="utf-8"><title>@TITLE@</title>
<style>
 body { background:#111; color:#ccc; font:13px Helvetica,Arial,sans-serif; margin:16px; }
 .grid { display:flex; flex-wrap:wrap; gap:14px; }
 figure { margin:0; } figcaption { padding:4px 2px; }
 canvas { width:400px; height:300px; border:1px solid #333; display:block; }
</style></head><body><h3>@TITLE@</h3><div class="grid" id="g"></div>
<script>@JS@</script>
<script>
 @DATA@.forEach(s => {
   const fig = document.createElement('figure'), c = document.createElement('canvas');
   const cap = document.createElement('figcaption');
   cap.textContent = s.label;
   fig.append(c, cap); document.getElementById('g').appendChild(fig);
   new GraphicsRenderer(c, { width: 640, height: 480, backgroundColor: '#1a1a2a' }).renderCommands(s.frame);
 });
</script></body></html>}]
    _write $out $html
}

# ======================================================================
# Command line (scripts/trialbank)
# ======================================================================

proc trialbank::usage {} {
    return "Usage: trialbank COMMAND DEFINITION \[options\]

  preview DEF ?-html OUT.html? ?-rows N?   Run each condition once; summarize, and
                                         draw N rows of each (default 2)
  build   DEF ?-o DIR?                   Build and check; write DIR/NAME and NAME.json
  check   DEF FILE                       Check any dg file against the definition
  publish DEF ?FILE? ?-m COMMENT?          Check, then send to the registry
          ?-target SYSTEM/PROTOCOL? ?-dry-run?  (default FILE: ./NAME)

  -j N          processes for preview and build (default: one per core)
  -systems DIR  project folder with <system>/ and lib/ (default: found above DEF)
  -v            show what loaders print

See docs/trialbanks.md."
}

proc trialbank::main { argv } {
    if { [llength $argv] < 2 || [lindex $argv 0] ni {preview build check publish} } {
        puts stderr [usage]
        return 2
    }
    if { [catch { _main $argv } err] } {
        puts stderr "trialbank: $err"
        return 1
    }
    return $err
}

proc trialbank::_main { argv } {
    variable def
    set rest [lassign $argv cmd file]
    set allowed [dict get {
        preview {-html -rows -j -systems -v}
        build   {-o -j -systems -v}
        check   {-systems}
        publish {-m -target -dry-run -systems}
    } $cmd]
    set opt [dict create -systems "" -j [_cpus] -v 0 -rows 2 -html "" -o . -m "" -target "" -dry-run 0]
    set pos {}
    while { [llength $rest] } {
        set rest [lassign $rest a]
        if { [string match -* $a] } {
            if { $a ni $allowed } { error "$cmd: unknown option $a ([join $allowed {, }])" }
            if { $a in {-v -dry-run} } { dict set opt $a 1; continue }
            if { ![llength $rest] } { error "$a needs a value" }
            set rest [lassign $rest v]
            if { $a in {-rows -j} && (![string is integer -strict $v] || $v < 1) } {
                error "$a $v: a whole number, 1 or more"
            }
            dict set opt $a $v
        } else { lappend pos $a }
    }
    if { [llength $pos] > ($cmd in {check publish}) } { error "$cmd: unexpected [lindex $pos end]" }
    if { [dict get $opt -systems] ne "" } { load $file -systems [dict get $opt -systems] } else { load $file }
    set run [list -jobs [dict get $opt -j] -verbose [dict get $opt -v]]

    switch -- $cmd {
        preview {
            set g [preview {*}$run]
            puts "[dict get $def name]: [_rows $g] rows from one run of each of [llength [cells]] conditions"
            foreach c [dg_tclListnames $g] { puts [format "  %-20s %s" $c [_type $g:$c]] }
            _report [check $g]
            if { [dict get $opt -html] ne "" } {
                write_html $g [_sample $g [dict get $opt -rows]] [dict get $opt -html]
                puts "wrote [dict get $opt -html]"
            }
        }
        build {
            if { ![file isdirectory [dict get $opt -o]] } { error "no folder [dict get $opt -o]" }
            set r [make_file [dict get $opt -o] {*}$run]
            _report $r
            puts "wrote [dict get $r path]: [dict get $r rows] rows,\
                [format %.1f [expr {[file size [dict get $r path]]/1024.0}]] KB,\
                [format %.1f [dict get $r seconds]] s"
            if { ![dict get $r repeatable] } {
                puts "WARNING: redoing one run with the same seed gave different trials, so this\
                    bank cannot be rebuilt from its definition. Something in it draws on a\
                    clock, threads of its own, or state left by the run before."
            }
        }
        check {
            if { ![llength $pos] } { error "check needs a FILE" }
            set r [check_file [lindex $pos 0]]
            _report $r
            puts "[lindex $pos 0]: [dict get $r rows] rows,\
                [expr {[llength [dict get $r errors]] ? "NOT ok" : "ok"}]"
            return [expr {[llength [dict get $r errors]] > 0}]
        }
        publish {
            set path [expr {[llength $pos] ? [lindex $pos 0] : [dict get $def name]}]
            set args [list -m [dict get $opt -m]]
            if { [dict get $opt -target] ne "" } { lappend args -target [dict get $opt -target] }
            set c [publish_command $path {*}$args]
            if { [dict get $opt -dry-run] } { puts $c; return 0 }
            if { [catch { exec {*}$c 2>@1 } out] } {
                error "not published\n[string map [list "\nchild process exited abnormally" {}] $out]"
            }
            puts $out
        }
    }
    return 0
}

proc trialbank::_report { r } {
    foreach e [dict get $r errors] { puts "  ERROR: $e" }
    foreach n [dict get $r notes] { puts "  $n" }
}

# The first N rows of each condition.
proc trialbank::_sample { g n } {
    variable def
    set conds {}
    foreach c [dict keys [dict get $def conditions]] {
        if { [dl_exists $g:$c] && [dl_datatype $g:$c] ne "list" } { lappend conds [dl_tcllist $g:$c] }
    }
    set out {}
    for { set i 0 } { $i < [_rows $g] } { incr i } {
        set key {}
        foreach col $conds { lappend key [lindex $col $i] }
        if { [incr seen($key)] <= $n } { lappend out $i }
    }
    return $out
}
