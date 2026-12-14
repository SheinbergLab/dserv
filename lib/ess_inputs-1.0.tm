# -*- mode: tcl -*-
#
# ess_inputs-1.0.tm
#
# The input registry: what a data file needs to know about the subject's
# input devices to decode and draw them offline.
#
# A component that READS a device declares it here -- the slider, the dial,
# the joystick, buttons, touch -- with the datapoint that carries its
# samples, how a record decodes, what frame its values are in, and which
# datapoints hold its calibration and geometry. ::ess::file_open then
# records every declared input by one rule per kind, and writes the
# declarations into the file as ess/inputs/recorded: the decode key, read by
# df::add_recorded_streams to add generic trials columns and by the replay
# and viewer tools to draw each kind. Nothing downstream needs to know which
# protocol made the file.
#
# docs/input_components_audit.md is why: before this, what reached a file
# depended on which init a protocol happened to call or what its stim script
# happened to bind, and no calibration reached it at all.
#
# Kinds (a closed set: each is something the viewer knows how to draw):
#
#   xy       2-D continuous, device frame (an analog stick, a trackpad)
#   axis     1-D continuous, device frame (a pot)
#   pointer  2-D continuous, screen degrees (touch, mouse, a dial cursor)
#   dir8     8-way direction: -1 center, 0-7 clockwise from up
#   buttons  a set of on/off channels
#
# Recording rule per kind (see input_log_matches):
#
#   continuous (xy axis pointer)  obs-limited, unbuffered, every record.
#       Unbuffered because the logger's buffer concatenates successive
#       records and keeps only the first one's timestamp, which throws away
#       the per-sample time a box stamps.
#   discrete (dir8 buttons)       NOT obs-limited, unbuffered: the extio
#       record digital policy -- an edge just after ENDOBS is still data,
#       and the state at onset is the last edge before it.
#   config datapoints             NOT obs-limited, unbuffered, and re-emitted
#       into the file at open, so the file starts with the calibration in
#       force and records every change after.
#
# An input whose stream has no value at open is recorded anyway, with status
# no_value: event-driven devices (buttons, touch, an untouched virtual
# slider) cannot be judged live before they are used, and a response device
# that is truly absent already fails at init or arm. This never refuses an
# open; that is record_streams' contract, for streams an experimenter named.
#
# Same `namespace eval ess` as ess-2.0.tm; this module never requires ess.

package provide ess_inputs 1.0

namespace eval ess {

    # name -> declaration dict (see input_declare)
    variable inputs_declared
    if { ![info exists inputs_declared] } { set inputs_declared [dict create] }

    # name -> device label set by the loaded system (input_label); cleared
    # with the system by inputs_clear
    variable input_labels
    if { ![info exists input_labels] } { set input_labels [dict create] }

    variable input_kinds {xy axis pointer dir8 buttons}

    # per-kind defaults: fields, encoding, frame, continuous
    variable input_kind_defaults {
        xy      {fields {x y}  encoding float frame device continuous 1}
        axis    {fields {v}    encoding float frame device continuous 1}
        pointer {fields {x y}  encoding float frame screen continuous 1}
        dir8    {fields {dir}  encoding int   frame device continuous 0}
        buttons {fields {mask} encoding int   frame device continuous 0}
    }

