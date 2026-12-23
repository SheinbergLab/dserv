#
# test_ess_sync_scripts_gone.tcl
#
#  What ess_sync's sync_system does with scripts the registry no longer has
#  (lib/ess_sync-1.0.tm: sync_system Step 6, _scripts_registry_gone), and
#  what the Sync dialog's push scan and the unpushed-changes badge do with
#  them afterwards (lib/ess_scripts-1.0.tm: _push_scan, _dirty_scan_system).
#
#  Sync never deletes a local script. It used to drop the base entry of a
#  deleted one, leaving an untracked copy no tool could tell from a
#  hand-made file: no warning, nothing to prune it with, and push -add
#  would send it back. It now:
#
#    moves the entry to deletedUpstream   file present (unchanged or edited)
#    drops the entry                      file gone as well
#    reports                              unchanged copies as deleted_upstream
#                                         (prunable), edited ones as
#                                         deleted_upstream_edited (kept)
#    restores the entry                   when the registry has it again
#    ignores                              files with no entry (made by hand)
#
#  and push/dirty leave deletedUpstream files alone. The same rule is
#  dservctl's planScriptsGone / `scripts prune` (tools/dservctl).
#
#  A UNIT test: plain tclsh, no server, no rig, no network. The registry
#  calls and the manifest file I/O are stubbed; the procs under test are
#  extracted from the modules as in test_ess_sync_libs_gone.tcl.
#
#  Run as: tclsh tests/test_ess_sync_scripts_gone.tcl   (or: ctest -R ess_sync_scripts_gone)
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
    variable base_manifest_schema 1
    variable current
    set current(project) ess
}
namespace eval scripts { variable retired {} }

pull $sync_src ess {sync_system _scripts_registry_gone _scripts_untracked _script_filename
    _base_entry_get _base_entry_set _base_entry_unset _base_decide
    _base_mark_deleted_upstream _base_restore_upstream _base_deleted_upstream
    _base_manifest_to_json _base_entries_json _json_str}
pull $scripts_src scripts {_retired_match _retired_verdict _push_scan _manifest_find_system _manifest_scripts_of
    _relkey _scan_local _derive_proto_type _registry_takes _dirty_scan_system _lib_closure
    _lib_files_by_name _resolve_lib _scan_requires}

# ---- stubs ------------------------------------------------------------

# The system manifest lives in memory.
proc ::ess::_base_manifest_path { project system } { return MANIFEST }
proc ::ess::_base_manifest_read { path } { return $::MANIFEST }
proc ::ess::_base_manifest_write { path m } { set ::MANIFEST $m }
proc ::ess::_require_system_workgroup { args } {}
proc ::ess::_sync_displace_file { args } {}
proc ::ess::_install_viewers { system } {}
proc ::ess::_publish_sync_displaced {} {}

# The sync endpoint. ::REG is relkey -> content for what the registry has.
# Like the server, it answers the checksums sent: a sent key the registry
# lacks is "extra"; a registry script not sent, or sent with a different
# checksum, is "stale" (with content). Every key sent is "<proto>/<type>".
proc ::ess::dict_to_json { d args } { return $d }
proc dict_to_json { d args } { return $d }
proc https_post { url body } {
    set sent [dict get $body checksums]
    set stale {}; set extra {}; set unchanged 0
    dict for {relkey content} $::REG {
        lassign [::scripts::_derive_proto_type sys $relkey] proto stype
        set key [expr {$proto eq "" ? "_system/$stype" : "$proto/$stype"}]
        set cs [::sha256s $content]
        if {[dict exists $sent $key] && [dict get $sent $key] eq $cs} {
            incr unchanged
        } else {
            set parts [file split $relkey]
            lappend stale [dict create \
                protocol [expr {[llength $parts] == 2 ? [lindex $parts 0] : ""}] \
                filename [lindex $parts end] content $content checksum $cs]
        }
        dict set seen $key 1
    }
    dict for {key cs} $sent {
        if {![info exists seen] || ![dict exists $seen $key]} { lappend extra $key }
    }
    return [dict create unchanged $unchanged stale $stale extra $extra]
}
proc json_type { response field } {
    return [expr {[llength [dict get $response $field]] ? "array" : "null"}]
}
proc json_get { response path } {
    set parts [split $path .]
    set v [dict get $response [lindex $parts 0]]
    if {[llength $parts] == 1} { return $v }
    set i [lindex $parts 1]
    if {$i >= [llength $v]} { return "" }
    set v [lindex $v $i]
    if {[llength $parts] == 2} { return $v }
    return [dict get $v [lindex $parts 2]]
}

