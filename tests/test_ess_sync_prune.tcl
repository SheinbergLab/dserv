#
# test_ess_sync_prune.tcl
#
#  Files deleted from the registry that are still in a tree, as the Sync
#  dialog sees and handles them (lib/ess_scripts-1.0.tm):
#
#    _system_preview, _libs_preview   list them as gone / gone_edited, not
#                                     as extra ("new local file")
#    prune                            moves the unedited ones to .trash
#    stash                            takes an edited one, one at a time
#    _lib_push_check, _push_scan,     never send one back
#    push_file
#
#  What must hold: only a file with a sync record, unchanged since, whose
#  registry copy is gone is ever moved by prune; nothing is judged against
#  an empty registry list; nothing moves while an experiment runs, from the
#  loaded system, or from the libs that system requires.
#
#  A UNIT test: plain tclsh, no server, no rig, no network. Procs are
#  extracted from the modules as in test_ess_lib_sync; base manifests live
#  in memory, the tree is real files.
#
#  Run as: tclsh tests/test_ess_sync_prune.tcl   (or: ctest -R ess_sync_prune)
#

set ::REPO [file normalize [file join [file dirname [info script]] ..]]
proc slurp { path } { set fh [open $path]; set s [read $fh]; close $fh; return $s }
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
namespace eval ess::paths {}
namespace eval scripts { variable state idle }

pull $sync_src ess {_lib_registry_gone _scripts_registry_gone
    _base_manifest_path _base_lib_manifest_path _refuse_foreign_tree
    _base_entry_get _base_entry_unset _base_decide _base_deleted_upstream
    _script_filename}
pull $scripts_src scripts {_gone_scripts _gone_libs _system_preview
    _libs_preview _gone_now _in_use _trash_move prune stash
    _lib_push_check _push_scan push_file
    _manifest_libs _manifest_find_system _manifest_scripts_of _relkey
    _scan_local _lib_closure _lib_files_by_name _resolve_lib _scan_requires
    _lib_local_status _derive_proto_type _registry_takes _excluded}

# ---- stubs ------------------------------------------------------------

proc ::ess::_base_manifest_read { path } {
    if { [dict exists $::BASE $path] } { return [dict get $::BASE $path] }
    return [dict create entries [dict create]]
}
proc ::ess::_base_manifest_write { path m } { dict set ::BASE $path $m }
proc ::ess::_manifest_workgroup { path } { return $::TREE_WG }
proc ::ess::_get_user_role { user } { return editor }
proc ::ess::ess_info { args } {}
proc ::ess::paths::mkdir_matching_owner { d } { file mkdir $d }
proc ::scripts::_require_registry {} {}
proc ::scripts::_manifest_fetch { {version main} {force 0} } {
    lappend ::FETCHES $force
    return $::REG
}
proc ::scripts::_put_script { args } { lappend ::PUTS $args; return cs }
proc ::scripts::_manifest_invalidate {} {}
proc ::scripts::dirty {} {}
proc ::scripts::_ess_running {} { return $::RUNNING }
proc ::scripts::_publish_result { dpname d } {
    lappend ::PUBLISHED [list $dpname $d]
    return $d
}
proc dservExists { name } { expr {$name eq "ess/system" && $::LOADED ne ""} }
proc dservGet { name } { return $::LOADED }
proc sha256 { opt path } { lindex [exec shasum -a 256 $path] 0 }
# stash replies in JSON; only its effects are checked here.
proc yajl { args } { return ::yajl_obj }
proc yajl_obj { args } { return {} }

set FAIL 0
proc check { label cond } {
    if { [uplevel 1 [list expr $cond]] } { puts "  ok   $label" } else {
        puts "  FAIL $label"; set ::FAIL 1
    }
}
proc refused { label script pattern } {
    if { [catch {uplevel 1 $script} err] && [string match $pattern $err] } {
        puts "  ok   $label"
    } else { puts "  FAIL $label (got: $err)"; set ::FAIL 1 }
}