    ########################################################################
    # ::ess::input_declare name kind ?option value ...?
    #
    #   -stream dp        REQUIRED. The datapoint carrying the samples.
    #   -fields {f ...}   field names in record order (default by kind:
    #                     xy {x y}, axis {v}, pointer {x y}, dir8 {dir},
    #                     buttons {mask}).
    #   -width n          values per sample in a binary record (default the
    #                     number of fields). A 1-D pot still publishes an
    #                     {x y} pair: axis, -fields v, -width 2 reads the
    #                     first of each pair. Text records keep their first
    #                     fields whatever the width.
    #   -encoding e       float | int | text (default by kind). float/int:
    #                     a binary record, one value per field. text: a
    #                     string split on -sep.
    #   -sep c            separator for text records (default a space)
    #   -frame f          device | screen (default by kind)
    #   -units u          what the values are in: deg, px, slider, ...
    #   -timestamps t     box | host: who stamped the records (default host)
    #   -config {dp ...}  datapoints holding calibration or geometry
    #                     (slider/full_scale, ess/dial/geometry, ...):
    #                     recorded for the whole file and re-emitted at open
    #   -side {role dp ...}  related discrete streams, by role (engaged,
    #                     commit, select): recorded like dir8/buttons
    #   -events {role ...}   the side roles that are EVENTS (a commit, a
    #                     swipe's angle) rather than states (engaged): a
    #                     trial gets only its own records of them, not the
    #                     last one before onset as the state in force
    #   -bufsize n        log a continuous stream BUFFERED, n bytes a
    #                     record -- only for a payload that carries each
    #                     sample's own time (roam's pose), which -time_field
    #                     names; default 0, unbuffered
    #   -time_field f     the field holding each sample's own time, in ms
    #                     (any origin): a reader times a buffered record's
    #                     later samples from it rather than giving them all
    #                     the record's time
    #   -sparse 0|1       the stream publishes only when the subject acts
    #                     (touch, mouse): no value at open is normal, so it
    #                     is not warned about (default 0)
    #   -meta dict        static description, flat: key -> value (labels,
    #                     a bit map, the sector convention, a map's gain).
    #                     meta device is the hardware in words; input_label
    #                     sets it from outside the component (below)
    #   -derived_from n   the declared input this one is computed from
    #                     (a dial cursor from a stick)
    #   -owner o          who declared it: slider, dial, joystick, buttons,
    #                     touch, roam, sling, protocol (default protocol).
    #
    # One device can have several readers -- the stick is read by the
    # slider, the dial, the analog joystick, roam and sling -- and each
    # declares it. So a declaration has OWNERS: declaring a name again
    # replaces its description but adds the owner, and input_retract_owner
    # drops one owner, forgetting the input only when none is left. A
    # component's init can therefore declare unconditionally and its deinit
    # retract unconditionally. Returns the name.
    ########################################################################
    proc input_declare { name kind args } {
        variable inputs_declared
        variable input_kinds
        variable input_kind_defaults

        if { ![regexp {^[A-Za-z][A-Za-z0-9_]*$} $name] } {
            error "::ess::input_declare: name '$name' must be a letter then\
                   letters, digits or _ (it becomes a column name)"
        }
        if { $kind ni $input_kinds } {
            error "::ess::input_declare $name: kind '$kind' is not one of\
                   [join $input_kinds {, }]"
        }
        if { [llength $args] % 2 } {
            error "::ess::input_declare $name: options must be -option value pairs"
        }
        set k [dict get $input_kind_defaults $kind]
        set d [dict create kind $kind stream "" \
                   fields [dict get $k fields] \
                   encoding [dict get $k encoding] sep " " \
                   frame [dict get $k frame] units "" timestamps host \
                   config {} side {} events {} meta {} derived_from "" \
                   owner protocol width "" sparse 0 bufsize 0 time_field ""]
        foreach { opt v } $args {
            switch -- $opt {
                -stream       { dict set d stream $v }
                -fields       { dict set d fields $v }
                -encoding     { dict set d encoding $v }
                -sep          { dict set d sep $v }
                -frame        { dict set d frame $v }
                -units        { dict set d units $v }
                -timestamps   { dict set d timestamps $v }
                -config       { dict set d config $v }
                -side         { dict set d side $v }
                -events       { dict set d events $v }
                -sparse       { dict set d sparse [expr {$v ? 1 : 0}] }
                -bufsize      { dict set d bufsize $v }
                -time_field   { dict set d time_field $v }
                -meta         { dict set d meta $v }
                -derived_from { dict set d derived_from $v }
                -owner        { dict set d owner $v }
                -width        { dict set d width $v }
                default {
                    error "::ess::input_declare $name: unknown option '$opt'"
                }
            }
        }
        if { [dict get $d stream] eq "" } {
            error "::ess::input_declare $name: -stream is required"
        }
        # canonical lists: a multi-line literal at the call site must not
        # carry its newlines and indentation into the file's key
        foreach opt {fields config side events meta} {
            if { [catch { dict set d $opt [list {*}[dict get $d $opt]] }] } {
                error "::ess::input_declare $name: -$opt is not a list"
            }
        }
        if { [dict get $d encoding] ni {float int text} } {
            error "::ess::input_declare $name: -encoding must be float, int or text"
        }
        if { [dict get $d frame] ni {device screen} } {
            error "::ess::input_declare $name: -frame must be device or screen"
        }
        if { [dict get $d timestamps] ni {box host} } {
            error "::ess::input_declare $name: -timestamps must be box or host"
        }
        if { ![llength [dict get $d fields]] } {
            error "::ess::input_declare $name: -fields cannot be empty"
        }
        if { [dict get $d width] eq "" } {
            dict set d width [llength [dict get $d fields]]
        } elseif { ![string is integer -strict [dict get $d width]] ||
                   [dict get $d width] < [llength [dict get $d fields]] } {
            error "::ess::input_declare $name: -width must be an integer, at\
                   least the number of fields"
        }
        if { ![string is integer -strict [dict get $d bufsize]] ||
             [dict get $d bufsize] < 0 } {
            error "::ess::input_declare $name: -bufsize wants a byte count"
        }
        if { [dict get $d time_field] ne "" &&
             [dict get $d time_field] ni [dict get $d fields] } {
            error "::ess::input_declare $name: -time_field must be one of\
                   its fields"
        }
        if { [dict get $d bufsize] > 0 && [dict get $d time_field] eq "" } {
            error "::ess::input_declare $name: -bufsize needs a -time_field:\
                   buffering keeps only a record's first time"
        }
        if { [llength [dict get $d side]] % 2 } {
            error "::ess::input_declare $name: -side wants role dp pairs"
        }
        foreach role [dict get $d events] {
            if { ![dict exists [dict get $d side] $role] } {
                error "::ess::input_declare $name: -events: '$role' is not\
                       a -side role"
            }
        }
        if { [llength [dict get $d meta]] % 2 } {
            error "::ess::input_declare $name: -meta wants a flat key value dict"
        }
        dict set d continuous [dict get $k continuous]
        # owners: this one plus any the name already had
        set owners [list [dict get $d owner]]
        if { [dict exists $inputs_declared $name] } {
            set owners [lsort -unique [concat \
                [dict get $inputs_declared $name owners] $owners]]
        }
        dict unset d owner
        dict set d owners $owners
        dict set inputs_declared $name $d
        inputs_publish
        return $name
    }