# The scripts subprocess's registry manifest for the push scan.
proc ::scripts::_manifest_fetch { {version main} {force 0} } {
    set scripts {}
    dict for {relkey content} $::REG {
        set parts [file split $relkey]
        lassign [::scripts::_derive_proto_type sys $relkey] proto stype
        lappend scripts [dict create protocol $proto type $stype \
            filename [lindex $parts end] checksum [::sha256s $content]]
    }
    return [dict create libs {} systemScripts $::SYSTEM_SCRIPTS \
        systems [list [dict create system sys scripts $scripts]]]
}
# what the registry's manifest says of itself: can it store a system-level
# script of any type under its own name?
set ::SYSTEM_SCRIPTS true

proc sha256 { opt path } { lindex [exec shasum -a 256 $path] 0 }
proc ::sha256s { s } {
    set f [file join $::ROOT .tmp_sha]
    set fh [open $f w]; puts -nonewline $fh $s; close $fh
    return [sha256 -file $f]
}
proc mkdir_matching_owner { d } { file mkdir $d }
proc fix_file_ownership { f } {}
set ::LOG {}
proc ess_info    { msg {cat {}} } { lappend ::LOG [list info $msg] }
proc ess_warning { msg {cat {}} } { lappend ::LOG [list warning $msg] }
proc ess_error   { msg {cat {}} } { lappend ::LOG [list error $msg] }
foreach p {ess_info ess_warning ess_error} {
    interp alias {} ::ess::$p {} ::$p
}

set FAIL 0
proc ok   { label } { puts "  ok   $label" }
proc fail { label } { puts "  FAIL $label"; set ::FAIL 1 }
proc check { label cond } {
    if { [uplevel 1 [list expr $cond]] } { ok $label } else { fail $label }
}

# ---- fixture ----------------------------------------------------------
#
#   sys.tcl          synced, still in the registry
#   p/p.tcl          synced, still in the registry
#   p/p_loaders.tcl  synced, deleted, unchanged (canonical: sent, comes back extra) -> prune
#   p/p_bank.tcl     synced, deleted, unchanged (non-canonical: never sent)        -> prune
#   p/p_stim.tcl     synced, deleted, edited                                       -> kept
#   p/p_variants.tcl no base entry (made by hand)                                  -> ignored
#   p/p_extract.tcl  base entry only; file gone everywhere                         -> dropped

set ROOT [file join [pwd] .test_scriptsgone_[pid]]
file delete -force $ROOT
set SYS [file join $ROOT ess sys]
file mkdir [file join $SYS p]
set ess::system_path $ROOT

proc put { relkey content } {
    set f [file join $::SYS $relkey]
    set fh [open $f w]; puts -nonewline $fh $content; close $fh
}
put sys.tcl          sys
put p/p.tcl          p
put p/p_loaders.tcl  loaders
put p/p_bank.tcl     bank
put p/p_stim.tcl     "stim edited here"
put p/p_variants.tcl mine

proc entry { content } { dict create checksum [::sha256s $content] version main }
set ::MANIFEST [dict create schemaVersion 1 workgroup wg defaultVersion main \
    entries [dict create \
        sys.tcl          [entry sys] \
        p/p.tcl          [entry p] \
        p/p_loaders.tcl  [entry loaders] \
        p/p_bank.tcl     [entry bank] \
        p/p_stim.tcl     [entry stim] \
        p/p_extract.tcl  [entry extract]]]

set ::REG [dict create sys.tcl sys p/p.tcl p]

# ---- the classification on its own -------------------------------------

set gone [ess::_scripts_registry_gone $SYS $::MANIFEST [dict create sys.tcl 1 p/p.tcl 1]]
check "_scripts_registry_gone: prune = the unchanged synced copies" \
    {[dict get $gone prune] eq {p/p_bank.tcl p/p_loaders.tcl}}
check "_scripts_registry_gone: edited = the edited synced copy" \
    {[dict get $gone edited] eq {p/p_stim.tcl}}
check "_scripts_registry_gone: vanished = entry with no file" \
    {[dict get $gone vanished] eq {p/p_extract.tcl}}
set m2 $::MANIFEST
dict set m2 entries ../escape.tcl [entry x]
set gone [ess::_scripts_registry_gone $SYS $m2 [dict create sys.tcl 1]]
check "_scripts_registry_gone: a key leaving the system dir is never considered" \
    {[lsearch -glob [concat {*}[dict values $gone]] *escape*] < 0}

