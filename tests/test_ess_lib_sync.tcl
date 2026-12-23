#
# test_ess_lib_sync.tcl
#
#  Pushing or pulling ONE shared lib from the Sync dialog, for a fix that
#  lives only in a .tm (no script edit):
#
#    ess::sync_lib            lib/ess_sync-1.0.tm      one-lib pull
#    scripts::lib_pull        lib/ess_scripts-1.0.tm   its subprocess command
#    scripts::lib_push        lib/ess_scripts-1.0.tm   one-lib push
#    scripts::_lib_push_check lib/ess_scripts-1.0.tm   the overwrite guard
#
#  Both go over the registry endpoints `dservctl libs` and sync_libs use
#  (GET/PUT /api/v1/ess/lib/<wg>/<name>/<version>). The registry's lib PUT
#  has no expectedChecksum, so the push guard is client-side, from the
#  3-way decision against this rig's lib base manifest:
#
#    keep_local  (edited here, registry unchanged)   push
#    new         (not on the registry)                push
#    cold        (no base recorded)                   push only with -force 1
#    pull        (stale here, registry moved)         refused: pull instead
#    conflict    (both moved)                         refused: pull first
#    unchanged                                         refused: nothing to do
#
#  and the pull follows sync_libs: keep_local is refused (nothing to pull),
#  conflict/cold displace the local copy before overwriting.
#
#  sync_libs now shares its fetch-and-write step (_lib_fetch_write) with
#  sync_lib; the last section checks a whole-lib sync still pulls.
#
#  A UNIT test: plain tclsh, no server, no rig, no network. Registry HTTP,
#  JSON, manifest file I/O and datapoint publication are stubbed; the procs
#  under test are extracted from the modules as in test_ess_sync_libs_gone.
#
#  Run as: tclsh tests/test_ess_lib_sync.tcl   (or: ctest -R ess_lib_sync)
#

set ::REPO [file normalize [file join [file dirname [info script]] ..]]

proc slurp { path } {
    set fh [open $path]
    set s [read $fh]
    close $fh
    return $s
}
set sync_src    [slurp [file join $::REPO lib ess_sync-1.0.tm]]
set scripts_src [slurp [file join $::REPO lib ess_scripts-1.0.tm]]

# Same linear extraction as test_ess_binds -- see there for why not a regex.
proc extract_proc { src name } {
    set start [string first "\n    proc $name " $src]
    if { $start < 0 } { return "" }
    set end [string first "\n    \}\n" $src $start]
    if { $end < 0 } { return "" }
    set nl   [string first "\n" $src [expr {$start + 1}]]
    set head [string trimright [string range $src [expr {$start + 1}] \
                                    [expr {$nl - 1}]] " \{"]
    set body [string range $src [expr {$nl + 1}] [expr {$end - 1}]]
    return [list [lindex $head 2] $body]
}
proc pull { src ns names } {
    foreach p $names {
        set got [extract_proc $src $p]
        if { $got eq "" } { puts "FAIL: could not extract proc $p"; exit 1 }
        proc ::${ns}::$p [lindex $got 0] [lindex $got 1]
    }
}

namespace eval ess {
    variable system_path {}
    variable registry_url https://registry.test
    variable registry_workgroup wg
    variable current
    set current(project) ess
}
namespace eval scripts {
    variable state idle
    variable retired {}
}

pull $sync_src ess {sync_lib sync_libs _lib_fetch_write _lib_registry_gone
    commit_lib _base_lib_advance _base_entry_get _base_entry_set
    _base_entry_unset _base_decide _base_deleted_upstream}
pull $scripts_src scripts {_retired_match _retired_verdict _valid_lib_name _lib_push_check lib_push lib_pull
    _manifest_libs _push_scan _push_engine _manifest_find_system
    _manifest_scripts_of _relkey _scan_local _lib_closure _lib_files_by_name
    _resolve_lib _scan_requires _lib_local_status _derive_proto_type _registry_takes}

# ---- stubs ------------------------------------------------------------

# Lib base manifest in memory.
proc ::ess::_base_lib_manifest_path { project } { return MANIFEST }
proc ::ess::_base_manifest_read { path } { return $::MANIFEST }
proc ::ess::_base_manifest_write { path m } { set ::MANIFEST $m }
proc ::ess::_manifest_workgroup { path } { return "" }
proc ::ess::_refuse_foreign_tree { args } {}
set ::DISPLACED {}
proc ::ess::_sync_displace_file { local_file relpath } {
    lappend ::DISPLACED $relpath
}
proc ::ess::_get_user_role { user } {
    expr {$user eq "vic" ? "viewer" : "editor"}
}

