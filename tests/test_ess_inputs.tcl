#
# test_ess_inputs.tcl
#
#  The input registry (lib/ess_inputs-1.0.tm): input_declare's defaults and
#  validation, retract by name and by owner, and input_log_matches -- the
#  logger match each kind gets, config datapoints matched for the whole file
#  and re-emitted, the decode key ess/inputs/recorded, and the status of an
#  input nothing has published yet (recorded, never refused).
#
#  A UNIT test: dserv is STUBBED (the logger and the datapoint store are
#  recorded into Tcl variables), so this runs under plain tclsh with no
#  server. The module is sourced as is.
#
#  Run as: tclsh tests/test_ess_inputs.tcl        (or: ctest -R ess_inputs)
#

set ::REPO [file normalize [file join [file dirname [info script]] ..]]

# ---- stubs ------------------------------------------------------------------
set ::matches {}         ;# {file dp obs_limited bufsize every} per call
array set ::store {}     ;# the datapoint store
set ::warnings {}
proc dservLoggerAddMatch { f dp {obs 0} {buf 0} {every 1} } {
    lappend ::matches [list $dp $obs $buf $every]
}
proc dservExists { dp } { info exists ::store($dp) }
proc dservSet { dp v } { set ::store($dp) $v }
namespace eval ess {
    proc ess_warning { msg {cat system} } { lappend ::warnings $msg }
}

source [file join $::REPO lib ess_inputs-1.0.tm]

set n 0; set fails 0
proc check {what got want} {
    incr ::n
    if {$got ne $want} {
        incr ::fails; puts "FAIL $what\n  got:  $got\n  want: $want"
    } else { puts "ok   $what" }
}
proc errs {script} {
    if {[catch {uplevel 1 $script} e]} { return $e }
    return ""
}

# ---- declare: defaults by kind --------------------------------------------
::ess::input_declare stick xy -stream slider/position -units slider \
    -timestamps box -config {slider/full_scale slider/settings} \
    -side {engaged slider/active} -owner slider
set d [::ess::input_declared stick]
check "xy fields default"    [dict get $d fields] {x y}
check "xy encoding default"  [dict get $d encoding] float
check "xy frame default"     [dict get $d frame] device
check "xy continuous"        [dict get $d continuous] 1
check "options kept"         [list [dict get $d units] [dict get $d timestamps] [dict get $d owners]] {slider box slider}
check "width defaults to fields" [dict get $d width] 2

::ess::input_declare cursor pointer -stream ess/dial/pointer -encoding text \
    -sep , -fields {x y show band} -config ess/dial/geometry \
    -derived_from stick -owner dial
set d [::ess::input_declared cursor]
check "pointer frame default" [dict get $d frame] screen
check "pointer fields given"  [dict get $d fields] {x y show band}
check "text sep"              [dict get $d sep] ,
::ess::input_declare ml xy -stream x -side {a p
        b q} -events b -owner t
check "-events kept" [dict get [::ess::input_declared ml] events] b
check "-bufsize without -time_field refused" \
    [catch { ::ess::input_declare bf xy -stream x -bufsize 120 }] 1
check "-time_field must be a field" \
    [catch { ::ess::input_declare bf xy -stream x -fields {x y} -time_field t }] 1
check "-bufsize must be a count" \
    [catch { ::ess::input_declare bf xy -stream x -fields {x y t} -bufsize big -time_field t }] 1
check "-events must name a side role" \
    [catch { ::ess::input_declare ml2 xy -stream x -side {a p} -events z }] 1
check "multi-line list literal canonicalized" [dict get [::ess::input_declared ml] side] {a p b q}
::ess::input_retract ml

::ess::input_declare pad dir8 -stream ess/joystick/dir -owner joystick
set d [::ess::input_declared pad]
check "dir8 discrete"         [dict get $d continuous] 0
check "dir8 int"              [dict get $d encoding] int
check "dir8 field"            [dict get $d fields] dir

::ess::input_declare keys buttons -stream extio/box01/state/group/keys \
    -meta {labels {left right} bits {0 1}} -owner buttons

# ---- declare: validation ----------------------------------------------------
check "bad kind"     [string match *kind* [errs {::ess::input_declare a knob -stream x}]] 1
check "no stream"    [string match *-stream* [errs {::ess::input_declare a xy}]] 1
check "bad name"     [string match *name* [errs {::ess::input_declare 9a xy -stream x}]] 1
check "bad option"   [string match *unknown* [errs {::ess::input_declare a xy -stream x -bogus 1}]] 1
check "bad encoding" [string match *encoding* [errs {::ess::input_declare a xy -stream x -encoding hex}]] 1
check "odd side"     [string match *side* [errs {::ess::input_declare a xy -stream x -side engaged}]] 1
check "width < fields" [string match *-width* [errs {::ess::input_declare a xy -stream x -width 1}]] 1
check "width not int"  [string match *-width* [errs {::ess::input_declare a axis -stream x -width two}]] 1
check "failed declare adds nothing" [::ess::input_declared a] ""