# ---- fixture ----------------------------------------------------------
#
#   sysA/sysA.tcl             in the registry
#   sysA/keep/keep.tcl        in the registry
#   sysA/chain/chain.tcl      deleted there, live base entry
#   sysA/chain/chain_stim.tcl deleted there, deletedUpstream record
#   sysA/old/old.tcl          deleted there, edited here
#   sysA/mine/mine.tcl        never synced
#   lib/keep-1.0.tm           in the registry
#   lib/chain-1.0.tm          deleted there
#   lib/old-1.0.tm            deleted there, edited here
#   lib/mine-1.0.tm           never synced

set ROOT [file join [pwd] .test_syncprune_[pid]]
set ess::system_path $ROOT
set P [file join $ROOT ess]

proc put { rel content } {
    set f [file join $::P $rel]
    file mkdir [file dirname $f]
    set fh [open $f w]; puts -nonewline $fh $content; close $fh
    return [sha256 -file $f]
}
proc here { rel } { file exists [file join $::P $rel] }
proc trash {} {
    lsort [lmap f [glob -nocomplain -directory [file join $::P .trash] *] {
        regsub {^\d{8}_\d{6}_} [file tail $f] {}
    }]
}
proc rec { cs } { dict create checksum $cs version main }
proc records { group } {
    set m [ess::_base_manifest_read [file join $::P $group .sync_base.json]]
    set k [dict keys [dict get $m entries]]
    if { [dict exists $m deletedUpstream] } {
        lappend k {*}[dict keys [dict get $m deletedUpstream]]
    }
    return [lsort $k]
}
proc fixture {} {
    file delete -force $::ROOT
    set sys  [put sysA/sysA.tcl "package require keep\npackage require chain"]
    set keep [put sysA/keep/keep.tcl keep]
    set c1   [put sysA/chain/chain.tcl chain]
    set c2   [put sysA/chain/chain_stim.tcl stim]
    put sysA/old/old.tcl "old, edited"
    put sysA/mine/mine.tcl mine
    set lk [put lib/keep-1.0.tm keep]
    set lc [put lib/chain-1.0.tm chain]
    put lib/old-1.0.tm "old, edited"
    put lib/mine-1.0.tm mine
    set ::BASE [dict create \
        [file join $::P sysA .sync_base.json] [dict create \
            entries [dict create sysA.tcl [rec $sys] keep/keep.tcl [rec $keep] \
                chain/chain.tcl [rec $c1] old/old.tcl [rec 0ld]] \
            deletedUpstream [dict create chain/chain_stim.tcl [rec $c2]]] \
        [file join $::P lib .sync_base.json] [dict create \
            entries [dict create keep-1.0.tm [rec $lk] chain-1.0.tm [rec $lc] \
                old-1.0.tm [rec 0ld]]]]
    set ::REG [dict create \
        libs [list [dict create filename keep-1.0.tm checksum $lk]] \
        systems [list [dict create system sysA scripts [list \
            [dict create protocol "" type system filename sysA.tcl checksum $sys] \
            [dict create protocol keep type protocol filename keep.tcl checksum $keep]]]]]
    set ::TREE_WG wg
    set ::RUNNING 0
    set ::LOADED ""
    set ::PUTS {}
    set ::FETCHES {}
    set ::PUBLISHED {}
    set ::scripts::state idle
}
proc result {} { lindex $::PUBLISHED end 1 }
proc sys_scripts {} {
    scripts::_manifest_scripts_of [lindex [scripts::_manifest_find_system $::REG sysA] 1]
}
set CHAIN {chain/chain.tcl chain/chain_stim.tcl}

# ---- preview ------------------------------------------------------------

