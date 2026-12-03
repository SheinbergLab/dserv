#
# test_ess_configs_current.tcl
#
#  A config is a starting point the operator then tunes -- live params above
#  all. Those changes used to die with the session: nothing said the setup no
#  longer matched its config, and nothing could write it back short of
#  retyping each value in Edit (which only ever showed the keys the config
#  already stored, so a live param added to a protocol after its configs
#  were saved could never be stored in them at all).
#
#  Covered here:
#    - drift is judged against the stored value for a stored param, and
#      against the post-load value for one the config does not store;
#    - 8 and 8.0 are the same setting;
#    - update_from_current writes params + variant args into the config,
#      leaves description/tags/template/subject alone, refuses another
#      variant, and leaves the setup undrifted;
#    - an Edit of the loaded config shows up as drift.
#
#  A UNIT test: the real procs are pulled from lib/ess_configs-1.0.tm and run
#  under plain tclsh against an in-memory sqlite db, with the datapoint
#  layer and dserv's json builtins stubbed.
#
#  Run as: tclsh tests/test_ess_configs_current.tcl   (or: ctest -R ess_configs_current)
#

package require sqlite3
package require yajltcl

set ::REPO [file normalize [file join [file dirname [info script]] ..]]

array set ::DP {}
proc dservSet { name val } { set ::DP($name) $val }
proc dservGet { name } { if {[info exists ::DP($name)]} { return $::DP($name) }; return "" }
proc dservExists { name } { info exists ::DP($name) }
# the async load hands off to ESS; record what it would have sent
proc sendNoReply { interp script } { lappend ::SENT "$interp $script" }

