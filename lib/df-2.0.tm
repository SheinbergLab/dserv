package provide df 2.0

package require dslog

namespace eval df {
    variable ess_root ""
    variable work_dir ""
    variable export_dir ""
    
    #
    # Configuration
    #
    proc set_ess_root {path} {
        variable ess_root
        set ess_root $path
    }
    
    proc get_ess_root {} {
        variable ess_root
        return $ess_root
    }
    
    proc set_work_dir {path} {
        variable work_dir
        set work_dir $path
        
        # Create subdirectories
        if {$path ne ""} {
            file mkdir [file join $path obs]
            file mkdir [file join $path trials]
        }
    }
    
    proc get_work_dir {} {
        variable work_dir
        return $work_dir
    }
    
    proc set_export_dir {path} {
        variable export_dir
        set export_dir $path
        
        # Create subdirectories
        if {$path ne ""} {
            file mkdir [file join $path ess]
            file mkdir [file join $path obs]
            file mkdir [file join $path trials]
        }
    }
    
    proc get_export_dir {} {
        variable export_dir
        return $export_dir
    }
    
    # Convenience accessors for subdirectories
    proc obs_dir {} {
        variable work_dir
        return [file join $work_dir obs]
    }
    
    proc trials_dir {} {
        variable work_dir
        return [file join $work_dir trials]
    }
    
    proc export_ess_dir {} {
        variable export_dir
        return [file join $export_dir ess]
    }
    
    proc export_obs_dir {} {
        variable export_dir
        return [file join $export_dir obs]
    }
    
    proc export_trials_dir {} {
        variable export_dir
        return [file join $export_dir trials]
    }
    
    #
    # Extract column information from a loaded group
    #
    proc extract_column_info {g} {
        set all_columns [dg_tclListnames $g]

        set stimdg_cols [list]
        set ds_cols [list]
        set dst_cols [list]
        set dsn_cols [list]
        set blob_cols [list]
        set session_cols [list]
        set event_cols [list]
        set other_cols [list]

        foreach col $all_columns {
            if {[string match "<stimdg>*" $col]} {
                lappend stimdg_cols $col
            } elseif {[string match "<ds>*" $col]} {
                lappend ds_cols $col
            } elseif {[string match "<dst>*" $col]} {
                lappend dst_cols $col
            } elseif {[string match "<dsn>*" $col]} {
                lappend dsn_cols $col
            } elseif {[string match "<blob>*" $col] ||
                      [string match "<blobt>*" $col]} {
                lappend blob_cols $col
            } elseif {[string match "<session>*" $col]} {
                lappend session_cols $col
            } elseif {[string match "e_*" $col]} {
                lappend event_cols $col
            } else {
                lappend other_cols $col
            }
        }

        # Detailed info per column
        set col_info [dict create]
        foreach col $all_columns {
            dict set col_info $col [dict create \
                type [dl_datatype $g:$col] \
                depth [dl_depth $g:$col] \
                length [dl_length $g:$col]]
        }

        return [dict create \
            columns $all_columns \
            stimdg_columns $stimdg_cols \
            ds_columns $ds_cols \
            ds_time_columns $dst_cols \
            ds_count_columns $dsn_cols \
            blob_columns $blob_cols \
            session_columns $session_cols \
            event_columns $event_cols \
            other_columns $other_cols \
            column_info $col_info]
    }
    
    #
    # Add standard metadata columns to a trials dg
    #
    # Arguments:
    #   trials   - dg to add columns to
    #   f        - df::File object (for metadata)
    #   n_trials - number of trials (for replication)
    #
    # Adds columns: trialid, date, time, filename, system, protocol, variant, subject
    #
    proc add_metadata_columns {trials f n_trials} {
        set meta [$f meta]
        
        # Serial trial index (0 to n-1)
        dl_set $trials:trialid [dl_fromto 0 $n_trials]
        
        # File metadata (replicated for each trial)
        dl_set $trials:date [dl_replicate [dl_slist [dict get $meta date]] $n_trials]
        dl_set $trials:time [dl_replicate [dl_slist [dict get $meta time]] $n_trials]
	dl_set $trials:hostname [dl_replicate [dl_slist [dict get $meta hostname]] $n_trials]
        dl_set $trials:filename [dl_replicate [dl_slist [file tail [dict get $meta filepath]]] $n_trials]
        dl_set $trials:system [dl_replicate [dl_slist [dict get $meta system]] $n_trials]
        dl_set $trials:protocol [dl_replicate [dl_slist [dict get $meta protocol]] $n_trials]
        dl_set $trials:variant [dl_replicate [dl_slist [dict get $meta variant]] $n_trials]
        dl_set $trials:subject [dl_replicate [dl_slist [dict get $meta subject]] $n_trials]
    }
    
    #
    # Validate that a dg is rectangular (all columns same length)
    #
    # Arguments:
    #   dg_name - name of the datagroup to validate
    #   context - optional string describing context for error message
    #
    # Returns: 1 if valid, throws error if not
    #
    proc validate_rectangular {dg_name {context ""}} {
        set cols [dg_tclListnames $dg_name]
        if {[llength $cols] == 0} {
            return 1
        }
        
        set lengths [dict create]
        foreach col $cols {
            set len [dl_length $dg_name:$col]
            dict set lengths $col $len
        }
        
        set unique_lens [lsort -unique [dict values $lengths]]
        if {[llength $unique_lens] > 1} {
            # Build detailed error message
            set msg "Non-rectangular datagroup"
            if {$context ne ""} {
                append msg " in $context"
            }
            append msg ":\n"
            
            # Group columns by length
            set by_len [dict create]
            dict for {col len} $lengths {
                dict lappend by_len $len $col
            }
            
            dict for {len cols} $by_len {
                append msg "  length $len: [join $cols {, }]\n"
            }
            
            error $msg
        }
        
        return 1
    }
    
    #
    # Lightweight metadata extraction for indexing
    #
    proc metadata {filepath} {
        # Hardcoded event types (fixed in ess)
        set NAME_TYPE 1
        set SUBTYPE_TYPE 6
        set TIME_TYPE 8
        set ID_TYPE 18
        
        # Hardcoded subtypes
        set TIME_OPEN 0
        set ID_SUBJECT 1
        set ID_VARIANT 3
        
        set meta [dict create \
            filepath $filepath \
            subject "" \
            system "" \
            protocol "" \
            variant "" \
            date "" \
            time "" \
            timestamp 0 \
            n_obs 0 \
            file_size 0 \
            columns [list] \
            stimdg_columns [list] \
            ds_columns [list] \
            event_columns [list] \
            other_columns [list] \
            column_info [dict create]]
        
        if {[file exists $filepath]} {
            dict set meta file_size [file size $filepath]
        }
        
        # Group name is based on filename - delete if exists to allow re-read
        set groupname [file rootname [file tail $filepath]]
        catch {dg_delete $groupname}
        
        if {[catch {set g [dslog::readESS $filepath]} err]} {
            return $meta
        }
        
        # Extract pre-event columns
        dl_local einfo [dl_unpack [dl_choose $g:e_pre [dl_llist 0]]]
        dl_local edata [dl_unpack [dl_choose $g:e_pre [dl_llist 1]]]
        dl_local ptypes [dl_unpack [dl_choose $einfo [dl_llist 0]]]
        dl_local psubtypes [dl_unpack [dl_choose $einfo [dl_llist 1]]]
        
        # TIME/OPEN - file timestamp
        dl_local mask [dl_and [dl_eq $ptypes $TIME_TYPE] [dl_eq $psubtypes $TIME_OPEN]]
        if {[dl_sum $mask] > 0} {
            set ts [dl_tcllist [dl_first [dl_select $edata $mask]]]
            dict set meta timestamp $ts
            dict set meta date [clock format $ts -format "%Y-%m-%d"]
            dict set meta time [clock format $ts -format "%H:%M:%S"]
        }
        
        # ID/VARIANT - system:protocol:variant
        dl_local mask [dl_and [dl_eq $ptypes $ID_TYPE] [dl_eq $psubtypes $ID_VARIANT]]
        if {[dl_sum $mask] > 0} {
            set sysinfo [dl_tcllist [dl_first [dl_select $edata $mask]]]
            set parts [split $sysinfo ":"]
            if {[llength $parts] >= 3} {
                dict set meta system [lindex $parts 0]
                dict set meta protocol [lindex $parts 1]
                dict set meta variant [lindex $parts 2]
            } elseif {[llength $parts] == 2} {
                dict set meta system [lindex $parts 0]
                dict set meta protocol [lindex $parts 1]
            }
        }
        
        # ID/SUBJECT
        dl_local mask [dl_and [dl_eq $ptypes $ID_TYPE] [dl_eq $psubtypes $ID_SUBJECT]]
        if {[dl_sum $mask] > 0} {
            dict set meta subject [dl_tcllist [dl_first [dl_select $edata $mask]]]
        }
        
        # Obs period count
        if {[dl_exists $g:e_types]} {
            dict set meta n_obs [dl_length $g:e_types]
        }
        
        # Column information
        set col_data [extract_column_info $g]
        dict for {key val} $col_data {
            dict set meta $key $val
        }
        
        dg_delete $g
        return $meta
    }
    
    #
    # Load and extract trial data - dispatches to system/protocol extractors
    #
    proc load_data {filepath args} {
        variable ess_root
        
        if {$ess_root eq ""} {
            error "df::ess_root not set - call df::set_ess_root first"
        }
        
        set meta [metadata $filepath]
        set system [dict get $meta system]
        set protocol [dict get $meta protocol]
        
        if {$system eq ""} {
            error "Could not determine system from file: $filepath"
        }
        
        # Look for and source extractors
        # Path structure: $ess_root/$system/${system}_extract.tcl
        set sys_extract [file join $ess_root $system ${system}_extract.tcl]
        if {[file exists $sys_extract]} {
            uplevel #0 [list source $sys_extract]
        }
        
        if {$protocol ne ""} {
            # Path structure: $ess_root/$system/$protocol/${protocol}_extract.tcl
            set proto_extract [file join $ess_root $system $protocol ${protocol}_extract.tcl]
            if {[file exists $proto_extract]} {
                uplevel #0 [list source $proto_extract]
            }
        }
        
        # Open file
        set f [df::File new $filepath]
        
        # Run system extractor (required)
        set sys_proc "::${system}::extract_trials"
        if {[info commands $sys_proc] eq ""} {
            $f destroy
            error "No extractor found: $sys_proc (looked in $sys_extract)"
        }
        set result [{*}$sys_proc $f {*}$args]
        
        # Run protocol extractor if exists (optional second pass)
        if {$protocol ne ""} {
            set proto_proc "::${system}::${protocol}::extract_trials"
            if {[info commands $proto_proc] ne ""} {
                set result [{*}$proto_proc $f $result {*}$args]
            }
        }

        # streams the file's decode keys name, which no extractor has to
        # know about (add_recorded_streams)
        set result [_add_recorded_streams_safely $result [$f group] $filepath]
        
        # Validate rectangular result
        validate_rectangular $result "extract_trials for $filepath"
        
        $f destroy
        return $result
    }
    