fixture
set p [scripts::_system_preview sysA [sys_scripts]]
check "preview: removed scripts are gone, both record kinds" {[dict get $p gone] eq $CHAIN}
check "preview: an edited one is gone_edited" {[dict get $p gone_edited] eq {old/old.tcl}}
check "preview: extra holds only the never-synced file" {[dict get $p extra] eq {mine/mine.tcl}}
set p [scripts::_libs_preview [scripts::_manifest_libs $::REG]]
check "preview: libs split the same way" \
    {[dict get $p gone] eq {chain-1.0.tm} && [dict get $p gone_edited] eq {old-1.0.tm} &&
     [dict get $p extra] eq {mine-1.0.tm}}
check "preview: an empty script list calls nothing gone" \
    {[dict get [scripts::_system_preview sysA {}] gone] eq {}}
check "preview: an empty lib list calls nothing gone" \
    {[dict get [scripts::_libs_preview {}] gone] eq {}}
check "preview: another version than main calls nothing gone" \
    {[dict get [scripts::_system_preview sysA [sys_scripts] beta] gone] eq {}}
put sysA/.nosync ""
check "preview: a system shipped with dserv has nothing gone" \
    {[dict get [scripts::_system_preview sysA [sys_scripts]] gone] eq {}}

# ---- prune --------------------------------------------------------------

fixture
scripts::prune sysA {*}$CHAIN
check "prune: files moved to .trash" \
    {![here sysA/chain/chain.tcl] && [trash] eq {sysA_chain_chain.tcl sysA_chain_chain_stim.tcl}}
check "prune: the emptied protocol directory goes" {![here sysA/chain]}
check "prune: records dropped, the others kept" \
    {[records sysA] eq {keep/keep.tcl old/old.tcl sysA.tcl}}
check "prune: everything else untouched" \
    {[here sysA/sysA.tcl] && [here sysA/keep/keep.tcl] && [here sysA/old/old.tcl] &&
     [here sysA/mine/mine.tcl] && [here lib/chain-1.0.tm]}
check "prune: one result, pruned 2, no errors" \
    {[llength $::PUBLISHED] == 1 && [dict get [result] op] eq "prune" &&
     [dict get [result] system] eq "sysA" && [dict get [result] pruned] == 2 &&
     [dict get [result] errors] eq {}}
check "prune: judged against a fresh manifest" {$::FETCHES eq {1}}

fixture
put sysA/chain/notes.txt "my notes"
scripts::prune sysA {*}$CHAIN
check "prune: a protocol directory with other files stays" {[here sysA/chain/notes.txt]}

fixture
scripts::prune sysA old/old.tcl mine/mine.tcl keep/keep.tcl ../lib/chain-1.0.tm
check "prune: edited, never-synced, live and outside names all left" \
    {[here sysA/old/old.tcl] && [here sysA/mine/mine.tcl] && [here sysA/keep/keep.tcl] &&
     [here lib/chain-1.0.tm] && [dict get [result] pruned] == 0 &&
     [llength [dict get [result] errors]] == 4}

fixture
put sysA/chain/chain.tcl "edited after the preview"
scripts::prune sysA {*}$CHAIN
check "prune: a file edited since the preview stays, the rest go" \
    {[here sysA/chain/chain.tcl] && ![here sysA/chain/chain_stim.tcl] &&
     "chain/chain.tcl" in [records sysA] && [dict get [result] pruned] == 1}

fixture
scripts::prune lib chain-1.0.tm
check "prune lib: moved, record dropped" \
    {![here lib/chain-1.0.tm] && [trash] eq {lib_chain-1.0.tm} &&
     [records lib] eq {keep-1.0.tm old-1.0.tm}}