# ---- sync_system end to end, twice (the second must be stable) ---------

foreach pass {1 2} {
    set ::LOG {}
    set res [ess::sync_system sys]
    set entries [dict get $::MANIFEST entries]
    set du [expr {[dict exists $::MANIFEST deletedUpstream] ? [dict get $::MANIFEST deletedUpstream] : {}}]

    check "pass $pass: sync reports the prunable scripts" \
        {[dict get $res deleted_upstream] eq {p/p_bank.tcl p/p_loaders.tcl}}
    check "pass $pass: sync reports the edited script" \
        {[dict get $res deleted_upstream_edited] eq {p/p_stim.tcl}}
    check "pass $pass: deleted copies on disk are recorded as deleted upstream" \
        {[dict exists $du p/p_loaders.tcl] && [dict exists $du p/p_bank.tcl] && [dict exists $du p/p_stim.tcl]}
    check "pass $pass: ...and are no longer live entries" \
        {![dict exists $entries p/p_loaders.tcl] && ![dict exists $entries p/p_bank.tcl] && ![dict exists $entries p/p_stim.tcl]}
    check "pass $pass: the recorded checksum is the synced one" \
        {[dict get $du p/p_bank.tcl checksum] eq [::sha256s bank]}
    check "pass $pass: the entry whose file is gone is dropped" \
        {![dict exists $entries p/p_extract.tcl] && ![dict exists $du p/p_extract.tcl]}
    check "pass $pass: scripts still in the registry keep their entries" \
        {[dict exists $entries sys.tcl] && [dict exists $entries p/p.tcl]}
    check "pass $pass: nothing is recorded for a hand-made file" \
        {![dict exists $entries p/p_variants.tcl] && ![dict exists $du p/p_variants.tcl]}
    check "pass $pass: sync touches no files" \
        {[llength [glob -directory [file join $SYS p] *.tcl]] == 5}
    check "pass $pass: sync warns, naming scripts prune" \
        {[llength [lsearch -all -glob $::LOG {warning *p/p_bank.tcl*scripts prune sys*}]] == 1}
    check "pass $pass: callers' keys are unchanged" \
        {[dict get $res pulled] == 0 && [dict get $res errors] eq {}}
    check "pass $pass: the record-less file is reported as untracked" \
        {[dict get $res untracked] eq {p/p_variants.tcl}}
    check "pass $pass: ...with a warning naming --known" \
        {[llength [lsearch -all -glob $::LOG {warning *p/p_variants.tcl*--known*}]] == 1}
}

# A copy orphaned by a sync from before deletedUpstream: no record at all.
# Reported, never touched; a non-protocol dir is never looked at.
put p/p_orphan_worldbank.tcl bank
file mkdir [file join $SYS helpers]
set fh [open [file join $SYS helpers loose.tcl] w]; puts -nonewline $fh x; close $fh
set res [ess::sync_system sys]
check "an orphaned copy (no record) is reported as untracked" \
    {[dict get $res untracked] eq {p/p_orphan_worldbank.tcl p/p_variants.tcl}}
check "...and left on disk with no record invented" \
    {[file exists [file join $SYS p p_orphan_worldbank.tcl]] &&
     ![dict exists $::MANIFEST entries p/p_orphan_worldbank.tcl] &&
     ![dict exists $::MANIFEST deletedUpstream p/p_orphan_worldbank.tcl]}
file delete [file join $SYS p p_orphan_worldbank.tcl]
file delete -force [file join $SYS helpers]

# ---- the manifest on disk ----------------------------------------------