# The registry: ::REG_LIBS is the lib list (filename checksum name
# version), ::REG_CONTENT name -> content. https_get returns the URL so
# json_to_dict can answer by route; PUTs are recorded in ::PUTS.
set ::GETS {}
proc https_get { url } { lappend ::GETS $url; return $url }
set ::PUTS {}
proc https_put { url body } {
    lappend ::PUTS [list $url $body]
    return "{}"
}
proc dict_to_json { d } { return $d }
proc json_to_dict { raw } {
    if { [string match */api/v1/ess/libs?* $raw] } {
        return [dict create libs $::REG_LIBS]
    }
    if { [regexp {/api/v1/ess/lib/[^/]+/([^/]+)/([^/]+)$} $raw -> name ver] } {
        return [dict create content [dict get $::REG_CONTENT $name] \
                    name $name version $ver]
    }
    error "unexpected json_to_dict: $raw"
}

# The scripts subprocess around the commands under test.
proc ::scripts::_require_registry {} {}
set ::REG_SYSTEMS {}
proc ::scripts::_manifest_fetch { {version main} {force 0} } {
    lappend ::FETCHES $force
    return [dict create libs $::REG_LIBS systems $::REG_SYSTEMS]
}
proc ::ess::_base_manifest_path { project system } { return SYSMANIFEST }
proc ::scripts::_manifest_invalidate {} {}
proc ::scripts::_set_state { s op } { set ::scripts::state $s }
proc ::scripts::dirty {} {}
set ::RUNNING 0
proc ::scripts::_ess_running {} { return $::RUNNING }
proc ::scripts::_publish_result { dpname d } {
    set ::PUBLISHED($dpname) $d
    return $d
}
proc dservExists { name } { return 0 }

proc sha256 { opt path } { lindex [exec shasum -a 256 $path] 0 }
proc mkdir_matching_owner { d } { file mkdir $d }
proc fix_file_ownership { f } {}
set ::LOG {}
proc ess_info    { msg {cat {}} } { lappend ::LOG [list info $msg] }
proc ess_warning { msg {cat {}} } { lappend ::LOG [list warning $msg] }
proc ess_error   { msg {cat {}} } { lappend ::LOG [list error $msg] }
proc ess_debug   { msg {cat {}} } {}

set FAIL 0
proc ok   { label } { puts "  ok   $label" }
proc fail { label } { puts "  FAIL $label"; set ::FAIL 1 }
proc check { label cond } {
    if { [uplevel 1 [list expr $cond]] } { ok $label } else { fail $label }
}
# Run script; pass when it errors with a message matching pattern.
proc refused { label script pattern } {
    if { [catch {uplevel 1 $script} err] && [string match $pattern $err] } {
        ok $label
    } else {
        fail "$label (got: $err)"
    }
}

# ---- fixture ----------------------------------------------------------

set ROOT [file join [pwd] .test_libsync_[pid]]
file delete -force $ROOT
set LIB [file join $ROOT ess lib]
file mkdir $LIB
set ess::system_path $ROOT

proc put { name content } {
    set f [open [file join $::LIB $name] w]
    puts -nonewline $f $content
    close $f
    return [sha256 -file [file join $::LIB $name]]
}
proc cs_of { content } {
    set tmp [file join $::ROOT .cs]
    set f [open $tmp w]; puts -nonewline $f $content; close $f
    set c [sha256 -file $tmp]
    file delete $tmp
    return $c
}
proc read_lib { name } { slurp [file join $::LIB $name] }
proc base_of { name } { ess::_base_entry_get $::MANIFEST $name }
proc reglib { filename content } {
    regexp {^(.+)-([0-9.]+)\.tm$} $filename -> name version
    dict set ::REG_CONTENT $name $content
    return [dict create filename $filename checksum [cs_of $content] \
                name $name version $version]
}
proc base { args } {
    set e [dict create]
    foreach {fname content} $args {
        dict set e $fname [dict create checksum [cs_of $content] version 1.0]
    }
    set ::MANIFEST [dict create entries $e]
}