# redeclare replaces the description; owners accumulate
::ess::input_declare pad dir8 -stream ess/joystick/dir -owner joystick -units sector
check "redeclare replaces" [dict get [::ess::input_declared pad] units] sector
check "same owner once"    [dict get [::ess::input_declared pad] owners] joystick
::ess::input_declare stick xy -stream slider/position -units slider \
    -timestamps box -config {slider/full_scale slider/settings} \
    -side {engaged slider/active} -owner dial
check "second reader adds an owner" [dict get [::ess::input_declared stick] owners] {dial slider}

# a 1-D pot on a pair: axis, one field, width 2
::ess::input_declare pot axis -stream slider/position -width 2 -owner slider
check "axis width 2" [list [dict get [::ess::input_declared pot] fields] [dict get [::ess::input_declared pot] width]] {v 2}
::ess::input_retract pot
check "names" [lsort [dict keys [::ess::input_declared]]] {cursor keys pad stick}

# ---- log matches ------------------------------------------------------------
set ::store(slider/position) {0.0 0.0}
set ::store(slider/full_scale) 12.5
set ::store(ess/joystick/dir) -1
# slider/settings, ess/dial/geometry, ess/dial/pointer, keys: no value yet
set ::matches {}; set ::warnings {}
set re [::ess::input_log_matches /tmp/x.ess]

proc rule {dp} {
    foreach m $::matches { if {[lindex $m 0] eq $dp} { return [lrange $m 1 end] } }
    return none
}
check "continuous stream: obs-limited, unbuffered"  [rule slider/position] {1 0 1}
check "pointer stream: obs-limited, unbuffered"     [rule ess/dial/pointer] {1 0 1}
check "dir8 stream: whole file, unbuffered"         [rule ess/joystick/dir] {0 0 1}
check "buttons stream: whole file"                  [rule extio/box01/state/group/keys] {0 0 1}
check "side stream: whole file"                     [rule slider/active] {0 0 1}
check "config: whole file"                          [rule slider/full_scale] {0 0 1}
check "geometry config: whole file"                 [rule ess/dial/geometry] {0 0 1}
check "key matched"                                 [rule ess/inputs/recorded] {0 0 1}
set dps {}; foreach m $::matches { lappend dps [lindex $m 0] }
check "each datapoint matched once" [llength $dps] [llength [lsort -unique $dps]]

check "re-emit: existing config, then the key" $re {slider/full_scale ess/inputs/recorded}

set key $::store(ess/inputs/recorded)
check "key version" [dict get $key version] 1
set ins [dict get $key inputs]
check "key names"   [lsort [dict keys $ins]] {cursor keys pad stick}
check "live status"     [dict get $ins stick status] live
check "no_value status" [dict get $ins cursor status] no_value
check "obs_limited in key" [list [dict get $ins stick obs_limited] [dict get $ins pad obs_limited]] {1 0}
check "missing config listed" [dict get $ins stick missing_config] slider/settings
check "meta carried"   [dict get $ins keys meta] {labels {left right} bits {0 1}}
check "derived_from"   [dict get $ins cursor derived_from] stick
# warnings: the continuous input with no value, the two inputs missing config
check "warn: no-value continuous input" [llength [lsearch -all $::warnings "input cursor: nothing*"]] 1
check "no warn: no-value discrete input" [llength [lsearch -all $::warnings "input keys:*"]] 0
check "warn: missing config" [llength [lsearch -all $::warnings "*no value for*"]] 2

# ---- retract ----------------------------------------------------------------
::ess::input_retract pad
::ess::input_retract never_declared
check "retract one" [lsort [dict keys [::ess::input_declared]]] {cursor keys stick}
::ess::input_retract_owner dial
check "retract by owner: sole owner forgotten" [lsort [dict keys [::ess::input_declared]]] {keys stick}
check "retract by owner: shared input keeps the rest" [dict get [::ess::input_declared stick] owners] slider
::ess::input_retract_owner slider
check "last owner gone, input gone" [lsort [dict keys [::ess::input_declared]]] keys
::ess::inputs_clear
check "clear" [dict size [::ess::input_declared]] 0