proc json_ok { json } {
    set f [file join $::ROOT .tmp.json]
    set fh [open $f w]; puts -nonewline $fh $json; close $fh
    return [expr {![catch {exec python3 -c "import json,sys; json.load(open(sys.argv\[1\]))" $f}]}]
}
set json [ess::_base_manifest_to_json $::MANIFEST]
check "the manifest with deletedUpstream is valid JSON" {[json_ok $json]}
check "deletedUpstream is written" \
    {[string match {*"deletedUpstream":\{*"p/p_bank.tcl":\{"checksum":*} $json]}
set plain [dict create schemaVersion 1 workgroup wg defaultVersion main \
    entries [dict create a.tcl [entry a]] deletedUpstream {}]
set json [ess::_base_manifest_to_json $plain]
check "a manifest without deletions is valid JSON" {[json_ok $json]}
check "an empty deletedUpstream is not written" {[string first deletedUpstream $json] < 0}

# ---- the push scan and the badge ---------------------------------------

set p [scripts::_push_scan sys]
set newkeys {}
foreach e [dict get $p new] { lappend newkeys [dict get $e relkey] }
check "push scan does not offer deleted-upstream copies" \
    {[lsearch -glob $newkeys p/p_loaders.tcl] < 0 && [lsearch $newkeys p/p_stim.tcl] < 0 && [lsearch $newkeys p/p_bank.tcl] < 0}
check "push scan reports them as deleted upstream" \
    {[lsort [dict get $p deleted_upstream]] eq {p/p_bank.tcl p/p_loaders.tcl p/p_stim.tcl}}
check "push scan still offers the hand-made file" {[lsearch $newkeys p/p_variants.tcl] >= 0}

set files {}
scripts::_dirty_scan_system sys files
check "the badge does not count deleted-upstream copies as new" \
    {[lsearch -glob $files *p_loaders*] < 0 && [lsearch -glob $files *p_stim*] < 0}
check "the badge still counts the hand-made file" {[lsearch -glob $files {sys/p/p_variants.tcl (new)}] >= 0}

# A tree not synced since the delete: live entries the registry lacks are
# held back too.
set saved $::MANIFEST
dict set ::MANIFEST entries p/p_loaders.tcl [entry loaders]
dict unset ::MANIFEST deletedUpstream p/p_loaders.tcl
set p [scripts::_push_scan sys]
check "push scan holds back a live entry the registry no longer has" \
    {[lsearch [dict get $p deleted_upstream] p/p_loaders.tcl] >= 0}
set ::MANIFEST $saved

# ---- the registry has it again -----------------------------------------

dict set ::REG p/p_loaders.tcl loaders
set res [ess::sync_system sys]
check "a re-added script gets its live entry back" \
    {[dict get $::MANIFEST entries p/p_loaders.tcl checksum] eq [::sha256s loaders]}
check "...and is no longer recorded as deleted upstream" \
    {![dict exists $::MANIFEST deletedUpstream p/p_loaders.tcl]}
check "...and is not reported" {[lsearch [dict get $res deleted_upstream] p/p_loaders.tcl] < 0}

# Re-added with new content: the record is the ancestor, so the stale
# local copy is a plain pull, not a cold displace.
dict set ::REG p/p_bank.tcl "bank v2"
set res [ess::sync_system sys]
set fh [open [file join $SYS p p_bank.tcl]]; set got [read $fh]; close $fh
check "a re-added script with new content is pulled over the unchanged copy" \
    {$got eq "bank v2" && [dict get $res pulled] == 1}
check "...with the registry checksum as its base" \
    {[dict get $::MANIFEST entries p/p_bank.tcl checksum] eq [::sha256s "bank v2"]}

# ---- names -------------------------------------------------------------

# A system-level file is a script of its own only as <system>_<type>.tcl;
# anything else must not reach the registry, which would file it under
# another script's name (sys.tcl, for a system-level one).
foreach f {sys_hits.bank.tcl other.bank.tcl p/p_std.bank.tcl p/stray.tcl} {
    set fh [open [file join $SYS $f] w]; puts $fh "# $f"; close $fh
}
proc pushable {} {
    set out {}
    foreach e [dict get [scripts::_push_scan sys] new] {
        if {[dict get $e canonical]} { lappend out [dict get $e relkey] }
    }
    return $out
}
set names [pushable]
check "build scripts named for their system or protocol can be pushed" \
    {"sys_hits.bank.tcl" in $names && "p/p_std.bank.tcl" in $names}
check "files named otherwise cannot" \
    {"other.bank.tcl" ni $names && "p/stray.tcl" ni $names}
foreach v {false {}} {
    set ::SYSTEM_SCRIPTS $v
    set names [pushable]
    check "an older registry gets no system-level build script ('$v')" \
        {"sys_hits.bank.tcl" ni $names && "p/p_std.bank.tcl" in $names}
}
set ::SYSTEM_SCRIPTS true

# An empty registry answer must never act on anything.
set before $::MANIFEST
set ::REG {}
file delete [file join $SYS sys.tcl] [file join $SYS p p.tcl] \
    [file join $SYS p p_loaders.tcl] [file join $SYS p p_bank.tcl]
set res [ess::sync_system sys]
check "an empty registry set changes no records" {$::MANIFEST eq $before}

file delete -force $ROOT

if { $FAIL } { puts "\nFAILURES"; exit 1 }
puts "\nall checks passed"