foreach {label setup args pattern} {
    "no files named"       {}                              {sysA}                    {*name the files*}
    "experiment running"   {set ::RUNNING 1}               {sysA chain/chain.tcl}    {*experiment is running*}
    "lib while running"    {set ::RUNNING 1}               {lib chain-1.0.tm}        {*experiment is running*}
    "system is loaded"     {set ::LOADED sysA}             {sysA chain/chain.tcl}    {*sysA is loaded*}
    "busy"                 {set ::scripts::state syncing}  {sysA chain/chain.tcl}    {*busy*}
    "foreign tree"         {set ::TREE_WG other}           {sysA chain/chain.tcl}    {*belongs to workgroup other*}
    "system not on cloud"  {dict set ::REG systems {}}     {sysA chain/chain.tcl}    {*not on the registry*}
    "empty script list"    {dict set ::REG systems {{system sysA scripts {}}}} {sysA chain/chain.tcl} {*empty list*}
    "empty lib list"       {dict set ::REG libs {}}        {lib chain-1.0.tm}        {*empty list*}
    "bad group"            {}                              {../ess chain/chain.tcl}  {*invalid system*}
} {
    fixture
    eval $setup
    refused "prune refused: $label" {scripts::prune {*}$args} $pattern
    check "  nothing moved, one result published" \
        {[trash] eq {} && [here sysA/chain/chain.tcl] && [here lib/chain-1.0.tm] &&
         [llength $::PUBLISHED] == 1 && [llength [dict get [result] errors]] == 1}
}

fixture
set ::LOADED sysA
scripts::prune lib chain-1.0.tm
check "prune lib: one the loaded system requires stays" \
    {[here lib/chain-1.0.tm] && [string match "*used by the loaded system*" [dict get [result] errors]]}

# ---- stash ----------------------------------------------------------------

fixture
scripts::stash sysA/old/old.tcl
check "stash: takes an edited removed script, with its record" \
    {![here sysA/old/old.tcl] && "old/old.tcl" ni [records sysA]}
scripts::stash lib/old-1.0.tm
check "stash: takes an edited removed lib, with its record" \
    {![here lib/old-1.0.tm] && "old-1.0.tm" ni [records lib]}
scripts::stash sysA/mine/mine.tcl
check "stash: still takes a never-synced file" {![here sysA/mine/mine.tcl]}
refused "stash: still refuses a script the registry has" \
    {scripts::stash sysA/keep/keep.tcl} {*synced with the registry*}
refused "stash: still refuses a lib the registry has" \
    {scripts::stash lib/keep-1.0.tm} {*synced with the registry*}
fixture
set ::LOADED sysA
refused "stash: refuses a removed script of the loaded system" \
    {scripts::stash sysA/old/old.tcl} {*is loaded*}
fixture
proc ::scripts::_manifest_fetch { args } { error "no network" }
refused "stash: a tracked file stays when the registry can't be asked" \
    {scripts::stash sysA/old/old.tcl} {*synced with the registry*}
proc ::scripts::_manifest_fetch { args } { return $::REG }

# ---- push never sends one back --------------------------------------------

fixture
set libs [scripts::_manifest_libs $::REG]
refused "push lib: a removed lib is refused" \
    {scripts::_lib_push_check chain-1.0.tm $libs 0} {*was deleted from the registry*}
refused "push lib: an edited removed lib is refused" \
    {scripts::_lib_push_check old-1.0.tm $libs 0} {*was deleted from the registry*}
check "push lib: -force 1 restores it on purpose" \
    {[scripts::_lib_push_check chain-1.0.tm $libs 1] eq "new"}
check "push lib: a never-synced lib is still new" \
    {[scripts::_lib_push_check mine-1.0.tm $libs 0] eq "new"}
set p [scripts::_push_scan sysA]
check "system push: holds back the removed lib it requires" \
    {[dict get $p libs] eq {} && [dict get [lindex [dict get $p libs_held] 0] filename] eq "chain-1.0.tm"}
refused "push_file: a removed script is refused" \
    {scripts::push_file sysA chain stim -user dave} {*was deleted from the registry*}
check "push_file: nothing sent" {$::PUTS eq {}}

file delete -force $ROOT
if { $FAIL } { puts "\nFAILURES"; exit 1 }
puts "\nall checks passed"
