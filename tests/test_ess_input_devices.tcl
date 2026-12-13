#
#  test_ess_input_devices.tcl
#
#  The joystick and button channels as declared inputs (step 4 of
#  docs/input_components_audit.md):
#
#    - joystick_init declares `joystick`, a dir8 on ess/joystick/dir, for
#      every transport (box group, analog, legacy), with the nibble and the
#      latched response as side streams and the transport in its meta;
#    - button_init declares `button_<chan>` on ess/button/<chan>, its meta
#      naming what drives it; button_deinit retracts them all;
#    - a chord group bound by BOTH the joystick and button channels keeps
#      working when either lets go: each adds and removes only its own
#      script, and the match goes with the last user.
#
#  A UNIT test: dserv is STUBBED, and the real lib/ess_inputs-1.0.tm and
#  lib/ess_transports-1.0.tm are sourced.
#
#  Run as: dlsh tests/test_ess_input_devices.tcl  (or: ctest -R ess_input_devices)
#

set ::REPO [file normalize [file join [file dirname [info script]] ..]]

# --- stubs -------------------------------------------------------------
rename package __real_package
proc package { sub args } {
    switch -- $sub { require { return 1.0 } provide { return } \
                     default { return [__real_package $sub {*}$args] } }
}
namespace eval ::settings { proc declare { args } {} ; proc get { args } { error "no settings" } }
proc now {} { return 1000 }
proc dservSet { k v } { set ::DP($k) $v }
proc dservGet { k } { return $::DP($k) }
proc dservExists { k } { return [info exists ::DP($k)] }
proc dservTouch { k } {}
proc dservKeys { args } { return [array names ::DP] }
proc dservTimestamp { k } { return 1000 }
set ::CALLS {}
foreach p { dservAddExactMatch dservAddMatch dservRemoveMatch
            dpointAddScript dpointRemoveScript dpointSetScript } {
    proc $p { args } [format { lappend ::CALLS [list %s {*}$args] } $p]
}
set ::LOGGED {}
proc dservLoggerAddMatch { f dp args } { lappend ::LOGGED [list $dp {*}$args] }
proc do_update {} {}
proc ::joystick_init {} {}                    ;# the legacy HID setup (essconf)
set ::WARN {}
namespace eval ess {
    proc ess_warning { msg args } { lappend ::WARN $msg }
    proc respwin_active {} { return 1 }
}
source [file join $::REPO lib ess_inputs-1.0.tm]
source [file join $::REPO lib ess_transports-1.0.tm]