    # The declarations as they stand, live, for a reader that is not a data
    # file: ess/inputs/declared, {version 1 inputs {NAME {kind .. stream ..
    # fields .. config {dp ...} side {role dp ...} ...}}} -- the dicts
    # input_declare keeps, config as the datapoints to read, not their
    # values. A live overlay (stim2's mirror, tools/lib/inputlay.tcl)
    # follows it to know what to subscribe to and how to decode it.
    # Republished on every declare and retract, so it is never stale.
    proc inputs_publish { args } {
        catch { dservSet ess/inputs/declared \
                    [dict create version 1 inputs [inputs_labeled]] }
    }

    ########################################################################
    # ::ess::input_label name ?label?
    #
    # What the device behind an input IS, in words, for the people looking
    # at it: the slider might be "analog stick" on one rig and "linear
    # slider" on another, and the joystick "analog stick, 8 sectors". The
    # name stays what the component calls it (it is a column name); the
    # label goes into the declaration as meta device, which the GUIs, the
    # mirror's overlay and the viewer show beside or instead of the name.
    #
    # Set from a protocol's init callback or a variant's _init: a label is
    # kept for the name across re-declares (the dial rebuilt on a mode
    # change, a re-init) and goes with the system (inputs_clear). The name
    # need not be declared yet. An empty label removes it. With no label,
    # returns the one in force.
    #
    # Below that, a rig can name its hardware once for every system, in
    # local/rig.tcl:  setting inputs labels {slider "linear slider"}
    # A system's label wins over the rig's; a -meta device the component
    # declared is the last resort.
    ########################################################################
    proc input_label { name args } {
        variable input_labels
        if { [llength $args] > 1 } {
            error "::ess::input_label: wants name ?label?"
        }
        if { ![llength $args] } { return [input_label_of $name] }
        set label [string trim [lindex $args 0]]
        if { $label eq "" } {
            dict unset input_labels $name
        } else {
            dict set input_labels $name $label
        }
        inputs_publish
        return $label
    }

    # the label in force for a name: the system's, then the rig's, else ""
    proc input_label_of { name } {
        variable input_labels
        if { [dict exists $input_labels $name] } {
            return [dict get $input_labels $name]
        }
        if { [llength [info commands ::settings::get]] &&
             ![catch { ::settings::get inputs labels } rig] &&
             ![catch { dict exists $rig $name } has] && $has } {
            return [dict get $rig $name]
        }
        return ""
    }

    # the declarations with each label in force as meta device
    proc inputs_labeled {} {
        variable inputs_declared
        set out $inputs_declared
        dict for { n d } $inputs_declared {
            set label [input_label_of $n]
            if { $label ne "" } {
                dict set out $n meta [dict replace [dict get $d meta] device $label]
            }
        }
        return $out
    }

    # the rig's labels: a flat dict of input name -> label
    proc input_labels_norm { v } {
        if { [catch { dict size $v }] } {
            error "inputs labels: want a flat list of name label pairs"
        }
        set out [dict create]
        dict for { n l } $v {
            if { [string trim $l] ne "" } { dict set out $n [string trim $l] }
        }
        return $out
    }
    if { ![catch { package require settings }] &&
         [llength [info commands ::settings::declare]] } {
        catch {
            settings::declare inputs labels -default "" \
                -validate ::ess::input_labels_norm \
                -doc "what each input's device is, in words, as name label\
                      pairs (slider {linear slider}); shown by the GUIs, the\
                      mirror and the viewer. A system's ::ess::input_label\
                      wins over it." \
                -apply {::ess::inputs_publish}
        }
    }