# nothing declared: only the (empty) key is matched and re-emitted
set ::matches {}
set re [::ess::input_log_matches /tmp/y.ess]
check "empty registry: key only" $re ess/inputs/recorded
check "empty registry: empty inputs" [dict get $::store(ess/inputs/recorded) inputs] {}

# ---- slider_declare (lib/ess_transports-1.0.tm), extracted from its source --
# Located by string search, as tests/test_ess_binds.tcl does.
set fh [open [file join $::REPO lib ess_transports-1.0.tm]]; set tsrc [read $fh]; close $fh
set start [string first "\n    proc slider_declare " $tsrc]
set end   [string first "\n    \}\n" $tsrc $start]
set nl    [string first "\n" $tsrc [expr {$start + 1}]]
set head  [string trimright [string range $tsrc [expr {$start + 1}] [expr {$nl - 1}]] " \{"]
proc ::ess::slider_declare [lindex $head 2] [string range $tsrc [expr {$nl + 1}] [expr {$end - 1}]]
proc dservGet { dp } { set ::store($dp) }

::ess::inputs_clear
set ::store(slider/settings) {source extio chan_x 0 chan_y -1}
::ess::slider_declare dial
set d [::ess::input_declared slider]
check "slider: extio stick is xy, box-stamped" \
    [list [dict get $d kind] [dict get $d fields] [dict get $d timestamps]] {xy {x y} box}
check "slider: calibration as config" [dict get $d config] {slider/full_scale slider/settings}
check "slider: side streams" [dict keys [dict get $d side]] {active swipe_engaged swipe_angle swipe_mag}
check "slider: source in meta" [dict get $d meta] {source extio}
::ess::slider_declare joystick
check "slider: a second reader shares it" [dict get [::ess::input_declared slider] owners] {dial joystick}

::ess::inputs_clear
set ::store(slider/settings) {source ain chan_x 0 chan_y -1}
::ess::slider_declare slider
set d [::ess::input_declared slider]
check "slider: ain pot with chan_y -1 is an axis on the pair" \
    [list [dict get $d kind] [dict get $d fields] [dict get $d width] [dict get $d timestamps]] {axis v 2 host}

::ess::inputs_clear
unset ::store(slider/settings)
::ess::slider_declare roam
check "slider: no settings yet -- xy, host" \
    [list [dict get [::ess::input_declared slider] kind] [dict get [::ess::input_declared slider] meta]] {xy {source auto}}

# ---- touch and mouse: touch_declare / touch_deinit (lib/ess-2.0.tm) and
# mouse_declare (lib/ess_transports-1.0.tm), extracted the same way --------
proc extract { file name } {
    set fh [open [file join $::REPO lib $file]]; set src [read $fh]; close $fh
    set start [string first "\n    proc $name " $src]
    set end   [string first "\n    \}\n" $src $start]
    set nl    [string first "\n" $src [expr {$start + 1}]]
    set head  [string trimright [string range $src [expr {$start + 1}] [expr {$nl - 1}]] " \{"]
    proc ::ess::$name [lindex $head 2] [string range $src [expr {$nl + 1}] [expr {$end - 1}]]
}
extract ess-2.0.tm touch_declare
extract ess-2.0.tm touch_deinit
extract ess_transports-1.0.tm mouse_declare
proc dservRemoveMatch { args } {}
proc dpointRemoveScript { args } {}
namespace eval ess { variable touch_windows; set touch_windows(dpoint) proc/touch_windows
                     variable touch_active 1 }

::ess::inputs_clear
::ess::touch_declare touch
set d [::ess::input_declared touch]
check "touch: pointer on mtouch/event, short x3 in px" \
    [list [dict get $d kind] [dict get $d stream] [dict get $d encoding] \
         [dict get $d fields] [dict get $d width] [dict get $d units]] \
    {pointer mtouch/event int {x y type} 3 px}
check "touch: the screen it maps onto is its config" [dict get $d config] \
    {ess/screen_w ess/screen_h ess/screen_halfx ess/screen_halfy}
check "touch: sparse" [dict get $d sparse] 1
::ess::touch_declare sling
check "touch: the sling shares it" [dict get [::ess::input_declared touch] owners] {sling touch}

::ess::mouse_declare dial
set d [::ess::input_declared mouse]
check "mouse: pointer on mouse/event with its range as config" \
    [list [dict get $d kind] [dict get $d stream] [dict get $d config] [dict get $d sparse]] \
    {pointer mouse/event mouse/event/range 1}

puts "\n-sparse: no value at open is not warned about"
array unset ::store mtouch/event; array unset ::store mouse/event
set ::warnings {}
::ess::input_log_matches /tmp/t.ess
check "no 'nothing has published' warning for touch or mouse" \
    [lsearch -all -inline -glob $::warnings "*nothing has published*"] {}