#   edited-1.0.tm    base = registry = "v1", local "v1 + fix"    keep_local
#   stale-1.0.tm     base = local = "v1", registry "v2"          pull
#   both-1.0.tm      base "v1", local "mine", registry "theirs"  conflict
#   cold-1.0.tm      no base, local "x", registry "y"            cold
#   same-1.0.tm      local = registry = base = "s"                unchanged
#   remote-1.0.tm    registry only                                pull (missing)
#   fresh-1.0.tm     local only                                   new

proc fixture {} {
    foreach f [glob -nocomplain -directory $::LIB *.tm] { file delete $f }
    set ::REG_CONTENT [dict create]
    set ::REG_LIBS [list \
        [reglib edited-1.0.tm v1] \
        [reglib stale-1.0.tm  v2] \
        [reglib both-1.0.tm   theirs] \
        [reglib cold-1.0.tm   y] \
        [reglib same-1.0.tm   s] \
        [reglib remote-1.0.tm remote]]
    put edited-1.0.tm "v1 + fix"
    put stale-1.0.tm  v1
    put both-1.0.tm   mine
    put cold-1.0.tm   x
    put same-1.0.tm   s
    put fresh-1.0.tm  brand-new
    base edited-1.0.tm v1 stale-1.0.tm v1 both-1.0.tm v1 same-1.0.tm s
    set ::DISPLACED {}
    set ::PUTS {}
    set ::GETS {}
    set ::FETCHES {}
    set ::RUNNING 0
    array unset ::PUBLISHED
    set ::scripts::state idle
}

# ---- the push guard on its own -----------------------------------------

fixture
set server [scripts::_manifest_libs [dict create libs $::REG_LIBS]]
check "guard: edited here, registry unchanged -> push" \
    {[scripts::_lib_push_check edited-1.0.tm $server 0] eq "push"}
check "guard: not on the registry -> new" \
    {[scripts::_lib_push_check fresh-1.0.tm $server 0] eq "new"}
refused "guard: registry moved, no local edit -> refused (pull instead)" \
    {scripts::_lib_push_check stale-1.0.tm $server 0} {*pull it instead*}
refused "guard: both moved -> refused (pull first)" \
    {scripts::_lib_push_check both-1.0.tm $server 0} {*pull it first*}
refused "guard: no ancestor -> refused without -force" \
    {scripts::_lib_push_check cold-1.0.tm $server 0} {*-force 1*}
check "guard: no ancestor -> push with -force" \
    {[scripts::_lib_push_check cold-1.0.tm $server 1] eq "push"}
refused "guard: identical -> refused (already in sync)" \
    {scripts::_lib_push_check same-1.0.tm $server 0} {*already in sync*}
refused "guard: missing locally -> refused" \
    {scripts::_lib_push_check remote-1.0.tm $server 0} {*not found locally*}

check "name: name-version.tm accepted" {[scripts::_valid_lib_name planko-3.0.tm]}
check "name: dotted names accepted" {[scripts::_valid_lib_name ess_sync-1.0.tm]}
check "name: path rejected" {![scripts::_valid_lib_name ../planko-3.0.tm]}
check "name: unversioned rejected" {![scripts::_valid_lib_name planko.tm]}

# ---- lib_push end to end -----------------------------------------------

fixture
set r [scripts::lib_push edited-1.0.tm -user dave -comment "fix"]
check "push: one PUT, to dservctl libs' endpoint" \
    {[llength $::PUTS] == 1 &&
     [lindex $::PUTS 0 0] eq "https://registry.test/api/v1/ess/lib/wg/edited/1.0"}
check "push: sends the local content" \
    {[dict get [lindex $::PUTS 0 1] content] eq "v1 + fix"}
check "push: sends the user" \
    {[dict get [lindex $::PUTS 0 1] updatedBy] eq "dave"}
check "push: checks against a FRESH manifest" {$::FETCHES eq {1}}
check "push: result published, pushed 1, no errors" \
    {[dict get $::PUBLISHED(push_result) op] eq "lib_push" &&
     [dict get $::PUBLISHED(push_result) filename] eq "edited-1.0.tm" &&
     [dict get $::PUBLISHED(push_result) pushed] == 1 &&
     [dict get $::PUBLISHED(push_result) errors] eq {}}
check "push: base advanced to the pushed content" \
    {[base_of edited-1.0.tm] eq [cs_of "v1 + fix"]}
check "push: state back to idle" {$::scripts::state eq "idle"}