    #
    # Load and extract from an obs dg (for re-extraction)
    # This is the preferred method when obs already exists
    #
    proc load_data_from_obs {obs_path args} {
        variable ess_root
        
        if {$ess_root eq ""} {
            error "df::ess_root not set - call df::set_ess_root first"
        }
        
        # Load the obs dg
        set g [dg_read $obs_path]
        
        # Extract metadata from obs dg
        set meta [extract_metadata_from_obs $g]
        set system [dict get $meta system]
        set protocol [dict get $meta protocol]
        
        if {$system eq ""} {
            dg_delete $g
            error "Could not determine system from obs file: $obs_path"
        }
        
        # Source extractor
        set sys_extract [file join $ess_root $system ${system}_extract.tcl]
        if {[file exists $sys_extract]} {
            uplevel #0 [list source $sys_extract]
        }
        
        if {$protocol ne ""} {
            set proto_extract [file join $ess_root $system $protocol ${protocol}_extract.tcl]
            if {[file exists $proto_extract]} {
                uplevel #0 [list source $proto_extract]
            }
        }
        
        # Create a File-like object for the extractor
        # Or call extractor directly with obs dg
        set sys_proc "::${system}::extract_trials_from_obs"
        if {[info commands $sys_proc] eq ""} {
            # Fall back to standard extractor with File wrapper
            set sys_proc "::${system}::extract_trials"
            if {[info commands $sys_proc] eq ""} {
                dg_delete $g
                error "No extractor found: $sys_proc"
            }
            # Need to create File from obs - this is a compatibility path
            # For now, error out and require obs-aware extractor
            dg_delete $g
            error "Extractor $sys_proc does not support obs input. Implement ::${system}::extract_trials_from_obs"
        }
        
        set result [{*}$sys_proc $g $meta {*}$args]
        
        # Run protocol extractor if exists
        if {$protocol ne ""} {
            set proto_proc "::${system}::${protocol}::extract_trials_from_obs"
            if {[info commands $proto_proc] ne ""} {
                set result [{*}$proto_proc $g $meta $result {*}$args]
            }
        }

        # (an extractor may have deleted the obs DG: read it again then)
        if {[catch {dg_tclListnames $g}]} { set g [dg_read $obs_path] }
        set result [_add_recorded_streams_safely $result $g $obs_path]
        
        # Validate rectangular result
        validate_rectangular $result "extract_trials_from_obs for $obs_path"

        dg_delete $g
        return $result
    }

    #
    # The two conversion stages, as dfconf runs them when a datafile
    # closes and as tools/dfconvert runs them by hand (docs/datafiles.md).
    # Each writes OUT through a hidden .part_OUT beside it and a rename, so a
    # reader never sees half a file and a failure leaves what was there
    # (the name keeps OUT's extension: dg_write compresses by it).
    #
    proc _part {path} { file join [file dirname $path] .part_[file tail $path] }

    # Stage 1: FILE.ess -> obs DG.  Uses dslog's current wideTypes: with it
    # off (df's wide_datafiles setting) every 64-bit datapoint (stim/frame,
    # dserv timestamps) keeps its columns but loses its values.  Returns
    # the number of obs periods.
    proc make_obs {ess_path obs_path} {
        file mkdir [file dirname $obs_path]
        set part [_part $obs_path]
        set g [dslog::readESS $ess_path]
        try {
            set n_obs [dl_length $g:e_types]
            dg_write $g $part
        } on error {e opts} {
            catch { file delete $part }
            return -options $opts $e
        } finally {
            dg_delete $g
        }
        file rename -force $part $obs_path
        return $n_obs
    }

    # Stage 2: trials DG through ESS_ROOT/SYSTEM/SYSTEM_extract.tcl.  The
    # extractor's ::SYSTEM::extract_trials_from_obs reads the obs DG when it
    # has one; otherwise load_data reads the .ess (-ess PATH), with the
    # protocol's extractor after.  SYSTEM is -system, else read from the obs
    # DG.  Returns a dict: n_trials, extractor, extractor_mtime, from (obs
    # or ess).
    proc make_trials {obs_path trials_path args} {
        variable ess_root
        array set o {-ess "" -system ""}
        foreach {k v} $args {
            if {![info exists o($k)]} { error "df::make_trials: unknown option $k" }
            set o($k) $v
        }
        if {$ess_root eq ""} { error "ESS root not set" }
        set g [dg_read $obs_path]
        try {
            set system $o(-system)
            if {$system eq ""} { set system [dict get [extract_metadata_from_obs $g] system] }
            if {$system eq ""} { error "no system in $obs_path" }
            set extractor [file join $ess_root $system ${system}_extract.tcl]
            if {![file exists $extractor]} { error "No extractor found: $extractor" }
            uplevel #0 [list source $extractor]
            set trials_proc "::${system}::extract_trials_from_obs"
            if {[info commands $trials_proc] ne ""} {
                set trials [$trials_proc $g [extract_metadata_from_obs $g]]
                # (an extractor may have deleted the obs DG: read it again then)
                if {[catch {dg_tclListnames $g}]} { set g [dg_read $obs_path] }
                set trials [_add_recorded_streams_safely $trials $g $obs_path]
                set from obs
            } else {
                if {$o(-ess) eq ""} { error "$extractor reads .ess files only (no extract_trials_from_obs): give the .ess" }
                set trials [load_data $o(-ess)]
                set from ess
            }
        } finally {
            # (an extractor may have deleted it, as dfconf always allowed)
            catch { dg_delete $g }
        }
        set cols [dg_tclListnames $trials]
        set n_trials [expr {[llength $cols] ? [dl_length $trials:[lindex $cols 0]] : 0}]
        file mkdir [file dirname $trials_path]
        set part [_part $trials_path]
        try {
            dg_write $trials $part
        } on error {e opts} {
            catch { file delete $part }
            return -options $opts $e
        } finally {
            dg_delete $trials
        }
        file rename -force $part $trials_path
        dict create n_trials $n_trials extractor $extractor \
            extractor_mtime [file mtime $extractor] from $from
    }

    ########################################################################
    # RECORDED STREAMS -> TRIALS
    #
    # A trials DG has the columns its system's extractor writes, and an
    # extractor can only write streams it knows by name. Streams the RIG
    # declares (setting `extio record`) are, by design, known to no system,
    # and a protocol's record_streams analog groups had no reader either. So
    # this step runs after every extractor and adds them from the decode keys
    # every file carries -- never from the extractor:
    #
    #   ess/ain/recorded   analog groups, from record_streams and the rig
    #   extio/record       the rig's list; its DI lines and chord groups
    #   tlock/din          the input a Display++ trigger output is wired to
    #                      (setting `tlock din`)
    #   photo/din          the line a light comparator is wired to (setting
    #                      `photo din`)
    #
    # Columns, one row per trial, picked from the obs DG by the trials'
    # obsid (every extractor writes it):
    #
    #   <group>_t          analog: ms from obs onset, one per scan (float)
    #   <group>_<label>    analog: one column per channel, named by its
    #                      label (ch<N> if unlabelled), raw counts (short)
    #   <name>_t <name>    DI line / chord group: each edge or group event
    #                      inside the obs, ms from obs onset, and its value
    #   tlock_din_t        the trigger input's edges, the same way; named
    #   tlock_din          tlock_din whatever the line's label, and left out
    #                      when extio/record already added that line
    #   photo_din_t        the light line's edges (1 light), the same way
    #   photo_din
    #
    # and, from ess/inputs/recorded (the input registry, lib/ess_inputs-1.0.tm),
    # for each declared input NAME:
    #
    #   input_NAME         a JSON object per row: how to read and draw it --
    #                      kind, frame, fields, units, timestamps, owners,
    #                      derived_from, status, meta, side (role -> column
    #                      base), and config: each config datapoint's value
    #                      in force at the trial's obs onset
    #   input_NAME_t       ms from obs onset, one per sample (float)
    #   input_NAME_<field> one column per declared field (float; long for
    #                      int-encoded dir8/buttons)
    #   input_NAME_<role>_t, input_NAME_<role>
    #                      each side stream (engaged, commit, ...), float
    #
    # For a discrete input (dir8, buttons) and each side stream, the state
    # at onset leads each row: the last record before the obs, at its own
    # (negative) time. Text records are split on the declared separator;
    # a record whose fields are not numeric is skipped, time and all.
    #
    # <group> gains a <box>_ prefix only when two boxes' groups share a
    # name. A column the extractor already wrote is left alone: a system
    # that knows a stream better than this step does wins. A stream the key
    # names but the obs DG does not carry gets EMPTY lists in every row (the
    # trials stay rectangular, and the column's presence says it was
    # declared) plus a line on stdout.
    #
    # Analog block times are as precise as <dst>: microseconds when the file
    # was read with dslog::wideTypes on (df wide_datafiles, the default),
    # whole ms otherwise.

    # A decode key from an obs DG (or a df::File group): the last record of
    # <session>NAME, else the first record inside any obs. "" if absent.
    proc session_key {g name} {
        if {[dl_exists $g:<session>$name]} {
            # a list of string lists (readESS wraps the session's records):
            # flatten it before taking the last record
            set col $g:<session>$name
            if {[dl_datatype $col] eq "list"} {
                set recs [dl_tcllist [dl_unpack $col]]
            } else {
                set recs [dl_tcllist $col]
            }
            if {[llength $recs]} { return [string trimright [lindex $recs end] \x00] }
        }
        if {[dl_exists $g:<ds>$name]} {
            foreach obs [dl_tcllist $g:<ds>$name] {
                if {[llength $obs]} { return [string trimright [lindex $obs 0] \x00] }
            }
        }
        return ""
    }

    # Decode one recorded extio analog stream, per obs. g is an obs DG (or a
    # df::File's readESS group); varname the block datapoint. Returns a list,
    # one entry per obs in `obs` (default: every obs), each
    #   {times {ch0-samples ch1-samples ...}}
    # times in ms from obs onset (block <dst> + k*interval_us), samples raw.
    # Each record is a self-describing block: 12-byte header + scan-major
    # int16 samples (lib/extio-1.0.tm is the canonical decoder).
    proc ain_obs_decode {g varname {obs {}}} {
        if {[catch {package require extio} err]} {
            error "decoding extio analog blocks needs lib/extio-1.0.tm on the\
                   module path: $err"
        }
        set vcol $g:<ds>$varname
        set tcol $g:<dst>$varname
        set ncol $g:<dsn>$varname
        if {![dl_exists $vcol]} {
            error "no <ds>$varname column -- stream not recorded"
        }
        if {![dl_exists $tcol]} {
            error "no <dst>$varname column -- file was read with a\
                   pre-timestamp readESS (rebuild dlsh)"
        }
        if {![llength $obs]} {
            set n [dl_length $vcol]
            for {set o 0} {$o < $n} {incr o} { lappend obs $o }
        }
        set out {}
        foreach o $obs {
            dl_local obs_bytes [dl_unpack [dl_choose $vcol [dl_ilist $o]]]
            dl_toString $obs_bytes bytes     ;# fills `bytes`, returns the length
            set times  [dl_tcllist [dl_unpack [dl_choose $tcol [dl_ilist $o]]]]
            set counts [dl_tcllist [dl_unpack [dl_choose $ncol [dl_ilist $o]]]]
            set pos 0
            set sample_t {}
            set nchan 0
            set chans {}
            array unset ch
            foreach t $times n $counts {
                set block [string range $bytes $pos [expr {$pos + $n - 1}]]
                incr pos $n
                set d [extio::ain_decode $block]
                set bn [dict get $d nchan]
                if {$bn <= 0} { continue }
                if {$nchan == 0} {
                    set nchan $bn
                    for {set c 0} {$c < $nchan} {incr c} { set ch($c) {} }
                }
                set interval [dict get $d interval_us]
                set k 0
                foreach row [extio::ain_scans $d] {
                    lappend sample_t [expr {$t + $k * $interval / 1000.0}]
                    for {set c 0} {$c < $nchan} {incr c} {
                        lappend ch($c) [lindex $row $c]
                    }
                    incr k
                }
            }
            for {set c 0} {$c < $nchan} {incr c} { lappend chans $ch($c) }
            lappend out [list $sample_t $chans]
        }
        return $out
    }

    proc _colname {s} { regsub -all {[^A-Za-z0-9_]} $s _ }

