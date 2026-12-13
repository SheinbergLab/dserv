#
# test_df_inputs.tcl
#
#  df::add_recorded_streams, the declared-inputs step: what
#  ess/inputs/recorded (lib/ess_inputs-1.0.tm) names reaches the trials DG
#  as input_NAME_t, input_NAME_<field> and the per-row descriptor
#  input_NAME, with no extractor involved.
#
#  Built on a SYNTHETIC obs DG shaped like readESS output: per-obs
#  <ds>/<dst>/<dsn>, between-obs records as <session>/<sessiont>/<sessionn>
#  (one wrapped sublist each), obs_start_ms on the <sessiont> axis.
#
#  Checks: rows follow obsid; binary xy records split into fields (the dl_*
#  path) and a buffered record into samples (the record path); text records
#  split on their separator, a non-numeric one skipped; a discrete input led
#  by its state at onset at a negative time and running to the next obs's
#  onset; config values in force at each
#  trial's onset; a side stream; an extractor's column wins; an empty obs
#  gives empty lists.
#
#  Needs dlsh: run as `dlsh tests/test_df_inputs.tcl`.
#
set repo [file normalize [file join [file dirname [info script]] ..]]
tcl::tm::path add $repo/lib
package require df 2.0

set n 0; set fails 0
proc check {what got want} {
    incr ::n
    if {$got ne $want} { incr ::fails; puts "FAIL $what\n  got:  $got\n  want: $want" } else { puts "ok   $what" }
}
# float lists compare as rounded text
proc r {l} { lmap x $l {format %.3f $x} }

proc obs_col {g name type per_obs} {
    # per_obs: one {values times counts} per obs
    dl_set $g:<ds>$name  [dl_llist]
    dl_set $g:<dst>$name [dl_llist]
    dl_set $g:<dsn>$name [dl_llist]
    foreach o $per_obs {
        lassign $o v t c
        dl_append $g:<ds>$name  [dl_create $type {*}$v]
        dl_append $g:<dst>$name [dl_flist {*}$t]
        dl_append $g:<dsn>$name [dl_ilist {*}$c]
    }
}
proc session_col {g name type vals times} {
    dl_set $g:<session>$name  [dl_llist [dl_create $type {*}$vals]]
    dl_set $g:<sessiont>$name [dl_llist [dl_flist {*}$times]]
    dl_set $g:<sessionn>$name [dl_llist [dl_ilist {*}[lrepeat [llength $vals] 1]]]
}

# ---- the synthetic obs DG: 3 obs at 1000, 3000, 6000 ms ----------------------
set g [dg_create]
dl_set $g:obs_start_ms [dl_flist 1000 3000 6000]

# stick: binary float pairs. obs 2's second record is BUFFERED (two samples)
obs_col $g slider/position float {
    {{0.1 0.2  0.3 0.4  0.5 0.6} {10 20 30} {2 2 2}}
    {{} {} {}}
    {{1 2  3 4 5 6} {5 15} {2 4}}
}
# its calibration: 12.5 at the start, 13 from between obs 1 and 2
session_col $g slider/full_scale string {12.5 13.0} {-0.3 4000}
# engagement side stream: text 0/1, between obs and inside
session_col $g slider/active string {1 0} {900 2900}
obs_col $g slider/active string {
    {{} {} {}}
    {{1} {50} {1}}
    {{} {} {}}
}

# dial cursor: text "x,y,show,band"; one malformed record in obs 0
obs_col $g ess/dial/pointer string {
    {{0.0,0.0,0,0 bad -1.5,2.25,1,1} {1 2 3} {1 1 1}}
    {{} {} {}}
    {{3,4,1,0} {7} {1}}
}
session_col $g ess/dial/geometry string {"90,45,5"} {-0.2}
# its commits: "angle_rad source", one in obs 0
obs_col $g ess/dial/commit string {
    {{{1.570796 threshold}} {2.5} {1}}
    {{} {} {}}
    {{{0.5 touch}} {1.25} {1}}
}

# touch: binary short[3] {x y type}, a press and a drag in obs 0
obs_col $g mtouch/event short {
    {{100 200 0  110 205 1} {4 6} {3 3}}
    {{} {} {}}
    {{} {} {}}
}
session_col $g ess/screen_w string {1464} {-0.4}