set ::FAIL 0
set ::N 0
proc check { name got want } {
    incr ::N
    if { $got eq $want } { puts "ok    $name" } \
    else { puts "FAIL  $name\n        got:  $got\n        want: $want"; set ::FAIL 1 }
}
proc calls { verb } { lmap c $::CALLS { expr {[lindex $c 0] eq $verb ? [lrange $c 1 end] : [continue]} } }
proc decl { name } { ::ess::input_declared $name }
proc declared { name } { dict exists [::ess::input_declared] $name }
set G extio/*/state/group/joystick

# --- the joystick, box transport ---------------------------------------
puts "joystick on a box group:"
set ::CALLS {}
::ess::joystick_init {} box {* joystick}
check "the group is matched once, as a glob"  [calls dservAddMatch] [list [list $G]]
check "its script is ADDED, not set"          [calls dpointAddScript] \
    [list [list $G ::ess::joystick_process_group]]
check "no SetScript on the group"             [calls dpointSetScript] {}
set d [decl joystick]
check "declared: dir8 on ess/joystick/dir"    [list [dict get $d kind] [dict get $d stream]] \
    {dir8 ess/joystick/dir}
check "text, host-stamped"                    [list [dict get $d encoding] [dict get $d timestamps]] \
    {text host}
check "side streams"                          [dict get $d side] \
    {value ess/joystick/value response ess/joystick/response}
check "the response is an event"              [dict get $d events] response
check "meta: transport and group"             \
    [list [dict get $d meta transport] [dict get $d meta group]] [list box $G]
check "owned by the joystick"                 [dict get $d owners] joystick

# --- a button channel on the SAME group --------------------------------
puts "\na button channel on the joystick's group:"
set ::CALLS {}
::ess::button_init 0 {} box {* joystick up}
check "no second match for the shared group"  [calls dservAddMatch] {}
check "the dispatcher is added beside it"     [calls dpointAddScript] \
    [list [list $G ::ess::button_group_dispatch]]
check "no SetScript (it would replace the joystick's)" [calls dpointSetScript] {}
set b [decl button_0]
check "declared: buttons on ess/button/0"     [list [dict get $b kind] [dict get $b stream] [dict get $b fields]] \
    {buttons ess/button/0 pressed}
check "meta: box group member"                \
    [list [dict get $b meta source] [dict get $b meta dpoint] [dict get $b meta label]] \
    [list box_group $G up]

puts "\nbutton_deinit leaves the joystick alone:"
set ::CALLS {}
::ess::button_deinit
check "removes only its own script"           [calls dpointRemoveScript] \
    [list [list $G ::ess::button_group_dispatch]]
check "keeps the match the joystick needs"    [calls dservRemoveMatch] {}
check "button_0 retracted"                    [declared button_0] 0
check "joystick still declared"               [declared joystick] 1

puts "\njoystick_deinit, last user of the group:"
set ::CALLS {}
::ess::joystick_deinit
check "removes its script"                    [calls dpointRemoveScript] \
    [list [list $G ::ess::joystick_process_group]]
check "and now the match"                     [calls dservRemoveMatch] [list [list $G]]
check "joystick retracted"                    [declared joystick] 0

puts "\nthe other order: joystick_deinit first leaves the buttons alone:"
::ess::button_init 0 {} box {* joystick up}
::ess::joystick_init {} box {* joystick}
set ::CALLS {}
::ess::joystick_deinit
check "removes only the joystick's script"    [calls dpointRemoveScript] \
    [list [list $G ::ess::joystick_process_group]]
check "keeps the match"                       [calls dservRemoveMatch] {}
set ::CALLS {}
::ess::button_deinit
check "button_deinit drops the match last"    [calls dservRemoveMatch] [list [list $G]]

puts "\na joystick re-init on another group lets the first one go:"
::ess::joystick_init {} box {office joystick}
set ::CALLS {}
::ess::joystick_init {} box {office hat}
check "old group released"                    [calls dservRemoveMatch] \
    [list [list extio/office/state/group/joystick]]
check "new group matched exactly"             [calls dservAddExactMatch] \
    [list [list extio/office/state/group/hat]]
check "re-declared with the new group"        [dict get [decl joystick] meta group] \
    extio/office/state/group/hat
::ess::joystick_deinit

# --- other transports ---------------------------------------------------
puts "\nanalog and legacy transports:"
::ess::joystick_init {} analog {threshold 5.0}
set d [decl joystick]
check "analog: derived from the slider"       [dict get $d derived_from] slider
check "analog: its tuning in the meta"        \
    [list [dict get $d meta transport] [dict get $d meta threshold]] {analog 5.0}
check "analog: the slider is declared too"    [declared slider] 1
::ess::joystick_deinit
check "deinit retracts the slider claim too"  [declared slider] 0
::ess::joystick_init
set d [decl joystick]
check "legacy: declared, saying dir is not decoded" \
    [list [dict get $d meta transport] [string match *raw* [dict get $d meta value]]] {legacy 1}
::ess::joystick_deinit

puts "\nbutton sources:"
::ess::button_init 1 {} joystick 4
check "joystick bit"   [list [dict get [decl button_1] meta source] [dict get [decl button_1] meta bit]] \
    {joystick 4}
::ess::button_init 2 {} box {office 14}
check "box DI line"    [list [dict get [decl button_2] meta source] [dict get [decl button_2] meta dpoint]] \
    {box_di extio/office/state/di/14}
::ess::button_init 3 17                     ;# no GPIO here: simulation mode
check "GPIO unavailable: declared, source none" [dict get [decl button_3] meta source] none

# --- what file_open records ---------------------------------------------
puts "\nthe logger rules for discrete inputs:"
::ess::joystick_init {} box {* joystick}
set ::DP(ess/joystick/dir) -1
set ::LOGGED {}
::ess::input_log_matches /tmp/f.ess
proc logged { dp } { lsearch -inline -index 0 $::LOGGED $dp }
check "ess/joystick/dir: whole file, unbuffered" [logged ess/joystick/dir] {ess/joystick/dir 0 0 1}
check "ess/joystick/response: whole file"        [logged ess/joystick/response] {ess/joystick/response 0 0 1}
check "ess/button/2: whole file"                 [logged ess/button/2] {ess/button/2 0 0 1}
set key [dict get $::DP(ess/inputs/recorded) inputs]
check "the key lists joystick and the buttons"  \
    [lsort [dict keys $key]] {button_1 button_2 button_3 joystick}

::ess::button_deinit
::ess::joystick_deinit
check "all retracted"                           [dict keys [::ess::input_declared]] {}

puts ""
if { $::FAIL } { puts "FAILED" ; exit 1 } else { puts "all checks passed ($::N)" }