    # Append every recorded stream to trials (see the block comment above).
    # g is the obs DG the trials came from. Returns trials. Older files (no
    # decode key) and trials with no obsid come back untouched.
    proc add_recorded_streams {trials g} {
        if {![dl_exists $trials:obsid]} {
            puts "df: recorded streams not added: trials have no obsid column"
            return $trials
        }
        set obsid  [dl_tcllist $trials:obsid]
        set n_rows [llength $obsid]
        set have   [dg_tclListnames $trials]

        # ---- analog: ess/ain/recorded ----
        set ain [session_key $g ess/ain/recorded]
        set rec {}
        if {$ain ne "" && [dict exists $ain recorded]} { set rec [dict get $ain recorded] }
        array set gcount {}
        dict for {k s} $rec { incr gcount([dict get $s group]) }
        dict for {k s} $rec {
            set grp [dict get $s group]
            set dp  [dict get $s dpoint]
            set base [_colname [expr {$gcount($grp) > 1 ? "[dict get $s box]_$grp" : $grp}]]
            set labels [expr {[dict exists $s labels] ? [dict get $s labels] : {}}]
            set nchan  [expr {[dict exists $s chans] ? [llength [dict get $s chans]] : [llength $labels]}]
            set cols [list ${base}_t]
            for {set c 0} {$c < $nchan} {incr c} {
                set lab [lindex $labels $c]
                if {$lab eq ""} { set lab ch[lindex [dict get $s chans] $c] }
                lappend cols ${base}_[_colname $lab]
            }
            set skip {}
            foreach c $cols { if {$c in $have} { lappend skip $c } }
            if {[llength $skip] == [llength $cols]} continue     ;# the extractor has it
            if {![dl_exists $g:<ds>$dp]} {
                puts "df: $dp is in ess/ain/recorded but has no data in any obs --\
                      [join $cols {, }] are empty"
                foreach c $cols {
                    if {$c in $skip} continue
                    set ty [expr {$c eq "${base}_t" ? "float" : "short"}]
                    dl_set $trials:$c [dl_repeat [dl_llist [dl_create $ty]] $n_rows]
                }
                continue
            }
            set dec [ain_obs_decode $g $dp $obsid]
            dl_local tcol [dl_llist]
            for {set c 0} {$c < $nchan} {incr c} { dl_local v$c [dl_llist] }
            foreach row $dec {
                lassign $row ts chs
                dl_append $tcol [dl_flist {*}$ts]
                for {set c 0} {$c < $nchan} {incr c} {
                    dl_local cv [dl_create short]
                    set samples [lindex $chs $c]
                    if {[llength $samples]} {
                        dl_fromString [binary format s* $samples] $cv
                    }
                    dl_append [set v$c] $cv
                }
            }
            if {"${base}_t" ni $skip} { dl_set $trials:${base}_t $tcol }
            for {set c 0} {$c < $nchan} {incr c} {
                set cn [lindex $cols [expr {$c + 1}]]
                if {$cn ni $skip} { dl_set $trials:$cn [set v$c] }
            }
        }

        # ---- digital: the rig's DI lines and chord groups, extio/record ----
        set added {}
        set xr [session_key $g extio/record]
        if {$xr ne "" && [dict exists $xr streams]} {
            dict for {name e} [dict get $xr streams] {
                if {[dict get $e status] ne "ok"} continue
                if {[dict get $e kind] ni {di group}} continue
                set dp [dict get $e dpoint]
                if {[_add_edges $trials $g $obsid $dp [_colname $name] $have "extio/record"]} {
                    lappend added $dp
                }
            }
        }

        # ---- the Display++ trigger input (tlock/din) and the light line
        # (photo/din) ----
        # tlock: the line the monitor's trigger output is wired to (setting
        # `tlock din`); its edges are the frames that carried a T-Lock
        # packet, reaching the panel. photo: the line a light comparator is
        # wired to (setting `photo din`); its edges are the light changing.
        # Always named tlock_din / photo_din, whatever the line is
        # labelled; skipped when extio/record already added the same line.
        foreach {key base} {tlock/din tlock_din photo/din photo_din} {
            set td [session_key $g $key]
            if {$td eq "" || ![dict exists $td status] || [dict get $td status] ne "ok"} continue
            set dp [dict get $td dp]
            # a group or a path may be a match pattern (extio/*/state/group/G)
            if {[string match {*[*?]*} $dp]} {
                set hits {}
                foreach c [dg_tclListnames $g] {
                    if {[string match <ds>* $c] && [string match $dp [string range $c 4 end]]} {
                        lappend hits [string range $c 4 end]
                    }
                }
                if {[llength $hits] > 1} {
                    puts "df: $key pattern $dp matches [join [lsort $hits] {, }] --\
                          using [lindex [lsort $hits] 0]"
                }
                set dp [expr {[llength $hits] ? [lindex [lsort $hits] 0] : $dp}]
            }
            if {$dp ni $added} {
                _add_edges $trials $g $obsid $dp $base $have $key
                lappend added $dp
            }
        }

        # ---- declared inputs: ess/inputs/recorded ----
        set ik [session_key $g ess/inputs/recorded]
        if {$ik ne "" && [dict exists $ik inputs]} {
            dict for {name d} [dict get $ik inputs] {
                _add_input $trials $g $obsid $name $d $have
            }
        }
        return $trials
    }

    # ---- declared inputs ----------------------------------------------------

    # Every record of dp in the file, in time order: a list of
    # {t_ms values} with t on the obs_start_ms axis (ms from the file's
    # first record) and values the record's values (one string for a text
    # record). From the between-obs <session> columns and every obs.
    proc _input_timeline {g dp} {
        set recs {}
        if {[dl_exists $g:<session>$dp] && [dl_exists $g:<sessiont>$dp]} {
            set vals {}; set ts {}; set ns {}
            catch {
                set vals [dl_tcllist $g:<session>$dp:0]
                set ts   [dl_tcllist $g:<sessiont>$dp:0]
                set ns   [dl_tcllist $g:<sessionn>$dp:0]
            }
            lappend recs {*}[_input_split $vals $ts $ns 0.0]
        }
        if {[dl_exists $g:<ds>$dp]} {
            set starts [dl_tcllist $g:obs_start_ms]
            set nobs [dl_length $g:<ds>$dp]
            for {set o 0} {$o < $nobs} {incr o} {
                lappend recs {*}[_input_split [dl_tcllist $g:<ds>$dp:$o] \
                                     [dl_tcllist $g:<dst>$dp:$o] \
                                     [dl_tcllist $g:<dsn>$dp:$o] [lindex $starts $o]]
            }
        }
        return [lsort -real -index 0 $recs]
    }

    # values/times/counts of one sublist -> {t values} records, t + t0
    proc _input_split {vals ts ns t0} {
        set out {}; set p 0
        foreach t $ts n $ns {
            if {$n eq ""} { set n 1 }
            lappend out [list [expr {$t + $t0}] [lrange $vals $p [expr {$p + $n - 1}]]]
            incr p $n
        }
        return $out
    }

    # A record's values -> its numeric fields (nf of them), or "" when the
    # record does not have them (text that does not split into numbers)
    proc _input_fields {values encoding sep nf} {
        # raw: the record's whole text as one value (a text side stream)
        if {$encoding eq "raw"} {
            set s [string trim [string trimright [join $values " "] \x00]]
            return [expr {$s eq "" ? "" : [list $s]}]
        }
        if {$encoding eq "text"} {
            set s [string trimright [lindex $values 0] \x00]
            set values [expr {$sep eq " " ? [regexp -all -inline {\S+} $s] : [split $s $sep]}]
        }
        if {[llength $values] < $nf} { return "" }
        set out {}
        foreach v [lrange $values 0 [expr {$nf - 1}]] {
            set v [string trim $v]
            if {![string is double -strict $v]} { return "" }
            lappend out $v
        }
        return $out
    }