# roam pose: float[3] x y t, BUFFERED -- obs 0 has one record of three
# poses (t 0, 8, 16 ms) under one time; obs 1 one pose
obs_col $g ess/roam/pos float {
    {{1 2 0  1.5 2.5 8  2 3 16} {10} {9}}
    {{3 4 100} {5} {3}}
    {{} {} {}}
}
# text side streams: a state word, and a comma-joined record
session_col $g ess/sling/state string {idle armed} {900 2950}
session_col $g ess/roam/regions string {3,1} {1005}

# d-pad: discrete ints, between obs and inside
session_col $g ess/joystick/dir long {-1 3} {500 2500}
obs_col $g ess/joystick/dir long {
    {{2} {100} {1}}
    {{} {} {}}
    {{-1} {40} {1}}
}

set key [dict create version 1 inputs [dict create \
    stick  {kind xy frame device stream slider/position fields {x y}
            encoding float sep { } units slider timestamps box
            config slider/full_scale side {engaged slider/active commit slider/swipe/angle}
            meta {} derived_from {} owners slider continuous 1
            obs_limited 1 status live missing_config {}} \
    cursor {kind pointer frame screen stream ess/dial/pointer
            fields {x y show band} encoding text sep , units deg
            timestamps host config ess/dial/geometry
            side {commit ess/dial/commit} events commit meta {}
            derived_from stick owners dial continuous 1 obs_limited 1
            status live missing_config {}} \
    pot    {kind axis frame device stream slider/position fields v width 2
            encoding float sep { } units slider timestamps box config {}
            side {} meta {} derived_from {} owners slider continuous 1
            obs_limited 1 status live missing_config {}} \
    touch  {kind pointer frame screen stream mtouch/event fields {x y type}
            width 3 encoding int sep { } units px timestamps host
            config ess/screen_w side {} meta {} derived_from {} owners touch
            continuous 1 obs_limited 1 status live missing_config {} sparse 1} \
    pose   {kind pointer frame screen stream ess/roam/pos fields {x y t}
            width 3 encoding float sep { } units deg timestamps host
            config {} side {state ess/sling/state regions ess/roam/regions}
            meta {} derived_from {} owners roam continuous 1 obs_limited 1
            status live missing_config {} bufsize 120 time_field t} \
    pad    {kind dir8 frame device stream ess/joystick/dir fields dir
            encoding int sep { } units {} timestamps box config {} side {}
            meta {convention {0-7 cw from up}} derived_from {}
            owners joystick continuous 0 obs_limited 0 status live
            missing_config {}} \
]]
session_col $g ess/inputs/recorded string [list $key] {-0.1}

# ---- trials: obs 2 then obs 0 then obs 1 -------------------------------------
set trials [dg_create]
dl_set $trials:obsid [dl_ilist 2 0 1]
df::add_recorded_streams $trials $g

# stick
check "stick t, obsid order" [r [dl_tcllist $trials:input_stick_t:1]] [r {10 20 30}]
check "stick x"              [r [dl_tcllist $trials:input_stick_x:1]] [r {0.1 0.3 0.5}]
check "stick y"              [r [dl_tcllist $trials:input_stick_y:1]] [r {0.2 0.4 0.6}]
check "stick: buffered record split, its samples share the time" \
    [list [r [dl_tcllist $trials:input_stick_t:0]] [r [dl_tcllist $trials:input_stick_x:0]]] \
    [list [r {5 15 15}] [r {1 3 5}]]
check "stick: empty obs"     [dl_length $trials:input_stick_t:2] 0
check "stick x is float"     [dl_datatype $trials:input_stick_x:0] float

# pot: an axis on the same pair stream, width 2 -- the first of each pair
check "axis from a pair (dl path)" [r [dl_tcllist $trials:input_pot_v:1]] [r {0.1 0.3 0.5}]
check "axis from a pair (buffered)" [r [dl_tcllist $trials:input_pot_v:0]] [r {1 3 5}]
check "axis has no y" [dl_exists $trials:input_pot_y] 0
check "owners list in descriptor" [string match {*"owners":\["slider"\]*} [dl_get $trials:input_pot 0]] 1

# side stream: state at onset, then changes
check "engaged trial obs0: state at onset (t<0), and the change before the next obs" \
    [list [r [dl_tcllist $trials:input_stick_engaged_t:1]] [dl_tcllist $trials:input_stick_engaged:1]] \
    [list [r {-100 1900}] {1.0 0.0}]