# dserv's builtins; flat dicts are all configs store in these columns
proc dict_to_json { d } {
    set o [yajl create #auto]
    $o map_open
    dict for {k v} $d {
        $o string $k
        if {[string is double -strict $v]} { $o number $v } else { $o string $v }
    }
    $o map_close
    set r [$o get]
    $o delete
    return $r
}
proc json_to_dict { j } { return [::yajl::json2dict $j] }

proc readfile { rel } {
    set fh [open [file join $::REPO {*}$rel]]
    set s [read $fh]
    close $fh
    return $s
}
set ::src     [readfile {lib ess_configs-1.0.tm}]
set ::ess_src [readfile {lib ess-2.0.tm}]
proc pull { name {ns ::ess::configs} {src ::src} } {
    set text [set $src]
    set start [string first "\n    proc $name " $text]
    if { $start < 0 } { puts "FAIL: could not find $name"; exit 1 }
    set end [string first "\n    \}\n" $text $start]
    namespace eval $ns [string range $text [expr {$start + 1}] [expr {$end + 6}]]
}

namespace eval ess::configs {
    variable SCHEMA_VERSION 3
    variable loading 0
    variable active_project ""
    variable current_id ""
    variable current_baseline {}
    variable logged {}
    proc log { level msg } { lappend ::ess::configs::logged "$level $msg" }
    proc mark_modified {{project ""}} {}
    proc publish_configs {} {}
    proc schema_version {} { return 3 }
}
sqlite3 configdb :memory:

foreach p {init_schema project_get_id get update values_equal mark_current
           clear_current current_modified publish_current_modified
           tags_to_json current_variant_args update_from_current
           schema_store schema_get detail_json schema_to_yajl
           bulk_json set_param_bulk load_blocker load load_failed load_clear
           list} {
    pull $p
}
namespace eval ess { variable param_types { ANY 0 TIME 1 VARIABLE 2 SUBJECT 3 STORAGE 4 STIM 5 } }
foreach p {variant_param_defaults param_schema} { pull $p ::ess ::ess_src }
ess::configs::init_schema

set FAIL 0
proc check { label got want } {
    if { $got eq $want } { puts "  ok   $label" } else {
        puts "  FAIL $label: got '$got' want '$want'"; set ::FAIL 1
    }
}
proc modified {} { return [::yajl::json2dict $::DP(configs/current_modified)] }

# a project and a config saved before the protocol grew `stick_show`
configdb eval {
    INSERT INTO projects (name) VALUES ('lab');
    INSERT INTO configs (project_id, name, description, system, protocol, variant,
                         subject, variant_args, params, tags, file_template)
    VALUES (1, 'forage1', 'keep me', 'joystick', 'forage', 'default', 'sally',
            '{"n_rep":4}', '{"cursor_rate":8,"juice_ml":0.5}', '["sally"]',
            '{subject}_{date}');
}
set ::ess::configs::active_project lab

# ESS right after loading forage1: the stored values, plus the live param
# the config predates at its variant default
set ::DP(ess/system)   joystick
set ::DP(ess/protocol) forage
set ::DP(ess/variant)  default
set ::DP(ess/params)   {cursor_rate 8.0 juice_ml 0.5 stick_show 0}
set ::DP(ess/variant_info) {loader_arg_names {n_rep} loader_args {4}}

puts "\nloading a config marks it current, undrifted:"
ess::configs::mark_current 1 forage1 lab
check "configs/current names it" [dict get [json_to_dict $::DP(configs/current)] name] forage1
check "8 and 8.0 agree"           [modified] {}

puts "\ntwiddling params is drift:"
set ::DP(ess/params) {cursor_rate 12.0 juice_ml 0.5 stick_show 0}
ess::configs::publish_current_modified
check "a stored live param"       [modified] {cursor_rate}
set ::DP(ess/params) {cursor_rate 12.0 juice_ml 0.5 stick_show 1}
ess::configs::publish_current_modified
check "an unstored one too"       [modified] {cursor_rate stick_show}

puts "\nmid-load churn is not reported:"
set ::ess::configs::loading 1
set ::DP(configs/current_modified) unchanged
ess::configs::publish_current_modified
check "nothing published"         $::DP(configs/current_modified) unchanged
set ::ess::configs::loading 0

puts "\nupdate_from_current refuses another variant:"
set ::DP(ess/variant) other
check "refused" [catch {ess::configs::update_from_current forage1} err] 1
check "and says why" $err "Config forage1 is for joystick/forage/default, but joystick/forage/other is loaded"
set ::DP(ess/variant) default

puts "\nupdate_from_current stores the setup and keeps the rest:"
set ::DP(ess/variant_info) {loader_arg_names {n_rep} loader_args {6}}
ess::configs::update_from_current forage1
set cfg [ess::configs::get forage1]
set p [dict get $cfg params]
check "cursor_rate stored"         [expr {[dict get $p cursor_rate] == 12}] 1
check "stick_show now stored"      [dict get $p stick_show] 1
check "variant args stored"        [dict get $cfg variant_args n_rep] 6
check "description kept"           [dict get $cfg description] {keep me}
check "subject kept"               [dict get $cfg subject] sally
check "file template kept"         [dict get $cfg file_template] {{subject}_{date}}
check "tags kept"                  [dict get $cfg tags] sally
check "no longer drifted"          [modified] {}

puts "\nEditing the loaded config is drift too:"
ess::configs::update forage1 -params {cursor_rate 10 juice_ml 0.5 stick_show 1}
check "the edited param"           [modified] {cursor_rate}

puts "\nrenaming the loaded config follows into configs/current:"
ess::configs::update forage1 -name forage1b
check "new name"                   [dict get [json_to_dict $::DP(configs/current)] name] forage1b
ess::configs::update forage1b -name forage1
check "and back"                   [dict get [json_to_dict $::DP(configs/current)] name] forage1

puts "\na manual load clears it:"
ess::configs::clear_current
check "no current"                 $::DP(configs/current) {}
check "no drift"                   [ess::configs::current_modified] {}

puts "\nparam_schema: defaults are declared < params_defaults < variant params:"
# a stand-in system object: forage as declared, after an operator has
# twiddled cursor_rate (which must NOT leak into the defaults)
# protocol files are sourced inside ::ess, so that is where this lives
namespace eval ::ess::joystick::forage {
    variable params_defaults { juice_ml 0.4 feedback_time {900} }
}
proc fakesys { method args } {
    switch -- $method {
        get_default_param_vals { return {juice_ml 0.3 cursor_rate 8.0 cursor_mode dpad feedback_time 800 stick_show 0} }
        get_variants { return {default {params {cursor_mode {astick} juice_ml 0.5}} plain {}} }
        get_params {
            return {juice_ml {0.5 2 float 0} cursor_rate {12.0 2 float 1 {::x}}
                    cursor_mode {astick 2 {dpad astick} 1} feedback_time {900 1 int 0}
                    stick_show {0 2 bool 1}}
        }
    }
}
set sch [ess::param_schema fakesys joystick forage default]
set sp [dict get $sch params]
check "declared value"           [dict get $sp stick_show default] 0
check "params_defaults on top"   [dict get $sp feedback_time default] 900
check "variant params on top"    [dict get $sp juice_ml default] 0.5
check "operator value excluded"  [dict get $sp cursor_rate default] 8.0
check "choice list is the type"  [dict get $sp cursor_mode type] {dpad astick}
check "kind named"               [dict get $sp feedback_time kind] time
check "live flag"                [dict get $sp cursor_rate live] 1
check "another variant"          [dict get [ess::variant_param_defaults fakesys joystick forage plain] juice_ml] 0.4

puts "\nschema cache:"
check "stored"                   [ess::configs::schema_store $sch] 1
check "junk refused"             [ess::configs::schema_store {not a schema}] 0
check "exact variant"            [dict get [ess::configs::schema_get joystick forage default] exact] 1
set sib [ess::configs::schema_get joystick forage other]
check "sibling borrowed"         [dict get $sib exact] 0
check "with its params"          [dict get $sib params stick_show live] 1
check "unknown protocol"         [ess::configs::schema_get joystick targets default] {}

puts "\ndetail_json:"
configdb eval { UPDATE configs SET variant = 'default' WHERE name = 'forage1' }
set dj [::yajl::json2dict [ess::configs::detail_json forage1]]
check "name"                     [dict get $dj name] forage1
check "project"                  [dict get $dj project] lab
check "stored params"            [dict get $dj params cursor_rate] 10
check "schema attached"          [dict get $dj schema exact] true
check "schema default"           [dict get $dj schema params feedback_time default] 900
check "choices survive JSON"     [dict get $dj schema params cursor_mode type] {dpad astick}
configdb eval { UPDATE configs SET protocol = 'nowhere' WHERE name = 'forage1' }
check "no schema -> null"        [string match {*"schema":null*} [ess::configs::detail_json forage1]] 1
check "unknown config errors"    [catch {ess::configs::detail_json nope}] 1

puts "\nbulk: one param across several configs:"
configdb eval {
    UPDATE configs SET protocol = 'forage' WHERE name = 'forage1';
    INSERT INTO configs (project_id, name, system, protocol, variant, params)
    VALUES (1, 'forage2', 'joystick', 'forage', 'default', '{"juice_ml":0.4}'),
           (1, 'forage3', 'joystick', 'forage', 'plain',   '{"juice_ml":0.4,"stick_show":1}');
}
proc stored { n } { return [dict get [ess::configs::get $n] params] }
set bj [::yajl::json2dict [ess::configs::bulk_json {forage2 forage3 nope}]]
check "preview: unknown left out"  [llength [dict get $bj configs]] 2
check "preview: per-variant schema" [lsort [dict keys [dict get $bj schemas]]] \
    {joystick/forage/default joystick/forage/plain}
check "preview: sibling borrowed"  [dict get $bj schemas joystick/forage/plain exact] false
set bj1 [::yajl::json2dict [ess::configs::bulk_json {forage1}]]
check "carries variant args"       [dict get [lindex [dict get $bj1 configs] 0] variant_args n_rep] 6
check "carries subject"            [dict get [lindex [dict get $bj1 configs] 0] subject] sally

check "unknown name fails all"     [catch {ess::configs::set_param_bulk {forage2 nope} stick_show 1}] 1
check "...and changed nothing"     [dict exists [stored forage2] stick_show] 0
check "empty value refused"        [catch {ess::configs::set_param_bulk {forage2} stick_show ""}] 1

set ::DP(configs/current_modified) untouched
check "set: counts real changes"   [ess::configs::set_param_bulk {forage2 forage3} stick_show 1] 1
check "set: stored"                [dict get [stored forage2] stick_show] 1
check "set: rest kept"             [dict get [stored forage2] juice_ml] 0.4
check "republished drift"          [expr {$::DP(configs/current_modified) ne "untouched"}] 1
check "1 and 1.0 is no change"     [ess::configs::set_param_bulk {forage2 forage3} stick_show 1.0] 0
check "unset: counts"              [ess::configs::set_param_bulk {forage2 forage3} stick_show {} -unset 1] 2
check "unset: gone"                [dict exists [stored forage3] stick_show] 0
check "unset: rest kept"           [dict get [stored forage3] juice_ml] 0.4

puts "\nvalues_equal:"
check "lists of numbers"  [ess::configs::values_equal {1 0.5 0} {1.0 0.50 0}] 1
check "different words"   [ess::configs::values_equal dpad astick] 0
check "word vs number"    [ess::configs::values_equal 1 one] 0

puts "\nloads are refused while ESS runs or a data file is open:"
set ::DP(ess/status) stopped
set ::DP(ess/datafile) ""
check "idle: no blocker"           [ess::configs::load_blocker] ""
set ::DP(ess/status) running
check "running: refused"           [catch {ess::configs::load forage1} e] 1
check "...says why"                [string match "*running: stop it first*" $e] 1
check "...and sent nothing"        [info exists ::SENT] 0
check "...nor left loading set"    $::ess::configs::loading 0
set ::DP(ess/status) loading
check "ESS loading: refused"       [string match "*loading*" [ess::configs::load_blocker]] 1
set ::DP(ess/status) stopped
set ::DP(ess/datafile) /data/sally_forage_01.ess
check "file open: refused"         [catch {ess::configs::load forage1} e] 1
check "...names the file"          [string match "*sally_forage_01.ess is open: close it first*" $e] 1
check "...and sent nothing"        [info exists ::SENT] 0
set ::DP(ess/datafile) ""
check "closed: loads"              [ess::configs::load forage1] forage1
check "...handed to ESS"           [string match "ess ::ess::load_config *" [lindex $::SENT 0]] 1
check "...loading while in flight" $::ess::configs::loading 1
check "a second load waits"        [string match "*already in progress*" [ess::configs::load_blocker]] 1
ess::configs::load_failed
check "ESS failure releases it"    $::ess::configs::loading 0
check "...and loads again"         [ess::configs::load_blocker] ""
ess::configs::load_failed
check "a stray failure is a no-op" $::ess::configs::loading 0

if { $FAIL } { puts "\nSOME CHECKS FAILED"; exit 1 }
puts "\nall checks passed"