::ess::input_declare stick2 xy -stream nowhere/yet -owner t
set ::warnings {}
::ess::input_log_matches /tmp/t.ess
check "a non-sparse continuous input still warns" \
    [llength [lsearch -all -glob $::warnings "*nothing has published nowhere/yet*"]] 1
::ess::input_retract stick2
check "touch is recorded obs-limited, unbuffered" [rule mtouch/event] {1 0 1}
::ess::input_declare pose pointer -stream ess/roam/pos -fields {x y t} -width 3 \
    -bufsize 120 -time_field t -owner roam
set ::matches {}
::ess::input_log_matches /tmp/t.ess
check "a -bufsize stream is logged obs-limited and buffered" [rule ess/roam/pos] {1 120 1}
::ess::input_retract pose
check "its screen config is recorded for the file" [rule ess/screen_halfx] {0 0 1}

::ess::touch_deinit
check "touch_deinit: touch_active cleared" $::ess::touch_active 0
check "touch_deinit: drops only touch's claim" [dict get [::ess::input_declared touch] owners] sling
::ess::touch_deinit
check "touch_deinit runs again harmlessly" [dict exists [::ess::input_declared] touch] 1

# ---- ess/inputs/declared: the live declarations ---------------------------
::ess::inputs_clear
check "cleared: declared is published empty" [dict get $::store(ess/inputs/declared) inputs] {}
::ess::input_declare pub_a xy -stream pub/a -owner one
::ess::input_declare pub_b axis -stream pub/b -owner two
set dd $::store(ess/inputs/declared)
check "declared: version and names" [list [dict get $dd version] [lsort [dict keys [dict get $dd inputs]]]] {1 {pub_a pub_b}}
check "declared: the stream" [dict get $dd inputs pub_a stream] pub/a
::ess::input_retract_owner one
check "retract_owner republishes" [dict keys [dict get $::store(ess/inputs/declared) inputs]] pub_b
::ess::input_retract pub_b
check "retract republishes" [dict get $::store(ess/inputs/declared) inputs] {}

# ---- input_label: meta device, kept across re-declares --------------------
::ess::inputs_clear
::ess::input_label lab_s "linear slider"            ;# before it is declared
::ess::input_declare lab_s xy -stream lab/s -meta {source extio} -owner slider
set dd $::store(ess/inputs/declared)
check "label: set before declare is published" [dict get $dd inputs lab_s meta] {source extio device {linear slider}}
check "label: input_declared carries it" [dict get [::ess::input_declared lab_s] meta device] {linear slider}
check "label: returned" [::ess::input_label lab_s] {linear slider}
::ess::input_declare lab_j dir8 -stream lab/j -meta {device {box switches}} -owner joystick
check "label: a component's own meta device stands" [dict get [::ess::input_declared lab_j] meta device] {box switches}
::ess::input_label lab_j "analog stick, 8 sectors"
check "label: set after declare republishes" [dict get $::store(ess/inputs/declared) inputs lab_j meta device] {analog stick, 8 sectors}
::ess::input_retract_owner slider
::ess::input_declare lab_s xy -stream lab/s -owner slider
check "label: kept across a re-declare" [dict get [::ess::input_declared lab_s] meta device] {linear slider}
::ess::input_label lab_j ""
check "label: empty removes it, the component's returns" [dict get [::ess::input_declared lab_j] meta device] {box switches}
set ::matches {}
array unset ::store; array set ::store {}
::ess::input_log_matches f
check "label: in the file's key" [dict get $::store(ess/inputs/recorded) inputs lab_s meta device] {linear slider}
# a rig's labels, under a system's
namespace eval ::settings { proc get {sub key} { if {"$sub $key" eq "inputs labels"} { return $::riglabels }; error "no $sub $key" } }
set ::riglabels {lab_s {analog stick} lab_j {analog stick, 8 sectors}}
check "label: the system's wins over the rig's" [::ess::input_label lab_s] {linear slider}
check "label: the rig's when the system has none" [::ess::input_label lab_j] {analog stick, 8 sectors}
::ess::inputs_clear
check "label: cleared with the system" [::ess::input_label lab_s] {analog stick}
check "label: rig labels normalised" [::ess::input_labels_norm {a { x } b {}}] {a x}
check "label: rig labels must be pairs" [string match *pairs* [errs { ::ess::input_labels_norm {a b c} }]] 1
check "label: wants name ?label?" [string match *wants* [errs { ::ess::input_label a b c }]] 1
rename ::settings::get {}

if {$fails} {
    puts "$fails of $n checks FAILED"
    exit 1
}
puts "all checks passed ($n)"