check "engaged trial obs1: prior then in-obs" \
    [list [r [dl_tcllist $trials:input_stick_engaged_t:2]] [dl_tcllist $trials:input_stick_engaged:2]] \
    [list [r {-100 50}] {0.0 1.0}]

check "a side stream never published gets no columns" \
    [list [dl_exists $trials:input_stick_commit] [dl_exists $trials:input_stick_commit_t]] {0 0}
check "... nor a place in the descriptor" \
    [string match {*"side":{"engaged":"input_stick_engaged"},*} [dl_get $trials:input_stick 0]] 1

# cursor: text split on ",", malformed record skipped
check "cursor t (bad record dropped)" [r [dl_tcllist $trials:input_cursor_t:1]] [r {1 3}]
check "cursor x"    [r [dl_tcllist $trials:input_cursor_x:1]] [r {0 -1.5}]
check "cursor band" [r [dl_tcllist $trials:input_cursor_band:1]] [r {0 1}]
check "cursor obs2" [r [dl_tcllist $trials:input_cursor_y:0]] [r {4}]
check "commit: the angle, the source word ignored" \
    [r [dl_tcllist $trials:input_cursor_commit:1]] [r {1.570796}]
check "commit t" [r [dl_tcllist $trials:input_cursor_commit_t:1]] [r {2.5}]
check "touch: short x3 records split into fields" \
    [list [dl_tcllist $trials:input_touch_x:1] [dl_tcllist $trials:input_touch_y:1] \
         [dl_tcllist $trials:input_touch_type:1]] {{100 110} {200 205} {0 1}}
check "buffered pose: each sample timed by its own t" \
    [r [dl_tcllist $trials:input_pose_t:1]] [r {10 18 26}]
check "buffered pose: x" [r [dl_tcllist $trials:input_pose_x:1]] [r {1 1.5 2}]
check "a single-pose record keeps the record's time" \
    [r [dl_tcllist $trials:input_pose_t:2]] [r {5}]
check "the time field gets no column of its own" \
    [lsearch -all -inline [dg_tclListnames $trials] input_pose*] \
    {input_pose_t input_pose_x input_pose_y input_pose_state_t input_pose_state input_pose_regions_t input_pose_regions input_pose}
check "a state-word side stream is kept as strings" \
    [list [dl_tcllist $trials:input_pose_state:1] [dl_datatype $trials:input_pose_state:1]] \
    {{idle armed} string}
check "a comma-joined side record is kept whole" \
    [dl_tcllist $trials:input_pose_regions:1] {3,1}
check "touch: integer columns" [dl_datatype $trials:input_touch_x:1] long
check "touch: screen config in the descriptor" \
    [expr {[string first {"ess/screen_w":1464} [dl_get $trials:input_touch 1]] >= 0}] 1
check "an event: no carry-over of the last commit before onset" \
    [list [dl_length $trials:input_cursor_commit:2] \
         [r [dl_tcllist $trials:input_cursor_commit:0]]] [list 0 [r {0.5}]]
check "descriptor lists the events" \
    [expr {[string first {"events":["commit"]} [dl_get $trials:input_cursor 0]] >= 0}] 1

# pad: discrete, led by the state at onset
check "pad obs0: state at onset, the in-obs edge, the edge before the next obs" \
    [list [r [dl_tcllist $trials:input_pad_t:1]] [dl_tcllist $trials:input_pad_dir:1]] \
    [list [r {-500 100 1500}] {-1 2 3}]
check "pad obs1: state at onset only" \
    [list [r [dl_tcllist $trials:input_pad_t:2]] [dl_tcllist $trials:input_pad_dir:2]] \
    [list [r {-500}] {3}]
check "pad obs2: last edge long before, then in-obs" \
    [list [r [dl_tcllist $trials:input_pad_t:0]] [dl_tcllist $trials:input_pad_dir:0]] \
    [list [r {-3500 40}] {3 -1}]
check "pad dir is long" [dl_datatype $trials:input_pad_dir:0] long

# descriptor: config in force at onset
set d0 [dl_get $trials:input_stick 1]
set d2 [dl_get $trials:input_stick 0]
check "descriptor kind/frame" \
    [string match {*"kind":"xy","frame":"device","fields":\["x","y"\]*} $d0] 1