    # Forget one input. A name never declared is not an error: deinits run
    # redundantly (input_reset).
    proc input_retract { name } {
        variable inputs_declared
        if { [dict exists $inputs_declared $name] } {
            dict unset inputs_declared $name
            inputs_publish
        }
        return
    }

    # Drop one component from every input it declared, forgetting an input
    # when it was the last owner -- what a deinit calls.
    proc input_retract_owner { owner } {
        variable inputs_declared
        set before $inputs_declared
        dict for { n d } $inputs_declared {
            set owners [dict get $d owners]
            set i [lsearch -exact $owners $owner]
            if { $i < 0 } continue
            set owners [lreplace $owners $i $i]
            if { [llength $owners] } {
                dict set inputs_declared $n owners $owners
            } else {
                dict unset inputs_declared $n
            }
        }
        if { $inputs_declared ne $before } { inputs_publish }
        return
    }

    # Forget everything: input_reset calls this after the component deinits,
    # so a protocol's own declarations do not outlive its system either.
    proc inputs_clear {} {
        variable inputs_declared
        variable input_labels
        set inputs_declared [dict create]
        set input_labels [dict create]
        inputs_publish
        return
    }

    # The declarations: one (its dict) or all (name -> dict), with the
    # labels in force as meta device.
    proc input_declared { {name ""} } {
        set all [inputs_labeled]
        if { $name eq "" } { return $all }
        if { ![dict exists $all $name] } { return "" }
        return [dict get $all $name]
    }

    ########################################################################
    # input_log_matches filename
    #
    # Called by ::ess::file_open after its fixed matches and before the
    # system's file_open callback (so a protocol can still replace a match,
    # as it can any other). Adds a logger match for every declared input's
    # stream, side streams and config datapoints, by the rules in the header,
    # and sets ess/inputs/recorded -- the declarations plus how each was
    # recorded and whether it had a value -- matched unbuffered for the whole
    # file. Returns the datapoints to re-emit into the file once every match
    # is in (the config datapoints that exist, then the key itself).
    #
    # Key layout (a Tcl dict, like ess/ain/recorded):
    #   version 1
    #   inputs  { NAME {kind .. stream .. fields .. width .. encoding ..
    #                   sep .. frame .. units .. timestamps .. config ..
    #                   side .. meta .. derived_from .. owners .. continuous ..
    #                   obs_limited 0|1 status live|no_value
    #                   missing_config {dp ...}} ... }
    ########################################################################
    proc input_log_matches { filename } {
        set reemit {}
        set out [dict create]
        set matched {}
        dict for { name d } [inputs_labeled] {
            set dp [dict get $d stream]
            set obs [dict get $d continuous]
            if { $dp ni $matched } {
                set buf [expr {$obs && [dict exists $d bufsize] ?
                               [dict get $d bufsize] : 0}]
                dservLoggerAddMatch $filename $dp $obs $buf 1
                lappend matched $dp
            }
            foreach { role sdp } [dict get $d side] {
                if { $sdp ni $matched } {
                    dservLoggerAddMatch $filename $sdp 0 0 1
                    lappend matched $sdp
                }
            }
            set missing {}
            foreach cdp [dict get $d config] {
                if { $cdp ni $matched } {
                    dservLoggerAddMatch $filename $cdp 0 0 1
                    lappend matched $cdp
                }
                if { [dservExists $cdp] } {
                    if { $cdp ni $reemit } { lappend reemit $cdp }
                } else {
                    lappend missing $cdp
                }
            }
            set status [expr {[dservExists $dp] ? "live" : "no_value"}]
            set sparse [expr {[dict exists $d sparse] && [dict get $d sparse]}]
            if { $status ne "live" && $obs && !$sparse } {
                catch {
                    ess_warning "input $name: nothing has published $dp yet --\
                                 recorded anyway, but this file may have no\
                                 samples of it" "inputs"
                }
            }
            if { [llength $missing] } {
                catch {
                    ess_warning "input $name: no value for\
                                 [join $missing {, }] -- the file cannot\
                                 scale or place this input" "inputs"
                }
            }
            dict set d obs_limited $obs
            dict set d status $status
            dict set d missing_config $missing
            dict set out $name $d
        }
        dservSet ess/inputs/recorded [dict create version 1 inputs $out]
        dservLoggerAddMatch $filename ess/inputs/recorded 0 0 1
        lappend reemit ess/inputs/recorded
        return $reemit
    }
}
