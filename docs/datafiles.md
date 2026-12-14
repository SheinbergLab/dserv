# Datafiles: .ess → obs → trials

ESS records each session into one `.ess` file (dslog). When the file
closes, dserv's `df` subprocess (`config/dfconf.tcl`, with
`lib/df-2.0.tm`) converts it in two stages:

| stage | makes | how |
|---|---|---|
| 1 | `NAME.obs.dgz` | `df::make_obs`: `dslog::readESS` on the `.ess`, written as is. One row per observation period (BEGINOBS to ENDOBS), with every datapoint logged inside it (`<ds>`/`<dst>`/`<dsn>` columns) and the rest in `<session>` columns |
| 2 | `NAME.trials.dgz` | `df::make_trials`: the system's extractor, `<ess_root>/<system>/<system>_extract.tcl`, plus the protocol's `<protocol>_extract.tcl` when there is one. One row per valid trial, the table dg_viewer and analysis read |

`ess_root` is `<system_path>/<project>`, for example `~/systems/ess`. An
extractor with `::<system>::extract_trials_from_obs` reads the obs DG.
Otherwise `df::load_data` reads the `.ess` again (`::<system>::extract_trials`
on a `df::File`). As of 2026-11 no system has the obs form, so every trials
file comes from the `.ess`.

Both stages write through a hidden `.part_NAME` file and a rename, so a
reader never sees half a file. The temporary name keeps the real
extension because `dg_write` decides by the extension whether to
compress.

After stage 2, df runs the system's analyzer if it has one. It exports
the files if auto-export is on, then deletes the trials file from its
work directory: obs DGs are the cache, and trials are always extracted
again from the current extractor. Work files live in
`<dserv>/work/{obs,trials}` (`/usr/local/dserv/work` when installed).
Exports go to `<export>/{ess,obs,trials}`, and from there to wherever
sessions are kept (`~/data/` on a dev Mac).

## extio streams in a file

Two declarations decide which extio streams a file carries, and
`::ess::file_open` records both:

| who decides | where | covers | if a name is missing |
|---|---|---|---|
| the experiment | `record_streams` param (system → protocol → variant) | analog groups | the file does not open |
| the rig | setting `extio record` (gear → extio, or the **log** column on `extio-config.html`) | analog groups, labelled DI lines, chord groups | the file opens; ESS warns, and the gear's extio light turns red |

Use the rig setting for something wired to the rig rather than needed by
one experiment, such as a photodiode on the screen or a trigger line. Names
are labels: an analog group's name, a DI line's label or a chord group's
name. Use `<box>/<name>` only when two live boxes announce the same name.
extioconf resolves the list against the live boxes into `extio/record`;
`file_open` reads that datapoint and never sends to extio.

- **Analog groups**, from either source, are matched the same way: one
  unbuffered record per block, inside each obs. `df::File
  ain_samples_in_obs` reads them. The number of samples in a block is the
  group's `batch` on the box (`extio-config.html`, analog groups); it is
  not a logging setting.
- **DI lines and chord groups** from the rig list are logged unbuffered
  and not obs-limited, the same as the `tlock din` input: every edge for
  the whole file. Edges between obs land in the obs DG's `<session>`
  columns. For a DI line, the box's `state/sync/*` and `state/in_obs` are
  logged too, so an edge time can be checked against the clock anchor it
  was mapped with.
- **The decode key** is `ess/ain/recorded`. Each analog entry has a
  `source` field (`param`, `rig` or `both`). `extio/record` is also in the
  file: it holds what the rig declared and how each name resolved,
  including names that did not resolve. So a missing photodiode can be
  read as "declared, box absent".

### In the trials DG

A system's extractor writes only the streams it knows by name, and no
extractor knows about a rig's photodiode. So after the system and protocol
extractors run, `df::add_recorded_streams` adds every stream the decode
keys name: the two above, and `tlock/din`, the input a Display++ trigger
output is wired to (setting `tlock din`, logged by `::ess::file_open` when
`tlock enabled` is on). It runs in all three extraction paths: `load_data`,
`load_data_from_obs` and `make_trials`. Rows are picked by the trials'
`obsid`.