check "descriptor full_scale at obs0 onset" [string match {*"config":{"slider/full_scale":12.5}*} $d0] 1
check "descriptor full_scale at obs2 onset" [string match {*"config":{"slider/full_scale":13.0}*} $d2] 1
check "descriptor side" [string match {*"side":{"engaged":"input_stick_engaged"}*} $d0] 1
check "descriptor geometry string" \
    [string match {*"config":{"ess/dial/geometry":"90,45,5"}*} [dl_get $trials:input_cursor 0]] 1
check "descriptor meta" \
    [string match {*"meta":{"convention":"0-7 cw from up"}*} [dl_get $trials:input_pad 0]] 1
check "descriptor derived_from" \
    [string match {*"derived_from":"stick"*} [dl_get $trials:input_cursor 0]] 1

# ---- an extractor's column wins -----------------------------------------------
set t2 [dg_create]
dl_set $t2:obsid [dl_ilist 0]
dl_set $t2:input_stick_t [dl_llist [dl_flist 99]]
df::add_recorded_streams $t2 $g
check "extractor column kept" [dl_tcllist $t2:input_stick_t:0] 99.0
check "no stick fields added" [dl_exists $t2:input_stick_x] 0
check "others still added"    [dl_exists $t2:input_pad_dir] 1

# ---- a file with no key: untouched --------------------------------------------
# ---- text records: the dl_scanFields path and the Tcl path agree ----------
# Ragged, non-numeric, extra-field and padded records, comma- and
# whitespace-separated, each converted with df::scan_fields forced to 0 (the
# Tcl loop, what an older dlsh gets) and to 1 (dl_scanFields).
if {[info commands dl_scanFields] ne ""} {
    set gt [dg_create]
    dl_set $gt:obs_start_ms [dl_flist 0 1000]
    obs_col $gt ess/x/comma string {
        {{1,2,1 3,4 x,5,1 " 6 , 7 ,0" 8,9,1,extra 1e3,-2,0} {1 2 3 4 5 6} {1 1 1 1 1 1}}
        {{,,, 1,2,} {7 8} {1 1}}
    }
    obs_col $gt ess/x/space string {
        {{"1 2" "  3\t4  " "5" "6 x" "7 8 9"} {1 2 3 4 5} {1 1 1 1 1}}
        {{} {} {}}
    }
    set tk [dict create version 1 inputs [dict create \
        comma {kind pointer frame screen stream ess/x/comma fields {x y show}
               encoding text sep , units deg timestamps host config {} side {}
               meta {} derived_from {} owners t continuous 1 obs_limited 1
               status live missing_config {}} \
        space {kind xy frame screen stream ess/x/space fields {x y}
               encoding text sep { } units deg timestamps host config {} side {}
               meta {} derived_from {} owners t continuous 1 obs_limited 1
               status live missing_config {}} \
    ]]
    session_col $gt ess/inputs/recorded string [list $tk] {-0.1}
    set got {}
    foreach mode {0 1} {
        set df::scan_fields $mode
        set tt [dg_create]
        dl_set $tt:obsid [dl_ilist 0 1]
        df::add_recorded_streams $tt $gt
        set out {}
        foreach col [lsort [lsearch -all -inline [dg_tclListnames $tt] input_*_*]] {
            lappend out $col [dl_datatype $tt:$col:0] \
                [lmap row [dl_tcllist $tt:$col] { r $row }]
        }
        lappend got $out
    }
    set df::scan_fields ""
    check "text: dl_scanFields and the Tcl loop give the same columns" \
        [lindex $got 1] [lindex $got 0]
    check "text: the records kept (comma)" \
        [lrange [lindex $got 1] 0 2] [list input_comma_show float [list [r {1 0 1 0}] {}]]
    check "text: whitespace runs and tabs (space)" \
        [lsearch -inline -exact -index 0 [lmap {a b c} [lindex $got 1] {list $a $c}] input_space_x] \
        [list input_space_x [list [r {1 3 7}] {}]]
} else {
    puts "skip text-path parity: this dlsh has no dl_scanFields"
}

set g0 [dg_create]
dl_set $g0:obs_start_ms [dl_flist 0]
set t3 [dg_create]
dl_set $t3:obsid [dl_ilist 0]
df::add_recorded_streams $t3 $g0
check "no key, no input columns" [lsearch -all -inline [dg_tclListnames $t3] input_*] {}

if {$fails} {
    puts "$fails of $n checks FAILED"
    exit 1
}
puts "all checks passed ($n)"