    proc _json_str {s} {
        set s [string map [list \\ \\\\ \" \\\" \n \\n \r \\r \t \\t] $s]
        regsub -all {[\x00-\x1f]} $s {} s
        return "\"$s\""
    }
    proc _json_scalar {v} {
        if {[string is double -strict $v] && ![string is boolean -strict $v] && \
                [string tolower $v] ni {nan inf -inf infinity -infinity}} {
            return $v
        }
        return [_json_str $v]
    }
    proc _json_obj {pairs {scalar 1}} {
        set parts {}
        foreach {k v} $pairs {
            lappend parts "[_json_str $k]:[expr {$scalar ? [_json_scalar $v] : $v}]"
        }
        return "{[join $parts ,]}"
    }
    proc _json_strlist {l} {
        return "\[[join [lmap x $l {_json_str $x}] ,]\]"
    }

    # One declared input into trials (see RECORDED STREAMS above).
    proc _add_input {trials g obsid name d have} {
        set base input_[_colname $name]
        if {"${base}_t" in $have || $base in $have} return
        set dp       [dict get $d stream]
        set fields   [dict get $d fields]
        set nf       [llength $fields]
        set encoding [dict get $d encoding]
        set sep      [expr {[dict exists $d sep] ? [dict get $d sep] : " "}]
        set discrete [expr {[dict exists $d continuous] && ![dict get $d continuous]}]
        set starts   [dl_tcllist $g:obs_start_ms]
        # integer columns for int records, and for the kinds whose values
        # are integers by definition however they were published (text)
        set ftype    [expr {$encoding eq "int" ||
                            [dict get $d kind] in {dir8 buttons} ? "long" : "float"}]
        # a field holding each sample's own time (roam's pose t): it times
        # the samples of a buffered record, and gets no column of its own
        set tfi -1
        if {[dict exists $d time_field] && [dict get $d time_field] ne ""} {
            set tfi [lsearch -exact $fields [dict get $d time_field]]
        }

        # the samples
        if {$discrete} {
            set tl [_input_timeline $g $dp]
            set rows [_input_rows_disc $tl $obsid $starts $encoding $sep $nf]
            set none [expr {![llength $tl]}]
        } else {
            set width [expr {[dict exists $d width] && [dict get $d width] ne "" ? [dict get $d width] : $nf}]
            set rows [_input_rows_cont $g $dp $obsid $encoding $sep $nf $width $tfi $ftype]
            set none [expr {![dl_exists $g:<ds>$dp]}]
        }
        if {$none} {
            puts "df: input $name ($dp) is in ess/inputs/recorded but has no\
                  records in the file -- ${base}_* are empty"
        }
        dl_local tcol [dl_llist]
        for {set j 0} {$j < $nf} {incr j} { dl_local f$j [dl_llist] }
        foreach row $rows {
            lassign $row ts cols
            dl_append $tcol [dl_flist {*}$ts]
            for {set j 0} {$j < $nf} {incr j} {
                dl_append [set f$j] [dl_create $ftype {*}[lindex $cols $j]]
            }
        }
        dl_set $trials:${base}_t $tcol
        for {set j 0} {$j < $nf} {incr j} {
            if {$j == $tfi} continue
            dl_set $trials:${base}_[_colname [lindex $fields $j]] [set f$j]
        }

        # side streams: discrete, one value each -- the first number of a
        # record, or, for a stream with any record whose first field is not
        # a number (a state word, a comma-joined release), the whole record
        # as a string. One with no records anywhere in the file (a swipe
        # channel in a protocol that never swipes) gets no columns: it was
        # matched, never published.
        set side_cols {}
        set events {}
        if {[dict exists $d events]} { set events [dict get $d events] }
        foreach {role sdp} [dict get $d side] {
            set stl [_input_timeline $g $sdp]
            if {![llength $stl]} continue
            set sb ${base}_[_colname $role]
            lappend side_cols $role $sb
            set senc text
            foreach r $stl {
                if {[_input_fields [lindex $r 1] text " " 1] eq ""} { set senc raw; break }
            }
            set srows [_input_rows_disc $stl $obsid $starts $senc " " 1 \
                           [expr {$role ni $events}]]
            dl_local st [dl_llist]; dl_local sv [dl_llist]
            foreach row $srows {
                lassign $row ts cols
                dl_append $st [dl_flist {*}$ts]
                if {$senc eq "raw"} {
                    dl_append $sv [dl_slist {*}[lindex $cols 0]]
                } else {
                    dl_append $sv [dl_flist {*}[lindex $cols 0]]
                }
            }
            dl_set $trials:${sb}_t $st
            dl_set $trials:$sb $sv
        }

        # the descriptor, per row: config values in force at each onset
        set ctl {}
        foreach cdp [dict get $d config] { dict set ctl $cdp [_input_timeline $g $cdp] }
        set fixed [list \
            "\"kind\":[_json_str [dict get $d kind]]" \
            "\"frame\":[_json_str [dict get $d frame]]" \
            "\"fields\":[_json_strlist $fields]" \
            "\"stream\":[_json_str $dp]"]
        foreach k {units timestamps derived_from status} {
            if {[dict exists $d $k]} { lappend fixed "[_json_str $k]:[_json_str [dict get $d $k]]" }
        }
        if {[dict exists $d owners]} { lappend fixed "\"owners\":[_json_strlist [dict get $d owners]]" }
        lappend fixed "\"meta\":[_json_obj [dict get $d meta]]"
        set sidej {}
        foreach {role sb} $side_cols { lappend sidej $role [_json_str $sb] }
        lappend fixed "\"side\":[_json_obj $sidej 0]"
        set evj [lmap r $events { expr {[dict exists $side_cols $r] ? $r : [continue]} }]
        lappend fixed "\"events\":[_json_strlist $evj]"
        set fixed [join $fixed ,]
        dl_local desc [dl_slist]
        foreach o $obsid {
            set onset [lindex $starts $o]
            set cfg {}
            dict for {cdp recs} $ctl {
                set v [_input_at $recs $onset]
                if {$v ne ""} { lappend cfg $cdp [string trimright [join $v " "] \x00] }
            }
            dl_append $desc "{$fixed,\"config\":[_json_obj $cfg]}"
        }
        dl_set $trials:$base $desc
    }

    # The value in force at time t: the last record at or before it, else
    # the first one after (a value published just inside the obs). "" if none.
    proc _input_at {recs t} {
        set v ""
        foreach r $recs {
            if {[lindex $r 0] <= $t} { set v [lindex $r 1] } else {
                if {$v eq ""} { set v [lindex $r 1] }
                break
            }
        }
        return $v
    }

    # A continuous (obs-limited) input: one row per trial from that obs's
    # own <ds>/<dst>/<dsn>: {times {field0-values field1-values ...}}, times
    # in ms from obs onset. A sample is `width` values, its fields the first
    # nf of them. Binary records of exactly one sample each go through dl_*
    # whole; anything else (text, a buffered record holding several samples
    # under one time) record by record.
    # dl_scanFields (dlsh 2026-12) scans a whole obs of text records into
    # columns in C; an older dlsh has none, and the Tcl loop does it. ""
    # = find out on first use; a test sets 0 or 1 to force a path.
    variable scan_fields ""
    proc _scan_fields {} {
        variable scan_fields
        if {$scan_fields eq ""} {
            set scan_fields [expr {[info commands ::dl_scanFields] ne ""}]
        }
        return $scan_fields
    }

    proc _input_rows_cont {g dp obsid encoding sep nf {width ""} {tfi -1} {ftype float}} {
        if {$width eq ""} { set width $nf }
        set scan [expr {$encoding eq "text" && [_scan_fields]}]
        if {$scan} {
            # a record is kept when its first nf fields are all numbers --
            # integral ones for an integer column -- as the Tcl path does
            set types [lrepeat $nf [expr {$ftype eq "long" ? "int" : "float"}]]
            set sepopt [expr {$sep eq " " ? {} : [list -sep $sep]}]
        }
        set rows {}
        set empty [lrepeat $nf {}]
        if {![dl_exists $g:<ds>$dp]} {
            foreach o $obsid { lappend rows [list {} $empty] }
            return $rows
        }
        foreach o $obsid {
            dl_local ix [dl_ilist $o]
            dl_local n  [dl_unpack [dl_choose $g:<dsn>$dp $ix]]
            dl_local t  [dl_unpack [dl_choose $g:<dst>$dp $ix]]
            if {![dl_length $n]} { lappend rows [list {} $empty]; continue }
            if {$scan} {
                dl_local s [dl_unpack [dl_choose $g:<ds>$dp $ix]]
                if {[dl_datatype $s] eq "string" && [dl_length $s] == [dl_length $t]} {
                    dl_local c [dl_scanFields {*}$sepopt -types $types -valid $s]
                    set ok $c:$nf
                    set cols {}
                    for {set j 0} {$j < $nf} {incr j} {
                        lappend cols [dl_tcllist [dl_select $c:$j $ok]]
                    }
                    lappend rows [list [dl_tcllist [dl_select $t $ok]] $cols]
                    continue
                }
            }
            if {$encoding ne "text" && [dl_min $n] == $width && [dl_max $n] == $width} {
                dl_local v [dl_unpack [dl_choose $g:<ds>$dp $ix]]
                dl_local k [dl_mod [dl_fromto 0 [dl_length $v]] $width]
                set cols {}
                for {set j 0} {$j < $nf} {incr j} {
                    lappend cols [dl_tcllist [dl_select $v [dl_eq $k $j]]]
                }
                lappend rows [list [dl_tcllist $t] $cols]
                continue
            }
            set ts {}; set cols $empty
            foreach r [_input_split [dl_tcllist $g:<ds>$dp:$o] [dl_tcllist $t] [dl_tcllist $n] 0.0] {
                lassign $r rt vals
                # a binary record of several samples (buffered): k*width
                # values under one time -- each sample gets the record's time
                set chunks [list $vals]
                if {$encoding ne "text" && [llength $vals] > $width && [llength $vals] % $width == 0} {
                    set chunks {}
                    for {set p 0} {$p < [llength $vals]} {incr p $width} {
                        lappend chunks [lrange $vals $p [expr {$p + $width - 1}]]
                    }
                }
                set tf0 ""
                foreach c $chunks {
                    set f [_input_fields $c $encoding $sep $nf]
                    if {$f eq ""} continue
                    # the record's time is its FIRST sample's; a time field
                    # places the others relative to it
                    if {$tfi >= 0 && [llength $chunks] > 1} {
                        if {$tf0 eq ""} { set tf0 [lindex $f $tfi] }
                        lappend ts [expr {$rt + ([lindex $f $tfi] - $tf0)}]
                    } else {
                        lappend ts $rt
                    }
                    for {set j 0} {$j < $nf} {incr j} {
                        lset cols $j [concat [lindex $cols $j] [lindex $f $j]]
                    }
                }
            }
            lappend rows [list $ts $cols]
        }
        return $rows
    }

    # A discrete input or side stream (recorded for the whole file): one row
    # per trial from the file's timeline (_input_timeline), the records from
    # the trial's onset up to the next obs's onset -- an edge just after
    # ENDOBS is still this trial's -- led by the state at onset (the last
    # record before it, at its own negative time) unless prior is 0: an
    # EVENT stream (a commit) has no state at onset, only its own records.
    proc _input_rows_disc {tl obsid starts encoding sep nf {prior 1}} {
        set times [lmap r $tl {lindex $r 0}]
        set nst [llength $starts]
        set rows {}
        foreach o $obsid {
            set on  [lindex $starts $o]
            set off [expr {$o + 1 < $nst ? [lindex $starts [expr {$o + 1}]] : Inf}]
            # last record strictly before onset
            set k [lsearch -sorted -real -bisect $times $on]
            while {$k >= 0 && [lindex $times $k] >= $on} { incr k -1 }
            if {!$prior} { set k [expr {$k + 1}] }
            set ts {}; set cols [lrange [lrepeat $nf {}] 0 end]
            for {set i [expr {max($k, 0)}]} {$i < [llength $tl]} {incr i} {
                set t [lindex $times $i]
                if {$t >= $off} break
                if {$t < $on && $i != $k} continue
                set f [_input_fields [lindex $tl $i 1] $encoding $sep $nf]
                if {$f eq ""} continue
                lappend ts [expr {$t - $on}]
                for {set j 0} {$j < $nf} {incr j} {
                    lset cols $j [concat [lindex $cols $j] [lindex $f $j]]
                }
            }
            lappend rows [list $ts $cols]
        }
        return $rows
    }

    # One digital stream's edges into trials as BASE_t (ms from obs onset)
    # and BASE (the values), rows by obsid. A column already there is kept
    # (returns 0); a stream with no data in the file gets empty rows.
    proc _add_edges {trials g obsid dp base have key} {
        if {"${base}_t" in $have || $base in $have} { return 0 }
        set n_rows [llength $obsid]
        if {![dl_exists $g:<ds>$dp]} {
            puts "df: $dp is in $key but changed in no obs -- ${base}_t, $base are empty"
            dl_set $trials:${base}_t [dl_repeat [dl_llist [dl_create double]] $n_rows]
            dl_set $trials:$base     [dl_repeat [dl_llist [dl_create long]] $n_rows]
            return 1
        }
        dl_local ix [dl_ilist {*}$obsid]
        dl_set $trials:${base}_t [dl_choose $g:<dst>$dp $ix]
        dl_set $trials:$base     [dl_choose $g:<ds>$dp $ix]
        return 1
    }

    # The call every extraction path makes. Never fails the conversion: the
    # trials a system's extractor made are worth keeping whatever goes wrong
    # here, and the failure is printed where df logs.
    proc _add_recorded_streams_safely {trials g context} {
        if {[catch { add_recorded_streams $trials $g } err]} {
            puts "df: recorded streams not added to $context: $err"
        }
        if {[catch { add_display_times $trials $g } err]} {
            puts "df: display times not added to $context: $err"
        }
        return $trials
    }

    ########################################################################
    # DISPLAY TIMES -> TRIALS
    #
    # When a system changes the display with a '!' command and puts an event
    # in the same action, ESS logs which frame showed it (ess/evt_display,
    # lib/ess-2.0.tm's evt_display block): the command's swap and flip. With
    # the rig's photodiode patch on, photo/pair says when that swap's light
    # came (photo_verify block). This step adds, for each event name N
    # (type_subtype, lower case: sample_on) that was linked in the file:
    #
    #   N_flip     ms from obs onset: the flip of the frame that showed it,
    #              as stim2 reported it (meaningful when stim2's host shares
    #              dserv's clock: the same host, or PTP); NaN where stim2
    #              has no flip time
    #   N_light    ms from obs onset: when the light changed under the
    #              photodiode (its 50% point); NaN when it never did, or no
    #              patch was drawn. Only in files with a photodiode (any
    #              photo/pair or photo/verify record): without one every
    #              row would be NaN, so the column is left out
    #
    # one float per trial, the event's first occurrence in the obs (NaN where
    # it did not occur), and
    #
    #   display_ok 1 every linked event in the trial was lit; 0 one was not
    #              (dark: the frame never reached the panel; late: it did,
    #              at another latency than the session's, its _light still
    #              filled; unmarked: no patch change on its swap); -1
    #              nothing to judge (no linked event, or no photodiode in
    #              this file)
    #
    # The light is joined by swap from photo/pair wherever in the file it
    # is: it is judged 300 ms after its flip, so it may have been logged
    # after its obs ended. A column the extractor already wrote is kept.

    # a flat JSON record's field ("" when absent)
    proc _jfield {j k} {
        if {[regexp "\"$k\":(-?\[0-9.eE+-\]+|null|\"\[^\"\]*\")" $j -> v]} {
            return [string trim $v \"]
        }
        return ""
    }

    # every record of a string datapoint in the file, inside obs or not
    proc _all_records {g name} {
        set out {}
        if {[dl_exists $g:<ds>$name]} {
            foreach obs [dl_tcllist $g:<ds>$name] {
                foreach r $obs { lappend out [string trimright $r \x00] }
            }
        }
        if {[dl_exists $g:<session>$name]} {
            set col $g:<session>$name
            if {[dl_datatype $col] eq "list"} {
                set recs [dl_tcllist [dl_unpack $col]]
            } else {
                set recs [dl_tcllist $col]
            }
            foreach r $recs { lappend out [string trimright $r \x00] }
        }
        return $out
    }

    proc _float_col {vals} {
        dl_local c [dl_create float]
        if {[llength $vals]} { dl_fromString [binary format f* $vals] $c }
        return [dl_return $c]
    }

    # The link records of each obs, as {record dst} in time order. Where
    # the obs DG says when each obs began (file_t0_us + obs_start_us, the
    # onset its <dst> counts from) and ended (its last e_times), a record
    # is placed by its own time `t`: an event put in the action that
    # starts a trial can have its record written before the logger opens
    # the obs, and then it is between obs, in <session> (match_to_sample's
    # SAMPLE ON on a box-synced rig, 2026-11-22: ~18 ms after BEGINOBS,
    # every trial). Without those columns, by where it was written.
    proc _evt_display_by_obs {g} {
        set name ess/evt_display
        if {[dl_exists $g:obs_start_us] && [dl_exists $g:file_t0_us] &&
            [dl_exists $g:e_times]} {
            set t0 [lindex [dl_tcllist $g:file_t0_us] 0]
            set wins {}
            foreach s [dl_tcllist $g:obs_start_us] et [dl_tcllist $g:e_times] {
                set end 0
                foreach x $et { if {$x > $end} { set end $x } }
                lappend wins [list [expr {$t0 + $s}] [expr {$t0 + $s + $end * 1000.0}]]
            }
            set out [lrepeat [llength $wins] {}]
            foreach j [_all_records $g $name] {
                set t [_jfield $j t]
                if {![string is double -strict $t]} continue
                set k 0
                foreach w $wins {
                    lassign $w a b
                    if {$t >= $a && $t <= $b} {
                        lset out $k [linsert [lindex $out $k] end \
                                         [list $j [expr {($t - $a) / 1000.0}]]]
                        break
                    }
                    incr k
                }
            }
            return [lmap o $out { lsort -real -index 1 $o }]
        }
        set out {}
        if {![dl_exists $g:<ds>$name]} { return $out }
        foreach vs [dl_tcllist $g:<ds>$name] ts [dl_tcllist $g:<dst>$name] {
            lappend out [lmap j $vs dst $ts { list [string trimright $j \x00] $dst }]
        }
        return $out
    }

    proc add_display_times {trials g} {
        if {![dl_exists $trials:obsid]} { return $trials }
        if {![dl_exists $g:<ds>ess/evt_display] &&
            ![dl_exists $g:<session>ess/evt_display]} { return $trials }
        set obsid [dl_tcllist $trials:obsid]
        set have [dg_tclListnames $trials]

        # the lights, by swap
        set pairs [dict create]
        foreach j [_all_records $g photo/pair] {
            set sw [_jfield $j swap]
            if {$sw eq ""} continue
            dict set pairs $sw [list [_jfield $j status] [_jfield $j light]]
        }
        set photo [expr {[dict size $pairs] ||
                         [llength [_all_records $g photo/verify]]}]

        set byobs [_evt_display_by_obs $g]
        set names {}
        set repeated {}
        set rows {}
        foreach o $obsid {
            set row [dict create]
            set ok [expr {$photo ? 1 : -1}]
            set any 0
            foreach rec [lindex $byobs $o] {
                lassign $rec j dst
                set n [string tolower "[_jfield $j type]_[_jfield $j subtype]"]
                set n [_colname $n]
                if {[string match {[0-9]*} $n]} { set n evt_$n }
                if {$n ni $names} { lappend names $n }
                set any 1
                set t [_jfield $j t]
                set flip [_jfield $j flip]
                set f_ms NaN
                if {$flip ne "" && $flip ne "null"} {
                    set f_ms [expr {$dst + ($flip - $t) / 1000.0}]
                }
                set l_ms NaN
                set sw [_jfield $j swap]
                if {[dict exists $pairs $sw]} {
                    lassign [dict get $pairs $sw] status light
                    if {$light ne "" && $light ne "null"} {
                        set l_ms [expr {$dst + ($light - $t) / 1000.0}]
                    }
                    if {$status in {dark late}} { set ok 0 }
                } elseif {$photo} {
                    set ok 0                ;# unmarked: no change on its swap
                }
                if {[dict exists $row $n]} {
                    if {$n ni $repeated} { lappend repeated $n }
                    continue
                }
                dict set row $n [list $f_ms $l_ms]
            }
            if {!$any} { set ok -1 }
            lappend rows [list $row $ok]
        }
        if {[llength $repeated]} {
            puts "df: [join $repeated {, }] linked more than once in a trial:\
                  the display columns hold the first"
        }
        foreach n $names {
            set fl {}
            set li {}
            foreach r $rows {
                set row [lindex $r 0]
                if {[dict exists $row $n]} {
                    lassign [dict get $row $n] f l
                } else {
                    set f NaN
                    set l NaN
                }
                lappend fl $f
                lappend li $l
            }
            if {"${n}_flip" ni $have} { dl_set $trials:${n}_flip [_float_col $fl] }
            # no photodiode in the file: every light would be NaN
            if {$photo && "${n}_light" ni $have} {
                dl_set $trials:${n}_light [_float_col $li]
            }
        }
        if {"display_ok" ni $have} {
            dl_set $trials:display_ok [dl_ilist {*}[lmap r $rows { lindex $r 1 }]]
        }
        return $trials
    }

    #
    # Extract metadata from an obs dg (already loaded)
    #
    proc extract_metadata_from_obs {g} {
        # Hardcoded event types
        set TIME_TYPE 8
        set ID_TYPE 18
        set TIME_OPEN 0
        set ID_SUBJECT 1
        set ID_VARIANT 3
        
        set meta [dict create \
            subject "" \
            system "" \
            protocol "" \
            variant "" \
            date "" \
            time "" \
            timestamp 0 \
            n_obs 0]
        
        # Get pre-event data
        dl_local einfo [dl_unpack [dl_choose $g:e_pre [dl_llist 0]]]
        dl_local edata [dl_unpack [dl_choose $g:e_pre [dl_llist 1]]]
        dl_local ptypes [dl_unpack [dl_choose $einfo [dl_llist 0]]]
        dl_local psubtypes [dl_unpack [dl_choose $einfo [dl_llist 1]]]
        
        # TIME/OPEN
        dl_local mask [dl_and [dl_eq $ptypes $TIME_TYPE] [dl_eq $psubtypes $TIME_OPEN]]
        if {[dl_sum $mask] > 0} {
            set ts [dl_tcllist [dl_first [dl_select $edata $mask]]]
            dict set meta timestamp $ts
            dict set meta date [clock format $ts -format "%Y-%m-%d"]
            dict set meta time [clock format $ts -format "%H:%M:%S"]
        }
        
        # ID/VARIANT
        dl_local mask [dl_and [dl_eq $ptypes $ID_TYPE] [dl_eq $psubtypes $ID_VARIANT]]
        if {[dl_sum $mask] > 0} {
            set sysinfo [dl_tcllist [dl_first [dl_select $edata $mask]]]
            set parts [split $sysinfo ":"]
            if {[llength $parts] >= 3} {
                dict set meta system [lindex $parts 0]
                dict set meta protocol [lindex $parts 1]
                dict set meta variant [lindex $parts 2]
            } elseif {[llength $parts] == 2} {
                dict set meta system [lindex $parts 0]
                dict set meta protocol [lindex $parts 1]
            }
        }
        
        # ID/SUBJECT
        dl_local mask [dl_and [dl_eq $ptypes $ID_TYPE] [dl_eq $psubtypes $ID_SUBJECT]]
        if {[dl_sum $mask] > 0} {
            dict set meta subject [dl_tcllist [dl_first [dl_select $edata $mask]]]
        }
        
        # Obs count
        if {[dl_exists $g:e_types]} {
            dict set meta n_obs [dl_length $g:e_types]
        }
        
        return $meta
    }
    
    #
    # Full file access for analysis
    #
    catch {df::File destroy}
    
    oo::class create File {
        variable filepath g predg meta
        variable type_names type_ids subtypes
        
        constructor {path} {
            set filepath $path
            
            # Group name is based on filename - delete if exists to allow re-read
            set groupname [file rootname [file tail $filepath]]
            catch {dg_delete $groupname}
            
            # Read the ess file - we own this group
            set g [dslog::readESS $filepath]
            
            # Create group to hold pre-event data
            set predg [dg_create]
            
            # Extract pre-event columns
            my ExtractPre
            
            # Build type/subtype mappings
            my ExtractTypeMappings
            
            # Extract standard metadata
            my ExtractMetadata
        }
        
        destructor {
            if {[info exists g] && $g ne ""} {
                dg_delete $g
            }
            if {[info exists predg] && $predg ne ""} {
                dg_delete $predg
            }
        }
        
        method ExtractPre {} {
            dl_local einfo [dl_unpack [dl_choose $g:e_pre [dl_llist 0]]]
            dl_local edata [dl_unpack [dl_choose $g:e_pre [dl_llist 1]]]
            
            dl_set $predg:types [dl_unpack [dl_choose $einfo [dl_llist 0]]]
            dl_set $predg:subtypes [dl_unpack [dl_choose $einfo [dl_llist 1]]]
            dl_set $predg:data $edata
        }
        
        method ExtractTypeMappings {} {
            # Type names: event type 1
            dl_local name_evts [dl_eq $predg:types 1]
            dl_local ids [dl_slist {*}[dl_tcllist [dl_select $predg:subtypes $name_evts]]]
            dl_local names [dl_unpack [dl_select $predg:data $name_evts]]
            
            # id -> name
            dl_local pairs [dl_transpose [dl_llist $ids $names]]
            set type_names [dict create {*}[dl_tcllist [dl_collapse $pairs]]]
            
            # name -> id
            dl_local pairs_rev [dl_transpose [dl_llist $names $ids]]
            set type_ids [dict create {*}[dl_tcllist [dl_collapse $pairs_rev]]]
            
            # Subtype names: event type 6
            my ExtractSubtypes
        }
        
        method ExtractSubtypes {} {
            set subtypes [dict create]
            
            dl_local subtype_evts [dl_eq $predg:types 6]
            set type_ids_list [dl_tcllist [dl_select $predg:subtypes $subtype_evts]]
            set subtype_dicts [dl_tcllist [dl_unpack [dl_select $predg:data $subtype_evts]]]
            
            foreach type_id $type_ids_list subtype_dict $subtype_dicts {
                # payload is already {subtype_name subtype_id ...}
                # store directly keyed by type_id
                dict set subtypes $type_id $subtype_dict
            }
        }
        
        method FindPreEvent {type_id subtype_id} {
            dl_local mask [dl_and \
                [dl_eq $predg:types $type_id] \
                [dl_eq $predg:subtypes $subtype_id]]
            
            if {[dl_sum $mask] > 0} {
                return [dl_tcllist [dl_first [dl_select $predg:data $mask]]]
            }
            return ""
        }
        
        method ExtractMetadata {} {
            # Hardcoded subtypes for system events (may not have SUBTYPE events)
            set TIME_OPEN   0
            set ID_SUBJECT  1
            set ID_VARIANT  3
	    set ID_HOSTNAME 4
            
            set meta [dict create \
                filepath $filepath \
		hostname "" \
                subject "" \
                system "" \
                protocol "" \
                variant "" \
                date "" \
                time "" \
                timestamp 0 \
                n_obs 0 \
                file_size 0 \
                columns [list] \
                stimdg_columns [list] \
                ds_columns [list] \
                event_columns [list] \
                other_columns [list] \
                column_info [dict create]]
            
            if {[file exists $filepath]} {
                dict set meta file_size [file size $filepath]
            }
            
            # TIME/OPEN - file timestamp (use integer subtype)
            lassign [my evt TIME $TIME_OPEN] t s
            set ts [my FindPreEvent $t $s]
            if {$ts ne ""} {
                dict set meta timestamp $ts
                dict set meta date [clock format $ts -format "%Y-%m-%d"]
                dict set meta time [clock format $ts -format "%H:%M:%S"]
            }
            
            # ID/VARIANT - system:protocol:variant (use integer subtype)
            lassign [my evt ID $ID_VARIANT] t s
            set sysinfo [my FindPreEvent $t $s]
            if {$sysinfo ne ""} {
                set parts [split $sysinfo ":"]
                if {[llength $parts] >= 3} {
                    dict set meta system [lindex $parts 0]
                    dict set meta protocol [lindex $parts 1]
                    dict set meta variant [lindex $parts 2]
                } elseif {[llength $parts] == 2} {
                    dict set meta system [lindex $parts 0]
                    dict set meta protocol [lindex $parts 1]
                }
            }
            
            # ID/SUBJECT (use integer subtype)
            lassign [my evt ID $ID_SUBJECT] t s
            set subj [my FindPreEvent $t $s]
            if {$subj ne ""} {
                dict set meta subject $subj
            }

            # ID/HOSTNAME 
            lassign [my evt ID $ID_HOSTNAME] t s
            set hostname [my FindPreEvent $t $s]
            if {$hostname ne ""} {
                dict set meta hostname $hostname
            }
            
            # Obs period count
            if {[dl_exists $g:e_types]} {
                dict set meta n_obs [dl_length $g:e_types]
            }
            
            # Column information
            set col_data [df::extract_column_info $g]
            dict for {key val} $col_data {
                dict set meta $key $val
            }
        }
        
        #
        # Public API
        #
        
        method evt {type_name {subtype_name ""}} {
            if {[string is integer -strict $type_name]} {
                set t $type_name
            } elseif {[dict exists $type_ids $type_name]} {
                set t [dict get $type_ids $type_name]
            } else {
                puts "Warning: Unknown type '$type_name'"
                return ""
            }
            
            if {$subtype_name eq ""} {
                return $t
            }
            
            if {[string is integer -strict $subtype_name]} {
                set s $subtype_name
            } elseif {[dict exists $subtypes $t] && [dict exists [dict get $subtypes $t] $subtype_name]} {
                set s [dict get $subtypes $t $subtype_name]
            } else {
                puts "Warning: Unknown subtype '$subtype_name' for type '$type_name' (id=$t)"
                return ""
            }
            
            return [list $t $s]
        }
        
        method select_evt {type_name {subtype_name ""}} {
            set t [my evt $type_name]
            if {$t eq ""} {
                return ""
            }
            
            if {$subtype_name eq ""} {
                # Return all events of this type
                dl_return [dl_eq $g:e_types $t]
            } else {
                lassign [my evt $type_name $subtype_name] t s
                if {$t eq ""} {
                    return ""
                }
                dl_return [dl_and [dl_eq $g:e_types $t] [dl_eq $g:e_subtypes $s]]
            }
        }
        
        method event_times {mask} {
            dl_return [dl_select $g:e_times $mask]
        }
        
        method event_subtypes {mask} {
            dl_return [dl_select $g:e_subtypes $mask]
        }
        
        method event_params {mask} {
            dl_return [dl_select $g:e_params $mask]
        }
        
        #
        # Convenience methods - get values for all obs periods
        # These unpack immediately and return one value per obs period.
        # For extraction, consider using the _valid variants which handle
        # missing events correctly when filtering to valid trials.
        #
        
        # Get param values for events matching type/subtype, properly unpacked
        method event_param_values {type_name {subtype_name ""}} {
            dl_local mask [my select_evt $type_name $subtype_name]
            if {$mask eq ""} { return "" }
            dl_return [dl_unpack [dl_deepUnpack [dl_select $g:e_params $mask]]]
        }
        
        # Get time values for events matching type/subtype, properly unpacked
        method event_time_values {type_name {subtype_name ""}} {
            dl_local mask [my select_evt $type_name $subtype_name]
            if {$mask eq ""} { return "" }
            dl_return [dl_unpack [dl_select $g:e_times $mask]]
        }
        
        # Get subtype values for events matching type/subtype, properly unpacked
        method event_subtype_values {type_name {subtype_name ""}} {
            dl_local mask [my select_evt $type_name $subtype_name]
            if {$mask eq ""} { return "" }
            dl_return [dl_unpack [dl_select $g:e_subtypes $mask]]
        }
        
        #
        # Safe extraction methods - select before unpacking
        #
        method event_times_valid {valid_mask type_name {subtype_name ""}} {
            dl_local mask [my select_evt $type_name $subtype_name]
            if {$mask eq ""} { return "" }
            dl_local times_nested [dl_select $g:e_times $mask]
            dl_local valid_indices [dl_indices $valid_mask]
            dl_local times_valid [dl_choose $times_nested $valid_indices]
            dl_return [dl_unpack $times_valid]
        }
        
        method event_params_valid {valid_mask type_name {subtype_name ""}} {
            dl_local mask [my select_evt $type_name $subtype_name]
            if {$mask eq ""} { return "" }
            dl_local params_nested [dl_select $g:e_params $mask]
            dl_local valid_indices [dl_indices $valid_mask]
            dl_local params_valid [dl_choose $params_nested $valid_indices]
            dl_return [dl_unpack [dl_deepUnpack $params_valid]]
        }
        
        method event_subtypes_valid {valid_mask type_name {subtype_name ""}} {
            dl_local mask [my select_evt $type_name $subtype_name]
            if {$mask eq ""} { return "" }
            dl_local subtypes_nested [dl_select $g:e_subtypes $mask]
            dl_local valid_indices [dl_indices $valid_mask]
            dl_local subtypes_valid [dl_choose $subtypes_nested $valid_indices]
            dl_return [dl_unpack $subtypes_valid]
        }
        
        #
        # Sparse event extraction methods
        #
        # Handle events that may not occur on every trial.
        # Fill missing trials with a scalar value to maintain rectangularity.
        # valid_indices is a dl of integer indices (not a boolean mask).
        #
        
        method event_time_sparse {valid_indices type_name subtype_name {fill -1}} {
            dl_local mask [my select_evt $type_name $subtype_name]
            dl_local has_evt [dl_anys $mask]
            dl_local no_evt [dl_not $has_evt]
            dl_local times [dl_select $g:e_times $mask]
            dl_local times [dl_replace $times $no_evt [dl_llist [dl_ilist $fill]]]
            dl_return [dl_unpack [dl_choose $times $valid_indices]]
        }
        
        method event_subtype_sparse {valid_indices type_name subtype_name {fill -1}} {
            dl_local mask [my select_evt $type_name $subtype_name]
            dl_local has_evt [dl_anys $mask]
            dl_local no_evt [dl_not $has_evt]
            dl_local svals [dl_select $g:e_subtypes $mask]
            dl_local svals [dl_replace $svals $no_evt [dl_llist [dl_ilist $fill]]]
            dl_return [dl_unpack [dl_choose $svals $valid_indices]]
        }
        
        method event_param_sparse {valid_indices type_name subtype_name {fill -1}} {
            dl_local mask [my select_evt $type_name $subtype_name]
            dl_local has_evt [dl_anys $mask]
            dl_local no_evt [dl_not $has_evt]
            dl_local params [dl_select $g:e_params $mask]
            # Use a float fill list when the fill value isn't an integer, so
            # float-typed param columns (e.g. SWIPE COMMIT angles) unpack cleanly.
            if {[string is integer -strict $fill]} {
                dl_local fill_sub [dl_ilist $fill]
            } else {
                dl_local fill_sub [dl_flist $fill]
            }
            dl_local params [dl_replace $params $no_evt [dl_llist [dl_llist $fill_sub]]]
            dl_return [dl_unpack [dl_unpack [dl_choose $params $valid_indices]]]
        }
        
        #
        # Nested event extraction methods
        #
        # For events with zero or more occurrences per trial.
        # Returns nested list (one sublist per valid trial).
        #
        
        method event_times_nested {valid_indices type_name {subtype_name ""}} {
            dl_local mask [my select_evt $type_name $subtype_name]
            dl_local times [dl_select $g:e_times $mask]
            dl_return [dl_choose $times $valid_indices]
        }
        
        method event_params_nested {valid_indices type_name {subtype_name ""}} {
            dl_local mask [my select_evt $type_name $subtype_name]
            dl_local params [dl_select $g:e_params $mask]
            dl_return [dl_choose $params $valid_indices]
        }
        
        # Check if a specific event type (and optional subtype) actually
        # occurred in any obs period (not just registered in the event table)
        method has_event_occurrences {type_name {subtype_name ""}} {
            dl_local mask [my select_evt $type_name $subtype_name]
            if {$mask eq ""} { return 0 }
            return [dl_any [dl_anys $mask]]
        }
        
        #
        # Standard accessors
        #
        
        method meta {{key ""}} {
            if {$key eq ""} {
                return $meta
            }
            dict get $meta $key
        }

        method group {} {
            return $g
        }

        #
        # Parameter values at file open. ess::file_open logs every
        # system/protocol param as a PARAM NAME / PARAM VAL event pair
        # before the first obs, so a protocol param that never reaches
        # the stimdg (replay_speed, show_trail, ...) is recoverable here.
        # Returns a dict name -> value as logged (a string); empty when
        # the file has no PARAM events. A mid-recording change (PARAM
        # LIVE, inside an obs) is not reflected: this is the opening value.
        #
        method params {} {
            set result [dict create]
            if {![dict exists $type_ids PARAM]} { return $result }
            set t [dict get $type_ids PARAM]
            set s_name 0
            set s_val 1
            if {[dict exists $subtypes $t]} {
                set sd [dict get $subtypes $t]
                if {[dict exists $sd NAME]} { set s_name [dict get $sd NAME] }
                if {[dict exists $sd VAL]}  { set s_val  [dict get $sd VAL] }
            }
            dl_local mask [dl_eq $predg:types $t]
            if {[dl_sum $mask] == 0} { return $result }
            set subs [dl_tcllist [dl_select $predg:subtypes $mask]]
            dl_local data [dl_select $predg:data $mask]
            set pending ""
            set n [llength $subs]
            for {set i 0} {$i < $n} {incr i} {
                set s [lindex $subs $i]
                # each payload is a one-element string list
                set v [lindex [dl_tcllist $data:$i] 0]
                if {$s == $s_name} {
                    set pending $v
                } elseif {$s == $s_val && $pending ne ""} {
                    dict set result $pending $v
                    set pending ""
                }
            }
            return $result
        }

        method param {name {default ""}} {
            set p [my params]
            if {[dict exists $p $name]} { return [dict get $p $name] }
            return $default
        }

        #
        # Datapoint streams per obs (readESS emits three parallel columns
        # per recorded stream):
        #   <ds>NAME   values, concatenated across the obs's records
        #   <dst>NAME  per-record times, ms from obs onset (e_times' axis);
        #              whole ms as long, or fractional ms as double when the
        #              file was read with dslog::wideTypes on
        #   <dsn>NAME  per-record value counts (split <ds> back into records)
        # Returns the three column names {values times counts}; each is a
        # nested list of length n_obs.
        #
        method ds_in_obs {varname} {
            set vcol "<ds>$varname"
            if {![dl_exists $g:$vcol]} {
                error "no $vcol column in [file tail $filepath] -- stream not recorded"
            }
            if {![dl_exists $g:<dst>$varname]} {
                error "no <dst>$varname column -- file was read with a\
                       pre-timestamp readESS (rebuild dlsh)"
            }
            return [list $g:$vcol "$g:<dst>$varname" "$g:<dsn>$varname"]
        }

        #
        # Per-SAMPLE times and values for a buffered fixed-width stream.
        #
        # ds_in_obs hands back the RECORDS the logger wrote, and for a fast
        # source those records are BUFFERED: dservLoggerAddMatch's buffer
        # concatenates the data of successive datapoints and keeps only the
        # FIRST one's timestamp. A 10-sample block therefore carries one
        # time, not ten, and reading <dst> as a sample axis stacks every
        # sample of a block at the block's onset.
        #
        # THE RIGHT ANSWER IS -time_index. If the stream's payload carries
        # the sample's own time -- ess/roam/pos publishes {x y t} for
        # exactly this reason, and the extio ain blocks carry their t0 the
        # same way -- say which channel it is and NOTHING below runs. Each
        # record's stamp is its first sample's exact time and every other
        # sample is that plus its own payload offset, per record, so a
        # payload clock that restarts mid-obs costs at most one record.
        # The time channel is removed from the returned values, so a caller
        # sees the same channel numbering either way.
        #
        # Everything from here down is the FALLBACK for a stream that does
        # not: files written before a source started stamping itself, and
        # sources that genuinely are uniform. What the file still pins down
        # exactly:
        #   - the first sample of a record is at that record's time
        #   - every sample of a record falls before the next record's time
        #   - a source publishing on a fixed tick spaces them by that tick
        #
        # The tick is INFERRED from the file -- the median of span/n over
        # every non-terminal record -- rather than declared, so this follows
        # a retuned roam_tick_ms or a different sampler with no argument.
        # Pass -interval to override it.
        #
        # Reconstruction, per record:
        #
        #   span <= 1.5*n*tick   contiguous: the source ran at the tick for
        #                        the whole span, so the samples spread
        #                        evenly across it.
        #
        #   otherwise            the source PAUSED. Only a publish-on-change
        #                        source can (ess/roam/pos publishes only
        #                        when the agent moved), and the pause is put
        #                        directly after the record's first sample:
        #                        the rest are back-filled at the tick so
        #                        they end one tick before the next record.
        #                        That is exactly right for the FIRST record
        #                        of an obs -- a seed sample at onset, then a
        #                        wait for the subject's first move -- which
        #                        is the case that matters and the one an
        #                        even spread gets most wrong. Where inside a
        #                        record the pause actually fell is not
        #                        recoverable; the bound on it is.
        #
        # The last record of an obs has no successor, so its samples run
        # forward from its own time at the tick.
        #
        # A stream with one sample per record is not buffered at all: every
        # time is exact and nothing is inferred.
        #
        # width is the values per sample (3 for an x,y,t triple).
        #
        # Returns two nested dynlists of length n_obs (persistent in this
        # object's scratch dg):
        #   times - float ms from obs onset, one per sample
        #   vals  - per obs: one list per channel, each n_samples long,
        #           minus the -time_index channel if one was named
        #
        method ds_samples_in_obs {varname args} {
            set opts [dict merge {-width 1 -interval 0 -time_index -1} $args]
            set width    [dict get $opts -width]
            set interval [dict get $opts -interval]
            set tidx     [dict get $opts -time_index]
            if {$width < 1} { error "ds_samples_in_obs: -width must be >= 1" }
            if {$tidx >= $width} {
                error "ds_samples_in_obs: -time_index $tidx is outside a\
                       -width $width sample"
            }

            lassign [my ds_in_obs $varname] vcol tcol ncol
            set n_obs [dict get $meta n_obs]

            # Record times and per-record SAMPLE counts, per obs.
            set otimes {}
            set ocounts {}
            for {set o 0} {$o < $n_obs} {incr o} {
                set ts {}
                set ns {}
                foreach t [dl_tcllist $tcol:$o] c [dl_tcllist $ncol:$o] {
                    if {$c % $width} {
                        error "$varname obs $o: a record holds $c values,\
                               not a multiple of -width $width"
                    }
                    lappend ts $t
                    lappend ns [expr {$c / $width}]
                }
                lappend otimes $ts
                lappend ocounts $ns
            }

            # Infer the tick from every record that has a successor.
            # Skipped entirely when the payload carries its own time.
            if {$tidx < 0 && $interval <= 0} {
                set spans {}
                foreach ts $otimes ns $ocounts {
                    for {set k 0} {$k < [llength $ts] - 1} {incr k} {
                        set n [lindex $ns $k]
                        if {$n <= 0} continue
                        lappend spans [expr {double([lindex $ts $k+1] -
                                                    [lindex $ts $k]) / $n}]
                    }
                }
                if {[llength $spans]} {
                    set spans [lsort -real $spans]
                    set interval [lindex $spans [expr {[llength $spans]/2}]]
                }
                # No successor anywhere means one record per obs; with one
                # sample in it the time is exact, with more it is not
                # recoverable and the caller has to say what the rate was.
                if {$interval <= 0} {
                    set buffered 0
                    foreach ns $ocounts {
                        foreach n $ns { if {$n > 1} { set buffered 1 } }
                    }
                    if {$buffered} {
                        error "$varname: buffered records but no two records\
                               in any obs to infer the sample interval from\
                               -- pass -interval"
                    }
                    set interval 1.0
                }
            }

            dl_local t_out [dl_llist]
            dl_local v_out [dl_llist]

            for {set o 0} {$o < $n_obs} {incr o} {
                set ts [lindex $otimes $o]
                set ns [lindex $ocounts $o]
                set nrec [llength $ts]
                set stamps {}

                # The payload carries the sample's own time. Nothing is
                # inferred: each record's stamp is the exact obs-relative
                # time of its FIRST sample, and every other sample in that
                # record is that stamp plus its own offset from the first.
                # Taken per RECORD rather than against one origin for the
                # whole obs, so a stream whose payload clock restarts
                # mid-obs (a roam restarted for a second bout) costs at
                # most the one record the restart falls in.
                if {$tidx >= 0} {
                    set pos 0
                    foreach t $ts n $ns {
                        if {$n <= 0} continue
                        dl_local pt [dl_choose $vcol:$o \
                            [dl_series [expr {$pos + $tidx}] \
                                       [expr {$pos + ($n-1)*$width + $tidx}] \
                                       $width]]
                        set p0 [dl_get $pt 0]
                        foreach p [dl_tcllist $pt] {
                            lappend stamps [expr {$t + ($p - $p0)}]
                        }
                        incr pos [expr {$n*$width}]
                    }
                    dl_append $t_out [dl_flist {*}$stamps]
                    set nsamp [llength $stamps]
                    dl_local chans [dl_llist]
                    for {set c 0} {$c < $width} {incr c} {
                        if {$c == $tidx} continue   ;# it is the time axis now
                        if {$nsamp} {
                            dl_append $chans [dl_choose $vcol:$o \
                                [dl_series $c [expr {$nsamp*$width - 1}] \
                                     $width]]
                        } else {
                            dl_append $chans [dl_flist]
                        }
                    }
                    dl_append $v_out $chans
                    continue
                }

                for {set k 0} {$k < $nrec} {incr k} {
                    set t [lindex $ts $k]
                    set n [lindex $ns $k]
                    if {$n <= 0} continue
                    lappend stamps [expr {double($t)}]      ;# exact
                    if {$n == 1} continue
                    if {$k == $nrec - 1} {
                        for {set j 1} {$j < $n} {incr j} {
                            lappend stamps [expr {$t + $j*$interval}]
                        }
                        continue
                    }
                    set span [expr {[lindex $ts $k+1] - $t}]
                    if {$span <= 1.5*$n*$interval} {
                        set step [expr {double($span)/$n}]
                        for {set j 1} {$j < $n} {incr j} {
                            lappend stamps [expr {$t + $j*$step}]
                        }
                    } else {
                        set end [expr {$t + $span - $interval}]
                        for {set j 1} {$j < $n} {incr j} {
                            lappend stamps [expr {$end - ($n-1-$j)*$interval}]
                        }
                    }
                }

                dl_append $t_out [dl_flist {*}$stamps]

                set nsamp [llength $stamps]
                dl_local chans [dl_llist]
                for {set c 0} {$c < $width} {incr c} {
                    if {$nsamp} {
                        dl_append $chans [dl_choose $vcol:$o \
                            [dl_series $c [expr {$nsamp*$width - 1}] $width]]
                    } else {
                        dl_append $chans [dl_flist]
                    }
                }
                dl_append $v_out $chans
            }

            # Scratch columns named after the STREAM, not a fixed ds_t/ds_v:
            # a caller decoding two streams (a path and a stick) holds both
            # handles at once, and a shared name would have the second call
            # quietly overwrite the first's data under the first's name.
            set tag [string map {/ _ - _ . _} $varname]
            dl_set $predg:ds_t_$tag $t_out
            dl_set $predg:ds_v_$tag $v_out
            return [list $predg:ds_t_$tag $predg:ds_v_$tag]
        }

        #
        # Camera frames grouped per obs by REQUEST pairing.
        #
        # readESS stores frames at FILE level (<blob>NAME byte vectors +
        # <blobt>NAME capture times, ms from the file's first record)
        # because a frame requested late in an obs is encoded async and
        # can be logged after ENDOBS.
        #
        # Pairing: a DONE event's second param (rel_ms, ess-2.0.tm
        # camera_grab_complete) is the frame's capture time minus its
        # REQUEST stamp -- negative for look-back grabs
        # (camera_grab_before), which capture BEFORE the request. Each
        # DONE request claims the unused frame nearest request_time +
        # rel_ms, within half a frame period: exact even when two grabs
        # land close together, and immune to a manual console grab's
        # stray frame. Files predating rel_ms (single-param DONE, all
        # grabs next-frame) pair by first unused frame at/after the
        # request, the old invariant.
        #
        # Returns three nested dynlists of length n_obs (persistent in
        # this object's scratch dg):
        #   request_t - ms from obs onset of each CAMERA REQUEST
        #   capture_t - ms from obs onset of the paired frame's sensor
        #               capture (-1 if no frame resolved the request;
        #               can be NEGATIVE for a look-back grab requested
        #               just after BEGINOBS)
        #   jpeg      - DF_CHAR byte vectors (empty if unresolved).
        #               Recover bytes: numpy arr.astype('uint8').tobytes()
        #
        # Request ids of CAMERA <subtype> events, from BOTH the per-obs
        # event stream and e_pre (a grab's DONE/FAIL is stamped when its
        # meta arrives, which can be after ENDOBS -- between obs).
        method CameraEvtParamLists {subtype_name} {
            set plists {}
            dl_local mask [my select_evt CAMERA $subtype_name]
            if {$mask ne ""} {
                foreach obs_params [dl_tcllist [dl_select $g:e_params $mask]] {
                    foreach p $obs_params { lappend plists $p }
                }
            }
            lassign [my evt CAMERA $subtype_name] t s
            if {$t ne ""} {
                dl_local pre_mask [dl_and [dl_eq $predg:types $t] \
                                       [dl_eq $predg:subtypes $s]]
                foreach p [dl_tcllist [dl_select $predg:data $pre_mask]] {
                    lappend plists $p
                }
            }
            return $plists
        }

        method CameraEvtIds {subtype_name} {
            return [lmap p [my CameraEvtParamLists $subtype_name] \
                        { lindex $p 0 }]
        }

        method camera_frames_in_obs {{varname camera/full}} {
            set n_obs [dict get $meta n_obs]

            dl_local req_out [dl_llist]
            dl_local cap_out [dl_llist]
            dl_local jpg_out [dl_llist]

            set bcol "<blob>$varname"
            set tcol "<blobt>$varname"
            set have_frames [dl_exists $g:$bcol]

            # per-obs request times and ids; "" if CAMERA never logged
            set req_lists {}
            set req_id_lists {}
            dl_local req_mask [my select_evt CAMERA REQUEST]
            if {$req_mask ne ""} {
                set req_lists [dl_tcllist [dl_select $g:e_times $req_mask]]
                set req_id_lists [dl_tcllist [dl_select $g:e_params $req_mask]]
            }

            # The contract's resolution events are the pairing evidence:
            # only a request with CAMERA DONE consumes a frame. A FAILed
            # or never-resolved request stays empty rather than claiming
            # some later stray frame (e.g. a manual grab). DONE's rel_ms
            # param (when present) makes the claim exact.
            set done_ids {}
            set done_rel [dict create]
            foreach p [my CameraEvtParamLists DONE] {
                set id [lindex $p 0]
                lappend done_ids $id
                if {[llength $p] >= 2} {
                    dict set done_rel $id [lindex $p 1]
                }
            }
            set fail_ids [my CameraEvtIds FAIL]

            set frame_times {}
            set obs_starts {}
            if {$have_frames} {
                set frame_times [dl_tcllist $g:$tcol]
                if {![dl_exists $g:obs_start_ms]} {
                    error "no obs_start_ms column -- file was read with a\
                           pre-timestamp readESS (rebuild dlsh)"
                }
                set obs_starts [dl_tcllist $g:obs_start_ms]
            }
            set n_frames [llength $frame_times]
            set used [lrepeat $n_frames 0]

            for {set o 0} {$o < $n_obs} {incr o} {
                dl_local rts [dl_ilist]
                dl_local cts [dl_ilist]
                dl_local jps [dl_llist]
                set ostart [lindex $obs_starts $o]
                foreach r [lindex $req_lists $o] \
                    rp [lindex $req_id_lists $o] {
                    set req_id [lindex $rp 0]
                    dl_append $rts $r
                    set found 0
                    if {$have_frames && $req_id in $done_ids &&
                        $req_id ni $fail_ids} {
                        set abs_r [expr {$ostart + $r}]
                        set claim -1
                        if {[dict exists $done_rel $req_id]} {
                            # Exact: the frame this DONE announced sits at
                            # request + rel_ms. Nearest unused, gated to
                            # 15 ms -- covers the <=4 ms of accumulated
                            # ms-rounding, rejects the 33 ms neighbor, so
                            # a frame missing from the log reads as
                            # unresolved instead of claiming its neighbor.
                            set expect \
                                [expr {$abs_r + [dict get $done_rel $req_id]}]
                            set best_dt 0
                            for {set i 0} {$i < $n_frames} {incr i} {
                                if {[lindex $used $i]} { continue }
                                set dt [expr {abs([lindex $frame_times $i] \
                                                      - $expect)}]
                                if {$claim < 0 || $dt < $best_dt} {
                                    set claim $i
                                    set best_dt $dt
                                }
                            }
                            if {$claim >= 0 && $best_dt > 15} { set claim -1 }
                        } else {
                            # Legacy files (no rel_ms): every grab was
                            # next-frame, so the old invariant holds --
                            # first unused frame captured at/after the
                            # request is the one.
                            for {set i 0} {$i < $n_frames} {incr i} {
                                if {[lindex $used $i]} { continue }
                                if {[lindex $frame_times $i] >= $abs_r} {
                                    set claim $i
                                    break
                                }
                            }
                        }
                        if {$claim >= 0} {
                            lset used $claim 1
                            dl_append $cts \
                                [expr {[lindex $frame_times $claim] - $ostart}]
                            dl_append $jps [dl_get $g:$bcol $claim]
                            set found 1
                        }
                    }
                    if {!$found} {
                        dl_append $cts -1
                        dl_append $jps [dl_clist]
                    }
                }
                dl_append $req_out $rts
                dl_append $cap_out $cts
                dl_append $jpg_out $jps
            }

            dl_set $predg:camera_req_t $req_out
            dl_set $predg:camera_cap_t $cap_out
            dl_set $predg:camera_jpeg $jpg_out
            return [list $predg:camera_req_t $predg:camera_cap_t \
                        $predg:camera_jpeg]
        }

        #
        # Decode a recorded extio analog stream (record_streams) per obs.
        #
        # varname is the block datapoint, e.g. extio/box02/state/ain/eye
        # (see ess/ain/recorded in the file for what was recorded). Each
        # record is a self-describing block: 12-byte header + scan-major
        # int16 samples (lib/extio-1.0.tm is the canonical decoder).
        # Sample k of a block is at block_time + k*interval_us.
        #
        # Returns two nested dynlists of length n_obs (persistent):
        #   times - float ms from obs onset, one per scan
        #   vals  - per obs: one DF_SHORT list per channel
        #
        method ain_samples_in_obs {varname} {
            set n_obs [dict get $meta n_obs]
            set obs {}
            for {set o 0} {$o < $n_obs} {incr o} { lappend obs $o }

            dl_local t_out [dl_llist]
            dl_local v_out [dl_llist]

            # the decoder is df::ain_obs_decode, shared with the trials step
            # (df::add_recorded_streams) so the two cannot disagree
            foreach row [df::ain_obs_decode $g $varname $obs] {
                lassign $row sample_t chans
                dl_local ot [dl_flist {*}$sample_t]
                dl_local ov [dl_llist]
                foreach samples $chans {
                    dl_local cv [dl_create short]
                    if {[llength $samples]} {
                        dl_fromString [binary format s* $samples] $cv
                    }
                    dl_append $ov $cv
                }
                dl_append $t_out $ot
                dl_append $v_out $ov
            }

            dl_set $predg:ain_t $t_out
            dl_set $predg:ain_v $v_out
            return [list $predg:ain_t $predg:ain_v]
        }

        method type_name {id} {
            dict get $type_names $id
        }
        
        method type_id {name} {
            dict get $type_ids $name
        }
        
        method subtype_id {type_name subtype_name} {
            set t [my evt $type_name]
            dict get $subtypes $t $subtype_name
        }
        
        method has_event_type {type_name} {
            if {[string is integer -strict $type_name]} {
                return [dict exists $type_names $type_name]
            }
            return [dict exists $type_ids $type_name]
        }
        
        method type_names {} {
            return $type_names
        }
        
        method type_ids {} {
            return $type_ids
        }
        
        method subtypes {{type_name ""}} {
            if {$type_name eq ""} {
                return $subtypes
            }
            set t [my evt $type_name]
            if {[dict exists $subtypes $t]} {
                return [dict get $subtypes $t]
            }
            return [dict create]
        }
    }
}

namespace eval df {
    
    # ========================================================================
    # Conversion Functions - Three Levels
    # ========================================================================
    
    #
    # Level 0: Raw - direct .ess to .dgz conversion, minimal processing
    # Preserves the event stream exactly as recorded (diagnostic only)
    #
    # Arguments:
    #   filepath  - Full path to source .ess file
    #   outpath   - Full path for output .dgz file
    #
    # Returns: output path on success
    #
    proc convert_raw {filepath outpath} {
        if {![file exists $filepath]} {
            error "Source file not found: $filepath"
        }
        
        # Read raw data
        set g [dslog::read $filepath]
        
        # Save compressed
        dg_write $g $outpath
        dg_delete $g
        
        return $outpath
    }
    
    #
    # Level 1: Obs - observation-period oriented structure via readESS
    # Organizes data by obs periods (sync-line bounded epochs)
    # This is the foundation for trial extraction and sync verification
    #
    # Arguments:
    #   filepath  - Full path to source .ess file
    #   outpath   - Full path for output .obs.dgz file
    #
    # Returns: dict with status, path, n_obs, size
    #
    proc convert_obs {filepath outpath} {
        if {![file exists $filepath]} {
            error "Source file not found: $filepath"
        }
        
        # Read with obs-period structure
        set g [dslog::readESS $filepath]
        set n_obs [dl_length $g:e_types]
        
        # Save compressed
        dg_write $g $outpath
        dg_delete $g
        
        return [dict create \
            status ok \
            path $outpath \
            n_obs $n_obs \
            size [file size $outpath]]
    }
    
    #
    # Level 2: Trials - full extraction with system/protocol extractors
    # This is the "analysis-ready" format users want
    #
    # Arguments:
    #   source_path - Full path to source file (.ess or .obs.dgz)
    #   outpath     - Full path for output .trials.dgz file
    #   args        - Additional arguments passed to extractor
    #
    # Returns: dict with status, path, n_trials, size, extractor info
    #
    proc convert_trials {source_path outpath args} {
        if {![file exists $source_path]} {
            error "Source file not found: $source_path"
        }
        
        # Determine source type and load accordingly
        if {[string match "*.obs.dgz" $source_path] || [string match "*obs/*.dgz" $source_path]} {
            # Load from obs
            set g [load_data_from_obs $source_path {*}$args]
        } else {
            # Load from ess (legacy path)
            set g [load_data $source_path {*}$args]
        }
        
        # Count trials
        set cols [dg_tclListnames $g]
        set n_trials 0
        if {[llength $cols] > 0} {
            set n_trials [dl_length $g:[lindex $cols 0]]
        }
        
        # Save compressed
        dg_write $g $outpath
        dg_delete $g
        
        return [dict create \
            status ok \
            path $outpath \
            n_trials $n_trials \
            size [file size $outpath]]
    }
    
    #
    # Generate output filename for conversion
    # 
    # Arguments:
    #   filepath  - Source .ess filepath
    #   level     - raw | obs | trials
    #   outdir    - Output directory
    #
    # Returns: Full output path
    #
    proc convert_outpath {filepath level outdir} {
        set base [file rootname [file tail $filepath]]
        # Strip any existing .obs or .trials suffix
        regsub {\.(obs|trials)$} $base {} base
        
        switch $level {
            raw {
                return [file join $outdir "${base}.raw.dgz"]
            }
            obs {
                return [file join $outdir "${base}.obs.dgz"]
            }
            trials {
                return [file join $outdir "${base}.trials.dgz"]
            }
            default {
                error "Unknown conversion level: $level (use raw, obs, or trials)"
            }
        }
    }
    
    #
    # Convert a file at specified level (convenience wrapper)
    #
    # Arguments:
    #   filepath  - Source .ess filepath
    #   level     - raw | obs | trials
    #   outdir    - Output directory
    #
    # Returns: Output filepath or result dict (for obs/trials)
    #
    proc convert {filepath level outdir} {
        file mkdir $outdir
        
        set outpath [convert_outpath $filepath $level $outdir]
        
        switch $level {
            raw {
                return [convert_raw $filepath $outpath]
            }
            obs {
                return [convert_obs $filepath $outpath]
            }
            trials {
                return [convert_trials $filepath $outpath]
            }
            default {
                error "Unknown conversion level: $level"
            }
        }
    }
    
    # ========================================================================
    # Code Generation for External Tools
    # ========================================================================
    
    #
    # Generate code snippet to load file(s) in external tools
    #
    # Arguments:
    #   filepaths - List of filepaths (can be .ess or .dgz)
    #   language  - python | r | matlab
    #
    # Returns: Code string
    #
    proc generate_load_code {filepaths language} {
        set code ""
        
        switch $language {
            python {
                set code "from dgread import dg_read\n\n"
                if {[llength $filepaths] == 1} {
                    set code "${code}data = dg_read('[lindex $filepaths 0]')\n"
                } else {
                    set code "${code}files = \[\n"
                    foreach p $filepaths {
                        set code "${code}    '$p',\n"
                    }
                    set code "${code}\]\n\n"
                    set code "${code}# Load all files\n"
                    set code "${code}data = \[dg_read(f) for f in files\]\n"
                }
            }
            
            r {
                set code "# library(dgread)  # if installed as package\n"
                set code "${code}# source('dgread.R')  # or source directly\n\n"
                if {[llength $filepaths] == 1} {
                    set code "${code}data <- dg_read('[lindex $filepaths 0]')\n"
                } else {
                    set code "${code}files <- c(\n"
                    foreach p $filepaths {
                        set code "${code}  '[string map {' \\'} $p]',\n"
                    }
                    set code "${code})\n\n"
                    set code "${code}# Load all files\n"
                    set code "${code}data <- lapply(files, dg_read)\n"
                }
            }
            
            matlab {
                set code "% Requires dgread.m in path\n\n"
                if {[llength $filepaths] == 1} {
                    set code "${code}data = dg_read('[lindex $filepaths 0]');\n"
                } else {
                    set code "${code}files = {\n"
                    foreach p $filepaths {
                        set code "${code}    '$p'\n"
                    }
                    set code "${code}};\n\n"
                    set code "${code}% Load all files\n"
                    set code "${code}data = cell(length(files), 1);\n"
                    set code "${code}for i = 1:length(files)\n"
                    set code "${code}    data{i} = dg_read(files{i});\n"
                    set code "${code}end\n"
                }
            }
            
            default {
                error "Unknown language: $language (use python, r, or matlab)"
            }
        }
        
        return $code
    }
}