| stream | columns | each row |
|---|---|---|
| analog group `G` | `G_t` | ms from obs onset, one per scan (block time + k × interval) |
| | `G_<label>` per channel (`G_ch<N>` if unlabelled) | raw counts, short |
| rig DI line / chord group `N` | `N_t`, `N` | each edge or event inside the obs, and its value |
| Display++ trigger input | `tlock_din_t`, `tlock_din` | the same, whatever the line is labelled |

- `tlock_din` is left out when `extio/record` already added the same
  line under its label. A `tlock/din` that did not resolve when the file
  opened adds nothing.
- Each edge marks the frame that carried a T-Lock packet reaching the
  panel, one refresh after stim2's swap. On the Display++ measured in
  2026-11 (session `..._2611181646`, photodiode at one screen position),
  the first light came 3.08 ± 0.08 ms after the edge. ESS's own stim-on
  event (for example SAMPLE ON) is logged as the swap completes, about 8
  ms (one refresh) before the edge and 11.1 ms before the light.

- `G` gets a `<box>_` prefix only when two boxes' groups share a name.
  Characters other than letters, digits and `_` become `_`.
- A column the extractor already wrote is kept. A system that handles a
  stream itself wins.
- A stream the key names but the obs DG does not carry gets empty lists in
  every row and a line on stdout. The trials stay rectangular, and the
  column still shows that the stream was declared.
- A failure in this step is printed, and the extractor's trials are
  written without the extra columns.
- Old files have no keys and come back unchanged.

`G_t` is as precise as the block times: microseconds with `df
wide_datafiles` on (the default), whole ms with it off. The decoder,
`df::ain_obs_decode`, is shared with `df::File ain_samples_in_obs`, so the
two cannot disagree. `tests/test_df_recorded_streams.tcl` builds a
synthetic obs DG and covers each case.

### Declared inputs: `input_NAME*`

A component that reads a subject's input device declares it with
`::ess::input_declare` (`lib/ess_inputs-1.0.tm`): its kind (`xy`, `axis`,
`pointer`, `dir8`, `buttons`), the datapoint carrying its samples, how a
record decodes, its frame (device or screen degrees), and the datapoints
holding its calibration and geometry. `::ess::file_open` records each one
by its kind's rule and writes the declarations as the decode key
`ess/inputs/recorded`:

- **continuous** inputs (`xy`, `axis`, `pointer`): obs-limited, unbuffered,
  every record, so each sample keeps its own time;
- **discrete** inputs (`dir8`, `buttons`) and side streams: the whole file,
  unbuffered, so the state at onset and an edge just after ENDOBS are kept;
- **config** datapoints: the whole file, re-emitted at open, so the file
  starts with the calibration in force and records every change.

An input nothing has published yet is recorded anyway (status `no_value`
in the key); the open is never refused for it.

**Device labels.** An input's name is what the component calls it (it
becomes a column name), which does not always say what the hardware is:
on one rig `slider` is an analog stick, on another a linear slider, and
`joystick` is the 8-sector reading of whatever answers it. A declaration's
`meta device` says it in words, and the GUIs, the stim2 mirror and the
trial viewer show it beside or instead of the name. It comes from, first
to last:

- the loaded system: `::ess::input_label NAME LABEL` in a protocol's init
  callback or a variant's `_init` (`::ess::input_label slider {linear
  slider}`). It is kept across re-declares of that name and goes with the
  system; an empty label removes it, and with no label the call returns
  the one in force;
- the rig, once for every system, in `local/rig.tcl`:
  `setting inputs labels {slider {analog stick} joystick {stick, 8 sectors}}`;
- a `-meta device` the component itself declared.

It is in `ess/inputs/declared` live and in `ess/inputs/recorded`, so a file
keeps the label it was recorded under (the `input_NAME` column's `meta`).

Declared so far: **`slider`** — the calibrated stick, pot or trackpad
(`slider/position`), declared by every component that reads it
(`slider_init`, the dial's stick sources, the analog joystick, roam's
`rate`, sling's `stick`), with `slider/full_scale` and `slider/settings`
as config and `slider/active`, `slider/swipe/*` as side streams
(`input_slider_active_t`, ...). A slider file from before this has
`slider/position` buffered ten samples to a record under one time.
**`dial`** — the dial's cursor (`ess/dial/pointer`, fields `x y show band`,
degrees about the screen center), declared by `dial_init` with
`derived_from` naming the device(s) its sources read (`slider`, `touch`,
`mouse`, `joystick`). Config: `ess/dial/geometry` ("center,halfwidth,radius")
and `ess/dial/params` (a flat dict of every effective dial option, scales
included). Side stream `commit` (`ess/dial/commit`, "angle_rad source" at
the dial's report time); its columns hold the angle — the source is in the
obs DG's `<ds>ess/dial/commit`.
**`joystick`** — a `dir8` on `ess/joystick/dir` (sector 0-7 clockwise from
up, -1 centered), declared by `joystick_init` for every transport, with
side streams `value` (`ess/joystick/value`: the canonical up=1 down=2
left=4 right=8 nibble on box and analog, the raw rig value on legacy) and
`response` (`ess/joystick/response`, an event). The meta names the
transport and its group or tuning; on the legacy transport `dir` never
updates, and the meta says so.
**`button_<chan>`** — one `buttons` input per channel on `ess/button/<chan>`
(field `pressed`, 0/1), declared by `button_init`, the meta naming what
drives it (`box_group` + label, `box_di`, `joystick` bit, `gpio` pin, or
`none`). Both are host-stamped ESS-level streams; a box's own box-stamped
edges are recorded only by `extio record`. `dir8` and `buttons` columns are
long.
**`touch`** — the touchscreen's raw stream, `mtouch/event` (`short[3]`
`x y type` in screen pixels, origin top left, y down; type 0 press, 1 drag,
2 release), declared by `touch_init` and the sling's touch source. Config:
`ess/screen_w|h` and `ess/screen_halfx|halfy`, so a reader converts as
`touch_pixels_to_deg` does: `x_deg = (x - w/2)·2·halfx/w`,
`y_deg = (h/2 - y)·2·halfy/h`, with integer halves. The TOUCH events are
unchanged; this is every press, drag and release beside them.
**`mouse`** — `mouse/event` (`short[3]`, type 3 is a hover move), declared
by the dial's and the sling's mouse sources, with `mouse/event/range` as
config. Touch and mouse are *sparse*: no value at file open is normal and
not warned about.
**`roam`** — the roamed agent's pose, `ess/roam/pos` (`float[3]` `x y t`,
degrees about the screen center; `t` = ms since `roam_start`), declared by
`roam_init`, derived from the stick (`rate`) or the joystick (`sectors`).
It is logged as it always was, obs-limited with a 120-byte buffer, and
declares `-time_field t`, so `input_roam_t` times each sample of a buffered
record by its own `t` (the record's time plus the offset from its first
sample) and `t` gets no column of its own. Config `ess/roam/layout`,
`ess/roam/sources`; side streams `regions` and `wall`. The arena
(`ess/roam/geometry`) stays obs-limited in the obs DG rather than config.
**`sling`** — the live pull, `ess/sling/pull` (`dx dy vx vy frac show`,
degrees from the anchor), declared by `sling_init`, with
`ess/sling/geometry` and `ess/sling/sources` as config and side streams
`release` (an event, `"vx,vy,dx,dy,frac,source"`) and `state` (the state
word). Before this the framework recorded none of the sling.

**In dg_viewer** (`www/js/input_view.js`) these columns are drawn without
a render server or a plugin, from the descriptor alone. Each input gets a
lane under the eye trace (or under the event strip) on the trial's time
axis: 2-D and 1-D values as sample-and-hold traces, a `dir8` as direction
segments, `buttons` as bars, event side streams as ticks, 0/1 states as
shading, other states as labels where they change. When nothing else
claims the world panel (no plugin, no stim2 clip), the 2-D inputs (`xy`,
`pointer`) are drawn there in their own planes: screen inputs in degrees
share one screen (touch pixels join it when the descriptor carries
`ess/screen_w|h|halfx|halfy`); anything else gets its own plane, the stick
inside its `full_scale` circle. Each shows its path over the trial, its
position at the playhead and its events where they happened. A field
named `show` hides the samples where it is 0; one named `type` (0 press,
1 drag, 2 release) breaks a gesture's path between strokes. The
**inputs** switch in the controls bar turns both off.

`add_recorded_streams` then adds, for each declared input `NAME`:

| column | each row |
|---|---|
| `input_NAME` | a JSON object: `kind`, `frame`, `fields`, `stream`, `units`, `timestamps`, `owners`, `derived_from`, `status`, `meta`, `side` (role → column base), `events` (the side roles that are events) and `config`: each config datapoint's value in force at the obs onset |
| `input_NAME_t` | ms from obs onset, one per sample |
| `input_NAME_<field>` | one column per declared field (`x`, `y`, `dir`, ...): float, or long for int-encoded `dir8`/`buttons` |
| `input_NAME_<role>_t`, `input_NAME_<role>` | each side stream (`engaged`, `commit`, ...) that has records in the file: the first number of each record, float -- or, for a stream with any record whose first field is not a number (a state word, a comma-joined release), the whole record, string |

- A discrete input's and a side stream's rows start with the state at
  onset, the last record before the obs, at its own negative time, and run
  to the next obs's onset. A side role declared as an *event*
  (`input_declare -events`: the dial's `commit`, the slider's
  `swipe_angle` and `swipe_mag`) has no state at onset: its rows hold only
  the trial's own records.
- Text records are split on the declared separator; a record whose fields
  are not numeric is skipped. A binary record holding several samples (a
  buffered match) gives each sample the record's time.
- An extractor's `input_NAME_t` or `input_NAME` column wins, as above.

`docs/input_components_audit.md` is the background: what each component
records and why the registry exists. `tests/test_df_inputs.tcl` covers the
cases on a synthetic obs DG; `tests/test_ess_inputs.tcl` covers the
declarations and the logger rules.

### Display times: `<event>_flip`, `<event>_light`, `display_ok`

An event a system puts in an action after a `!` command (`my sample_on`,
then `evt_put SAMPLE ON [now]`) is linked to that command by ESS: an
`ess/evt_display` record in its obs carries the command's swap and the
flip stim2 reported. With the rig's photodiode patch on, `photo/pair` says
when that swap's light came (`docs/photo_processor.md`). In the same step,
`df::add_display_times` adds for each linked event name `N`
(`type_subtype` in lower case: `sample_on`):

| column | each row |
|---|---|
| `N_flip` | ms from obs onset: the flip of the frame that showed it. Meaningful when stim2's host shares dserv's clock (the same host, or PTP); NaN where stim2 has no flip time (glfinish on a Mac) |
| `N_light` | ms from obs onset: the light's 50% point under the photodiode, late lights included. NaN when the frame never lit or no patch was drawn. Only in files with a photodiode (any `photo/pair` or `photo/verify` record); left out otherwise, where every row would be NaN |
| `display_ok` | 1 every linked event in the trial was lit; 0 one was dark, late (lit, its `N_light` filled, at another latency than the session's) or on a swap with no patch change; -1 nothing to judge (no linked event, or no photodiode in the file) |

- One float per trial: the event's first occurrence in the obs (a line
  on stdout says when there were more), NaN where it did not occur.
- The event's own time (the extractor's `sample_on`) is unchanged. It is
  when ESS put the event, just after the `!` reply, so `N_flip` is a
  little before it and `N_light` after.
- Every event after the command in the action is linked, so an action
  that ends a trial after a `!` command (`CHOICES OFF`, then `ENDTRIAL
  ABORT`) gives both columns. An event before the action's first `!`
  command, in a transition or in a callback is not linked;
  `::ess::evt_put_shown` links one to the last `!` command sent anywhere.
- A link record is placed in its trial by its own time, from the obs
  DG's `file_t0_us`, `obs_start_us` and `e_times`, not by the obs it was
  written in. An event put in the action that starts a trial can have its
  record written before the logger opens the obs. On a box-synced rig,
  match_to_sample's `SAMPLE ON` (about 18 ms after BEGINOBS) lands between
  obs every trial. A DG without those columns falls back to the obs each
  record is in.
- The light is joined by swap from wherever its record is in the file.
  ESS holds ENDOBS so a trial's lights are normally inside it
  (`docs/photo_processor.md`, "The ENDOBS hold"), but a hold cut short
  by an event leaves the last one outside.
- A column the extractor already wrote is kept.
  `tests/test_df_display_times.tcl` covers each case.

## Wide types: `df wide_datafiles`

dslog reads 64-bit datapoints narrowed to 32-bit types unless
`dslog::wideTypes 1` is set. With it off, a 64-bit datapoint keeps its
columns but **loses every value**. The main case is `stim/frame` (int64),
which stim2's frame-locked replay and the render server need. The
setting is `df wide_datafiles`, on by default since dserv 0.60.16. A
file converted with it off has empty `stim/frame` columns. The render
server answers 422 for such a session ("converted with the rig's df
wide_datafiles off"), and dg_viewer's stim2 checkbox reads "stim2: no
clip".

The `.ess` keeps full precision either way, so converting again with
wide types on fixes such a file. Wide DGs need current readers: dlsh
0.17 or later, dgread 1.2.2 or later, and a rebuilt MATLAB MEX and dgview.

## Converting again

**For a session df knows** (one in its catalog, `db/datafiles.db`), use
the **data_manager** page: right-click the file and choose
**Reprocess**. That is `reprocess_datafile` in the df subprocess, which
deletes the work copies and runs both stages again with the rig's
current settings and extractor. The same can be sent by hand:

```bash
essctrl -c 'send df {reprocess_datafile NAME.ess}'
```

```bash
essctrl -c 'send df {reextract_trials NAME.ess}'
```

`reextract_trials` runs stage 2 only, from the obs DG already in the
work directory. `reextract_system SYSTEM` does that for every file of the
system last extracted with an older version of its extractor. Both write into df's
work directory. Copies already exported elsewhere are not touched.

**For files df does not manage** (exported copies in `~/data/obs`,
another rig's files, a machine with no dserv running), use
`tools/dfconvert/dfconvert.tcl`. It runs the same `df::make_obs` and
`df::make_trials`, outside dserv:

```bash
dlsh tools/dfconvert/dfconvert.tcl -obs ~/data/obs -trials ~/data/trials data/essdat/NAME.ess
```

| option | |
|---|---|
| `-obs DIR` | where the obs DGs go (required) |
| `-trials DIR` | also extract trials, into DIR |
| `-trials-only` | stage 2 only, from the obs DGs already in `-obs DIR` |
| `-ess-root DIR` | the extractors' ESS root (default `~/systems/ess`) |
| `-narrow` | wide types off, as df does with `wide_datafiles` off (only to reproduce that) |
| `-lib DIR` | where `df-2.0.tm` is (default this checkout's `lib/`, else `/usr/local/dserv/lib`) |

Existing files are replaced, each only once its new one is written.
Each line reports the obs periods, the `stim/frame` records found inside
them (0 means a narrow conversion), and the trials count. It exits with
status 1 when any file failed. Run it with `/usr/local/bin/dlsh`; the
Mac's `tclsh9.0` has no dlsh.

A session with no valid trials makes no trials file. The extractor may
fail there with an error (planko's ends in `dl_unpack: bad operand`),
just as it does in df.

## Is this file narrow?

```tcl
set g [dg_read NAME.obs.dgz]
expr {[dl_exists $g:<ds>stim/frame] && [dl_length [dl_unpack $g:<ds>stim/frame]] == 0}
```

A result of 1 means a narrow conversion: the frames are in the `.ess`
but not in this DG. stim2's `replay::load` reports the same thing as
`obs_frames_narrow`.

## History

- 2026-11-12: the 28 `human_planko_dropHazard_*_{FIX,FREE}` sessions in
  `~/data/obs` were narrow. They were converted again from
  `data/essdat/*.ess` (77,000 to 140,000 frames each), and their trials
  extracted again with the same rows and columns as before.