fixture
scripts::lib_push fresh-1.0.tm -user dave
check "push new: PUT creates it" \
    {[lindex $::PUTS 0 0] eq "https://registry.test/api/v1/ess/lib/wg/fresh/1.0"}
check "push new: reported as added" \
    {[dict get $::PUBLISHED(push_result) added] == 1 &&
     [dict get $::PUBLISHED(push_result) pushed] == 0}

fixture
refused "push conflict: refused" \
    {scripts::lib_push both-1.0.tm -user dave} {*pull it first*}
check "push conflict: nothing PUT" {[llength $::PUTS] == 0}
check "push conflict: refusal still published" \
    {[llength [dict get $::PUBLISHED(push_result) errors]] == 1}
check "push conflict: state back to idle" {$::scripts::state eq "idle"}
check "push conflict: local copy untouched" {[read_lib both-1.0.tm] eq "mine"}

fixture
refused "push cold: refused without -force" \
    {scripts::lib_push cold-1.0.tm -user dave} {*no common*ancestor*}
check "push cold: nothing PUT" {[llength $::PUTS] == 0}
scripts::lib_push cold-1.0.tm -user dave -force 1
check "push cold -force 1: PUT" {[llength $::PUTS] == 1}

fixture
refused "push viewer: refused" \
    {scripts::lib_push edited-1.0.tm -user vic} {*viewer*}
check "push viewer: nothing PUT, refusal published" \
    {[llength $::PUTS] == 0 && [info exists ::PUBLISHED(push_result)]}

fixture
refused "push bad name: refused" \
    {scripts::lib_push ../x-1.0.tm -user dave} {*not a <name>-<version>.tm*}

fixture
set ::scripts::state syncing
refused "push while busy: refused" \
    {scripts::lib_push edited-1.0.tm -user dave} {*busy*}
check "push while busy: nothing PUT" {[llength $::PUTS] == 0}

# ---- sync_lib / lib_pull -----------------------------------------------

fixture
set r [ess::sync_lib stale-1.0.tm]
check "pull stale: pulled, decision pull" \
    {[dict get $r pulled] == 1 && [dict get $r decision] eq "pull"}
check "pull stale: content is the registry's" {[read_lib stale-1.0.tm] eq "v2"}
check "pull stale: base advanced" {[base_of stale-1.0.tm] eq [cs_of v2]}
check "pull stale: nothing displaced" {$::DISPLACED eq {}}
check "pull stale: fetched by name/version" \
    {[lsearch -exact $::GETS "https://registry.test/api/v1/ess/lib/wg/stale/1.0"] >= 0}
check "pull stale: other libs untouched" \
    {[read_lib edited-1.0.tm] eq "v1 + fix" && [read_lib both-1.0.tm] eq "mine"}

fixture
ess::sync_lib remote-1.0.tm
check "pull registry-only: created" {[read_lib remote-1.0.tm] eq "remote"}

fixture
set r [ess::sync_lib both-1.0.tm]
check "pull conflict: local displaced first" {$::DISPLACED eq {ess/lib/both-1.0.tm}}
check "pull conflict: registry copy written" {[read_lib both-1.0.tm] eq "theirs"}
check "pull conflict: decision reported" {[dict get $r decision] eq "conflict"}

fixture
ess::sync_lib cold-1.0.tm
check "pull cold: local displaced" {$::DISPLACED eq {ess/lib/cold-1.0.tm}}

fixture
refused "pull keep_local: refused (would only discard the edit)" \
    {ess::sync_lib edited-1.0.tm} {*nothing to pull*}
check "pull keep_local: edit kept" {[read_lib edited-1.0.tm] eq "v1 + fix"}

fixture
set ::MANIFEST [dict create entries [dict create]]
set r [ess::sync_lib same-1.0.tm]
check "pull unchanged: nothing pulled" \
    {[dict get $r pulled] == 0 && [dict get $r unchanged] == 1}
check "pull unchanged: base seeded" {[base_of same-1.0.tm] eq [cs_of s]}

fixture
refused "pull unknown: refused" {ess::sync_lib nope-1.0.tm} {*not on the registry*}
refused "pull path: refused" {ess::sync_lib ../../etc/x-1.0.tm} {*invalid lib name*}

fixture
scripts::lib_pull stale-1.0.tm
check "lib_pull: published op lib_pull, pulled 1" \
    {[dict get $::PUBLISHED(sync_result) op] eq "lib_pull" &&
     [dict get $::PUBLISHED(sync_result) filename] eq "stale-1.0.tm" &&
     [dict get $::PUBLISHED(sync_result) pulled] == 1 &&
     [dict get $::PUBLISHED(sync_result) errors] eq {}}
check "lib_pull: state back to idle" {$::scripts::state eq "idle"}

fixture
set ::RUNNING 1
refused "lib_pull while running: refused" \
    {scripts::lib_pull stale-1.0.tm} {*experiment is running*}
check "lib_pull while running: file untouched, refusal published" \
    {[read_lib stale-1.0.tm] eq "v1" &&
     [llength [dict get $::PUBLISHED(sync_result) errors]] == 1}

fixture
refused "lib_pull keep_local: refused" {scripts::lib_pull edited-1.0.tm} {*nothing to pull*}
check "lib_pull keep_local: refusal published, idle" \
    {[llength [dict get $::PUBLISHED(sync_result) errors]] == 1 &&
     $::scripts::state eq "idle"}

# ---- libs carried by a system push pass the same guard -------------------
#
# sysA is in sync with the registry and requires every lib in the fixture,
# so a system push with -include_libs 1 is a push of exactly its libs.
# Only edited (keep_local) and fresh (new) may go; stale, both and cold
# are held back with their reasons; same is unchanged and not a candidate.

fixture
set SYS [file join $ROOT ess sysA]
file mkdir $SYS
set fh [open [file join $SYS sysA.tcl] w]
foreach l {edited stale both cold same fresh} { puts $fh "package require $l" }
close $fh
set ::REG_SYSTEMS [list [dict create system sysA scripts [list [dict create \
    protocol "" type system filename sysA.tcl \
    checksum [sha256 -file [file join $SYS sysA.tcl]]]]]]

set p [scripts::_push_scan sysA main 1]
set held {}
foreach h [dict get $p libs_held] { lappend held [dict get $h filename] }
check "system push scan: carries only edited and new libs" \
    {[lsort [dict get $p libs]] eq {edited-1.0.tm fresh-1.0.tm}}
check "system push scan: holds back stale, conflict and cold" \
    {[lsort $held] eq {both-1.0.tm cold-1.0.tm stale-1.0.tm}}
check "system push scan: held libs carry the reason" \
    {[string match *pull*first* [dict get [lindex [dict get $p libs_held] \
        [lsearch -exact $held both-1.0.tm]] reason]]}

set r [scripts::_push_engine sysA dave "fix" 1 0]
set put_urls {}
foreach pu $::PUTS { lappend put_urls [lindex $pu 0] }
check "system push: PUTs only the guarded libs" \
    {[lsort $put_urls] eq [list \
        https://registry.test/api/v1/ess/lib/wg/edited/1.0 \
        https://registry.test/api/v1/ess/lib/wg/fresh/1.0]}
check "system push: lib_pushed counts them" {[dict get $r lib_pushed] == 2}
check "system push: held libs reported as errors" \
    {[llength [lsearch -all -glob [dict get $r errors] {held back:*}]] == 3}
check "system push: held libs untouched locally" \
    {[read_lib both-1.0.tm] eq "mine" && [read_lib cold-1.0.tm] eq "x"}

set ::PUTS {}
set r [scripts::_push_engine sysA dave "fix" 0 0]
check "system push without libs: no PUTs, no held errors" \
    {[llength $::PUTS] == 0 && [dict get $r errors] eq {}}
file delete -force $SYS
set ::REG_SYSTEMS {}

# ---- sync_libs still pulls through the shared helper --------------------

fixture
set r [ess::sync_libs]
check "sync_libs: pulls stale, conflict, cold and registry-only (4)" \
    {[dict get $r pulled] == 4 && [dict get $r errors] eq {}}
check "sync_libs: keeps the local-only edit" {[read_lib edited-1.0.tm] eq "v1 + fix"}
check "sync_libs: writes registry content" \
    {[read_lib stale-1.0.tm] eq "v2" && [read_lib remote-1.0.tm] eq "remote"}
check "sync_libs: displaces conflict and cold" \
    {[lsort $::DISPLACED] eq {ess/lib/both-1.0.tm ess/lib/cold-1.0.tm}}

file delete -force $ROOT

if { $FAIL } { puts "\nFAILURES"; exit 1 }
puts "\nall checks passed"
