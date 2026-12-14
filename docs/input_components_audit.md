# Input components audit

Status: audit, 2026-12-13. Read-only survey of the ESS input components as
they stand, written as the basis for an **input registry**: each component
declares itself (kind, datapoint, decoding, calibration, geometry), ESS
records what is declared, and offline tools (df extraction, the stim2 replay
and dg_viewer) can decode and draw any input without knowing the protocol.

The motivating case: the motiondir joystick sessions. The analog stick is in
those files only because `motiondir_stim.tcl` happens to `stim::bind
ess/slider_pos`; its full-scale is not in the file at all, and a sister
protocol (targets) using the same stick records nothing of it.

Paths are relative to this repo unless prefixed. `S:` is
`~/systems/ess`, `stim2:` is the stim2 repo. Short names:
**T** `lib/ess_transports-1.0.tm`, **D** `lib/ess_dial-1.0.tm`,
**E** `lib/ess-2.0.tm`, **SC** `config/sliderconf.tcl`.
Line numbers are as of this date.

---

## 1. Summary

Five structural problems, each of which a registry fixes by construction:

1. **Recording is incidental, not declared.** What reaches a data file
   depends on which init a protocol happened to call (`slider_active`,
   `touch_active`), whether its stim script binds a datapoint, or whether
   the rig lists a stream in `extio record`. Several components in active
   use record nothing (§2).
2. **Calibration never reaches the file.** `slider/full_scale`, the slider
   cal, the dial geometry, touch rotation/pixel grid, button label maps —
   none are recorded, so recorded streams cannot be decoded or scaled
   offline (§3).
3. **One fact, many datapoints and formats.** The stick is published twice
   per sample (`slider/position` binary, `ess/slider_pos` text); touch has
   three press channels with different gating; `ess/joystick/value` means
   two things; separators are commas, spaces or Tcl lists by accident (§4).
4. **Shared state is read ad hoc.** `slider/full_scale` is consumed by six
   places with three different policies (require, learn, skip); the
   pixel→degree transform exists in six copies (§4).
5. **Lifecycle gaps.** Handlers that replace each other (`dpointSetScript`),
   deinits that don't undo inits, flags that outlive their system (§5).

---

## 2. What reaches the data file today

| Component | In use by | Recorded today | Gap |
|---|---|---|---|
| Slider (`slider_init`) | steer, chain, ricochet, motionpatch, mp_pulsed | `slider/position`, `slider/raw` (obs-limited, **80-byte buffer**), `slider/settings` (E:4538-4546) | Buffer fuses ~10 samples per record keeping only the first timestamp — the box stamps SC works to preserve are discarded (`S:planko/planko_extract.tcl:414-416` notes "values only"). `slider/settings` is matched but never re-emitted after open, so it is missing unless it changes mid-file. No `full_scale`, no `slider/active`, no `slider/swipe/*`. |
| Slider read *without* `slider_init` | dial `rate`/`ring`/`threshold`, `joystick_init analog`, `roam rate`, `sling stick` | **nothing** of the stick | motiondir survives only via its stim bind of `ess/slider_pos` (text, host-stamped); **targets and forage record no stick at all**. |
| Dial | motiondir, targets, ricochet, chain, motionpatch, mp_pulsed | `ess/dial/pointer` — only because every current stim script `stim::bind`s it (E:4475-4479) | `ess/dial/geometry` never recorded; tolerance, mouse scale, stick scales never published; no commit event (protocols invent their own: `SWIPE COMMIT`, `ess/motiondir/choice`, `RESP/DECIDE`); `dial_source` (which input committed) is read by nothing. |
| Joystick (digital) | targets, motiondir, forage, many legacy GPIO protocols | chord group only if the rig's `extio record` lists it (E:4611-4618) | `ess/joystick/*`, `joystick/value` never logged. Group bit→label map (`/pins`, `state/label/*`) not logged, so a recorded bitmask is undecodable without outside knowledge. |
| Buttons | launch, planko, transsacc, pursuit, hapticvis, door, chain | DI line / group only via `extio record` | `ess/button/*` never logged; GPIO buttons cannot be recorded at all; host-stamped `ess/button/<chan>` loses the on-box onset. |
| Touch | match_to_sample family, detection, door, chain, ricochet | TOUCH events (pixels, obs only, PRESS/RELEASE debounced 15 ms, MOVE not) | `mtouch/touchvals` match records nothing — nothing publishes it. No pixel grid, rotation, or which writer (panel / stim2 bridge / web / simulate) produced the event. |
| Mouse | bounce, ricochet_mouse, dial/sling `mouse` | nothing | `mouse/event` never logged. |
| Trackpad | slider `trackpad` source | as slider (when `slider_init`) | no `slider/raw` from the trackpad path. |
| Roam | forage | `ess/roam/pos` (fff, buffered 120 B — sized to whole poses, carries own t), `layout`, `geometry` (obs-limited, re-emitted), `regions` (E:4549-4579) | **The model to copy.** Missing: `wall`, `sources`, rate/scale params. |
| Sling | sling target / training | nothing at framework level (the module header says `release` "belongs in the data file", `lib/ess_sling-1.0.tm:70-71`) | Protocols add their own unlimited matches. |

Precedents already in the codebase that the registry should follow:

- `ess/ain/recorded` — a decode key written into every file (E:4602) and
  read by `df::add_recorded_streams` (`lib/df-2.0.tm:530-560`) to add
  generic trials columns **with no extractor involved**.
- `ess/roam/layout` — says how to decode the pose payload so old and new
  files can be told apart (E:4562-4566).
- `record_streams` — a declared stream that is unavailable refuses the
  file open (E:4350-4372); recording nothing undeclared is the default.

---

## 3. Calibration and geometry

### slider/full_scale

Measured by `cal_apply` as `throw_counts * scale_x` (SC:518); stored in
output units in `db/calibration.db` and as throw counts in the box meta
`cal/slider` (SC:665-676, 855-868; the box wins on load, SC:706-707).

Problems:
- Only `scale_x` — a Y axis with a different scale is wrong.
- Changing `scale_x` later does not republish it *(inferred, SC:214)*.
- The trackpad never feeds the cal wizard (SC:1003, 1091): trackpad and
  virtual rigs have no `full_scale`.
- A `cal_profile` with no stored data leaves the previous profile's value
  (SC:606-613).
- **Never recorded.** motiondir binds it in the stim, but the match is
  obs-limited and the value is set once outside any obs, so it does not
  reach the file (confirmed: absent from
  `momo_joystick_motiondir_261211135532.obs.dgz`).

Readers and their policies:

| Reader | When absent |
|---|---|
| `joystick_init analog` (T:699-706) | error unless an absolute threshold is given |
| dial `rate` (D:1503-1507), `threshold` (D:2684-2688) | error at arm; scale passed in by the protocol |
| dial `ring` (D:2803-2806) | **learns** a scale from the largest sample — contradicts the rationale at D:429-434 |
| sling (`lib/ess_sling-1.0.tm:783-784`) | read once at init (can go stale); arm errors |
| roam (`lib/ess_roam-1.0.tm:941-944`) | never reads it; `-scale` required |
| targets, motiondir, forage protocols | error (targets' message still says "set it in local/slider.tcl") |
| motiondir stim and viz | silently skip drawing |

### Dial geometry

Arc center/halfwidth in degrees, radius and tolerance in degrees in a frame
with y up and origin at the dial center (D:1323-1325). **No center offset
exists anywhere** — touch, mouse and the stims all treat the dial center as
the screen center. Published as `ess/dial/geometry` "c,hw,r" (D:1315) but
not recorded; `ring_tolerance` (which decides `in_band`), mouse dpp, stick
scales/rates/expo and the sector list are not even published. *(Step 3:
all of it is now in `ess/dial/params`, and both are recorded as the dial
input's config.)*

### Touch / mouse

- Pixel→degree uses the system's `screen_w/h/halfx/halfy` and assumes the
  touch panel's `-screen_w/-screen_h` match stim2's window; nothing checks.
- Rotation is applied in C (`modules/input/input.c:516-533`) and never
  published. The touchscreen publishes no range datapoint (input.c:600).
- The transform exists in six copies: E:6171 (integer `w/2`),
  `ess_sling:630-633` (`w/2.0`), `www/js/EyeTouchVisualizer.js:390,578`,
  `stim2:tools/lib/replaylib.tcl:866`, `stim2:tools/mirror/mirror.tcl:745`,
  and the inverse in `touch_win_set` (E:6331-6340, truncating `int()`).
- The stim2 bridge's `mouse/event/range` is `{0 W 0 H}` from the raw window
  width (E:672-673); the input module publishes `W-1/H-1`
  (input.c:1013-1015); `screen_w` is width/ScaleX — off-by-one plus a
  possible HiDPI mismatch.

### Buttons / joystick

The group bitmask's meaning lives in `extio/<dev>/state/group/<g>/pins` and
`state/label/<pin>`, neither logged; `extio/record` carries kind/box/dpoint
but not the bit map (`config/extioconf.tcl:961-969`).

---

## 4. Formats, naming and duplication

**The stick, twice.** Every sample is published as `slider/position`
(`float32[2]`, box stamp for the extio stick) and `ess/slider_pos` (text
"x y", host stamp, SC:933-936). Consumers split: ESS libs and planko read
the binary; ess_control (x only), steer_stim, motiondir stim/viz/extract
read the text. steer therefore records the slider twice in two formats.

**Separators.** `ess/dial/pointer` "x,y,show,band" and `ess/dial/geometry`
use commas; `ess/slider_pos` spaces; `ess/touch_press_deg` and
`ess/dial/sources` are Tcl lists; `slider/position` is binary.

**Names.**
- `slider/active` = subject engagement; `ess/slider_active` = "slider_init
  was called" (ess_control.html:1510 has to explain it).
- `ess/slider_pos` carries an `ess/` prefix but is published by the slider
  subprocess.
- `mtouch/event`, `mtouch/trackpad` (no `/event`), `mouse/event`.
- roam writes the dial's `ess/dial/pointer` without setting `dial_active`.
- `config/triggers.tcl:13,150` publishes `ess/joystick` (pca9538, `31-$data`)
  — a different datapoint from `ess/joystick/value`.

**Vocabulary drift.**
- Dial sources: protocols pass old names (`dpad`, `astick`); published
  names are normalized (`sectors`, `rate`), so the `"astick"` tests at
  `S:joystick/joystick.tcl:503` and `S:joystick/motiondir/motiondir.tcl:749`
  are dead branches.
- Joystick transport: settings say `stick|dpad`, the resolver says
  `analog|box_group`, init keys say `analog|box`, source field says
  `legacy|box|analog` (T:174-175, 210, 1330, 2153).
- "rate" is deg/s of rotation for `ring` but linear deg/s for `dpad`/`rate`.
- Three deadbands with three metrics (angular, per-axis, L1 sum).

**Codes.** TOUCH event subtypes are PRESS 0 / RELEASE 1 / MOVE 2 (E:8838);
the wire codes are PRESS 0 / DRAG 1 / RELEASE 2 (input.c:542-561).
`ess/joystick/value` is a canonical nibble on box/analog sources but the raw
rig value on legacy, where `dir`/`response` never update (T:311-315). Three
joystick bit conventions coexist (canonical up1/dn2/lt4/rt8, T:60;
essgui's pca9538 map; triggers.tcl).

**Duplicated logic.** Sector→angle `90-45k` at D:2306, 2322, 2896, T:406.
Pixel→degree six times (§3).

**Timestamps.** Dial RT uses the box stamp for `threshold` only; every
other source stamps `[now]` when `dial_response` is polled (D:2930, 2944),
discarding swipe/touch/mouse event times that exist. `ess/button/<chan>` is
host-stamped (T:1846, 1926). The joystick latch keeps the box onset
(T:356, 443).

---

## 5. Lifecycle and handler registration

- **Handler replacement.** The joystick group (T:643, 652) and button groups
  (T:1870) both use `dpointSetScript` on group datapoints: if one group
  drives both, the second bind silently replaces the first and each deinit
  clears the other's. Slider, dial, roam, sling and the analog joystick use
  `AddScript`/`RemoveScript` correctly.
- **Touch is outside `input_reset`.** `input_reset` (E:2502-2509) deinits
  button, slider, joystick, dial, roam, sling — not touch. `touch_deinit`
  (E:6273) does not clear `touch_active`; `touch_evt_put` gates on `in_obs`
  only (E:6206). A touch system without `touch_deinit`
  (`S:match_to_sample/phd/phd.tcl`) keeps logging TOUCH events with stale
  geometry into the next system *(runtime effect inferred)*.
- **`touch_reset` is a no-op**: it `dservTouch`es `mtouch/touchvals`, which
  nothing publishes (E:6159). Called from fractal, colormatch, sound.
- **Dial re-init.** `dial_init` does not deinit first, and sample handlers
  check only active/armed, not whether their source is still selected
  (e.g. D:2399). motiondir and targets guard by calling `dial_deinit`.
- **Slider state persists.** `slider_deinit` (T:2833) does not reset the
  subprocess mode/release/threshold; `-threshold` writes `set_param`
  directly, behind the gear's declared value (SC:226). `slider_mode` is
  set but no longer read (T:2788).
- **Buttons.** `button_deinit` never releases GPIO lines, removes the DI
  script, or deletes the generated `button_process_<chan>` procs
  (T:2549-2556). `button_active`/`button_any_pressed` index
  `buttons(state,$i)` 0..n-1 with no existence check (T:2411, 2500), so a
  sparse `button_init 2` alone would error *(inferred)*.
- **Legacy joystick.** `::joystick_init` (`config/essconf.tcl:374-404`, not
  dsconf.tcl as T:29/307 say) requests GPIO and sets scripts that nothing
  undoes.
- **Matches are never removed** by any deinit (deliberate, shared
  datapoints) — harmless for delivery, but it means "is this subscribed?"
  is not evidence of "is this in use?".

---

## 6. Dead and stale code

- `mtouch/touchvals`: logger match (E:4536), dial source check (D:854),
  `touch_reset` (E:6159) — published only by essqt.
- `modules/touch/touch.c` still built (`modules/CMakeLists.txt:287-289`);
  `docs/input_layer.md` Phase 1 step 6 was to delete it.
- `ain/vals` legacy slider path still subscribed (SC:11-15, 1406;
  `config/dsconf.tcl:106-108`).
- `S:lib/ricochet_mouse-1.0.tm` returns immediately on the current core but
  is still required by ricochet.
- `-pointer_dpoint` (dial) has no users; `::ess::slider_x/y/pos` exported
  with no readers.
- `S:hapticvis/hapticvis_extract.tcl:337-345` expects `ess/joystick/*` in
  the file; nothing logs it. `S:video/video_extract.tcl:271-275` reads
  `<ds>ess/touch_press`; nothing logs it.
- Untracked `planko/` and `hapticvis/` copies in this repo's root.
- Stale comments: D:14, D:77, D:1681-1685; T:2662-2666; SC:32-36 (raw "only
  hardware" — the trackpad is hardware and has none); motionpatch.tcl:34
  says `continuous` (it is swipe).
- `docs/input_layer.md` vs reality: Phase 1-3 done; Phase 4
  (`press_drag_release` virtual mode) not done; Phase 5 steer is `absolute`
  not `continuous`; `slider/active` documented as uint8 (it is text);
  `input::register_class`/`input::expect` were built in C/`inputExpect`; a
  macOS trackpad backend exists though listed as future; the extio stick and
  swipe are undocumented.

---

## 7. Consumers that constrain a migration

Datapoints with readers outside their component. A cleanup can rename or
retire these only after the readers move.

| Datapoint | Readers |
|---|---|
| `ess/slider_pos` (text) | *Retired 2026-12-14.* Its readers (`www/ess_control.html`, planko/steer and motiondir stims, motiondir's viz) moved to `slider/position` once stimess 1.2 could decode it; `motiondir_extract.tcl` still reads it from older files. |
| `slider/position` (binary) | T (joystick analog), D, roam, sling; `S:joystick/motiondir/motiondir.tcl:494`; `S:planko/planko_extract.tcl:418-422` |
| `slider/full_scale` | see §3 table |
| `ess/dial/pointer` | all dial stims (`stim::bind ... {x y show band}`: motiondir, targets, forage, ricochet, chain, mp_pulsed, motionpatch); `www/ess_control.html:941-992`; `www/js/ess_app.js:173`; `motiondir.tcl:1005,1129`; `motiondir_extract.tcl:120`; roam writes it |
| `ess/dial/geometry`, `/sources`, `/bound`, `/source_origin`, `ess/dial_active` | `www/ess_control.html` DialControls; joystick.tcl:503, motiondir.tcl:749 |
| `ess/joystick/dir`, `/value`, `/button` | dial `sectors`, roam; ess_control d-pad panel; `S:hapticvis` (reads and writes) |
| `ess/button/<chan>` | `S:runner/door/door.tcl:139`; ess_control button panel |
| `ess/touch_press_deg` | dial `touch`; door, chain, ricochet |
| `ess/touch_press` etc. (pixels) | play-or-skip, circles; `stim2:tools/mirror/mirror.tcl` |
| `::ess::last_touch_press` | detection, fractal, colormatch |
| TOUCH events | `stim2:tools/lib/replaylib.tcl` (dg_viewer touch overlay), extraction |
| `mouse/event` | dial, sling, bounce, ricochet_mouse |
| Private `$::ess::dial_astick_*` | `motiondir.tcl:500-503` (should become an accessor) |

---

## 8. Registry kinds

The audits converge on five kinds. Each declaration carries what an offline
reader needs to decode and draw it, snapshotted at file open.

| Kind | Frame | Components | Declaration must carry |
|---|---|---|---|
| **xy** | device | analog stick (`slider/position`), trackpad, 2-D pot | stream + decode (`float32[2]`), units, center, `full_scale` **and** throw counts, per-axis scale, deadzone, invert, limit, source / cal_source / cal_profile, timestamp origin (box/host); optional engagement (`slider/active`) and commit (`slider/swipe/*`, a select group) side channels |
| **axis** | device | 1-D pot (`chan_y = -1`) | as xy, one axis |
| **dir8** | device | box d-pad group, legacy GPIO, analog transport | stream, raw-vs-canonical, bit→direction map, sector convention (0-7 cw from up, -1 center), divisions, settle_ms; for analog: derived-from xy + threshold/release/margin |
| **buttons** | device | DI lines, groups, GPIO, mouse button | ordered channels, each `{label dpoint bit\|pin polarity}`; the group's full member map; box-onset vs host stamping |
| **pointer** | screen (deg) | touch, mouse, dial cursor, roam pose, sling pull | stream + decode, the device→degree transform (pixel grid, rotation, center, dpp) or "already degrees", writer (device / bridge / web / simulated) |

**Derived inputs.** The dial, roam and sling are response *modes*, not
devices: they turn an xy/dir8/pointer/buttons input into a pointer plus a
commit. They declare a pointer with `derived_from` the device input and a
`map` describing the transform (dial `rate`: integrate with gain, deadzone,
expo, scale; `ring`: bearing rate; `threshold`: bearing at frac; mouse:
linear dpp). Their geometry (dial arc/radius/tolerance, roam arena, sling
anchor/reach) goes in an obs-limited record re-emitted per trial, as roam's
`geometry` already is.

**Device→screen display maps are per protocol** (steer: identity into Box2D
units; motiondir: x/full_scale × target_ecc). The registry carries an
optional protocol-supplied `to_screen` rather than assuming one.

**Touch.** Make it a declared pointer and record raw `mtouch/event`
(obs-limited, unbuffered — it is sparse). Keep TOUCH events as derived
markers: replaylib and extraction depend on them.

**Recording rule per kind.** Continuous (xy, axis, pointer):
obs-limited, **unbuffered** (or buffered only when the payload carries its
own time, as roam's pose does). Discrete (dir8, buttons): unbuffered and
**not** obs-limited, the `extio record` digital policy — an edge just
after ENDOBS is still data. Declarations themselves: session records,
re-emitted at open like `ess/ain/recorded`.

---

## 9. Suggested cleanup order

Each step lands on its own and is testable on the desk rig with the virtual
slider and the web inputs.

1. **Registry core.** *Built 2026-12-13; desk-verified the same day
   (motiondir/threshold, virtual slider):*
   `lib/ess_inputs-1.0.tm` (`input_declare`, `input_retract`,
   `input_retract_owner`, `inputs_clear` from `input_reset`,
   `input_log_matches` from `file_open`), the decode key
   `ess/inputs/recorded`, and df's `input_NAME*` columns
   (`docs/datafiles.md`). Additive: the `slider_active` / `touch_active`
   blocks are untouched; each component's step moves its recording over.
2. **Slider.** *Built 2026-12-13; desk-verified the same day — the
   trials file's `input_slider_*` matched motiondir's own `stick_*`:*
   `::ess::slider_declare owner` (ess_transports) declares `slider`
   (xy; axis `-width 2` for an ain pot with `chan_y -1`; box-stamped for
   the extio stick) with `slider/full_scale` and `slider/settings` as
   config and `slider/active` and `slider/swipe/*` as side streams. Every
   reader of the stick calls it: `slider_init`, the dial's
   swipe/ring/rate/threshold sources, `joystick_init` analog, roam `rate`,
   sling `stick`; each deinit (and each re-init) retracts its own claim,
   and the registry keeps an input until its last owner goes. So
   `slider/position` is now recorded unbuffered for targets and forage too,
   and `slider/settings` reaches the file. planko's extractor reads only
   the flat `<ds>` values, which unbuffering leaves the same. The
   `slider_active` block keeps its matches as a fallback.
   *Deferred:* one `full_scale` policy for its readers (§3) changes
   behavior (the dial's `ring` learns its scale), so it waits for the dial
   step; `ess/slider_pos` stays until its readers (§7) move.
3. **Dial.** *Built 2026-12-13:* `dial_init`
   declares `dial`, a pointer (`ess/dial/pointer` "x,y,show,in_band", text,
   screen degrees about the screen center) `derived_from` the devices its
   sources read, with `ess/dial/geometry` and the new `ess/dial/params` as
   config and the new `ess/dial/commit` as a side stream. `ess/dial/params`
   is a report, never read back: the effective value of every option
   (arc, radius, ring tolerance, deadband, mouse/dpad/stick rates, the
   stick scales including the one `ring` learns, threshold fractions),
   published with the geometry, by each `*_tune` and at each arm, only when
   it changed. `ess/dial/commit` is "angle_rad source" per committed
   response, stamped with `dial_time` (the box onset for `threshold`, the
   read time otherwise). A re-init of an active dial now runs
   `dial_deinit` first, so the previous sources' sample handlers go.
   `input_declare -events {role ...}` marks side roles that are events
   (the dial's `commit`, the slider's swipe angle/mag), so df gives a
   trial only its own records of them rather than the last one before
   onset. Desk-verified 2026-12-13 (motiondir/threshold): 9 commits with
   the driven angles and source `threshold`, geometry/params in the
   file; the `-events` change came after that run and was checked by
   re-running df on its file.
   *Deferred:* one `full_scale` policy (each reader's scale is now
   *recorded* in the params, not unified — unifying changes how `ring`
   behaves); accessors for what motiondir reads privately; dropping
   `mtouch/touchvals`.
4. **Joystick and buttons.** *Built 2026-12-13; desk-verified the same
   day (joystick on motiondir, buttons on colormatch):*
   `joystick_init` declares `joystick` (dir8 on `ess/joystick/dir`, side
   streams `value` and `response` (an event), meta: transport, group or
   analog tuning, nibble convention) for every transport; `button_init`
   declares `button_<chan>` (buttons on `ess/button/<chan>`, meta: what
   drives it). So the ESS-level streams reach the file without
   `extio record`. Chord groups are now shared properly: the joystick and
   the button dispatcher each `dpointAddScript` their own script and
   remove only it (`group_claim`/`group_release`), and the match goes
   with the last user -- before, the second bind replaced the first and
   either deinit's `dservRemoveMatch` silenced the other. A joystick
   re-init releases its previous group. df gives `dir8`/`buttons` long
   columns. *Deferred:* the box group's bit map (`/pins`,
   `state/label/*`) in the file -- it decodes only the raw extio group,
   which `extio record` owns; box-stamping the ESS streams; one
   transport vocabulary; DI-line scripts are still `SetScript`
   (one channel per line).
5. **Touch and mouse.** *Built 2026-12-13; desk-verified the same day
   on colormatch (simulated touches and buttons): the raw touch records
   matched the TOUCH events one for one, and the reset left motiondir
   with no touch declared. The mouse is unit-tested only:*
   `touch_init` (and the sling's touch source) declares `touch`, a pointer
   on `mtouch/event` (`short[3]`, px) with the screen datapoints the
   mapping uses (`ess/screen_w|h|halfx|halfy`) as config; the dial's and
   the sling's mouse sources declare `mouse` on `mouse/event` with
   `mouse/event/range`. `input_declare -sparse` stops the "nothing has
   published" warning for streams that publish only when the subject
   acts. `touch_deinit` now clears `touch_active` and retracts, is safe
   without a `touch_init`, and runs in `input_reset` -- so a system that
   does not call `touch_init` no longer logs TOUCH events with the
   previous system's geometry (every protocol that uses touch calls it).
   *Deferred:* the writer (panel, stim2 bridge, web, simulate all publish
   the same datapoint); one pixel→degree implementation (the copies in
   stim2, `www/js` and the integer halves in `touch_init` are separate
   repos or behavior); retiring `touch.c`; `mtouch/touchvals` and
   `touch_reset` (dead, left).
6. **Roam and sling.** *Built 2026-12-13; desk-verified the same day
   (forage8_astick with the virtual stick: buffered records unchanged, and
   record-time gaps equal payload-t gaps exactly; sling/target_train by
   touch: the release matched the target extractor's launch values, its
   time 0.7-1.6 ms behind the commit's -- the stamping noted below):*
   `roam_init` declares `roam` on the pose stream, logged exactly as
   before (obs-limited, 120-byte buffer -- the forage extractor depends on
   it), via two new registry options: `-bufsize` for a continuous stream
   whose payload carries its own time, and `-time_field`, which df uses to
   time each sample of a buffered record. The arena stays an obs-limited
   record, not config (a whole-file config match would bring back the
   stale-arena problem). `sling_init` declares `sling` on the live pull
   with the release (event) and state as side streams -- the sling's
   first framework-level recording. df now keeps a text side stream (a
   state word, a comma-joined release) as strings. *Deferred:* the
   release is stamped when published, not with the commit's own time; a
   roam params report like `ess/dial/params`; roam's and the dial's shared
   `ess/dial/pointer`.
7. **Consumers.** replaylib emits `inputs` in the clip timing; dg_viewer
   draws per kind (gauge insets, screen-space ghosts, trace lane).
   *Viewer part built 2026-12-13* (`www/js/input_view.js`, described in
   `docs/datafiles.md`): a lane per input under the eye trace or event
   strip, and a 2-D map of the xy/pointer inputs in the world panel when
   there is no plugin and no stim2 clip -- so motiondir, forage, sling
   and colormatch get a world view from their inputs alone. Checked in
   tools/viewtest on the step 3-6 desk recordings (and one with synthetic
   eye data); not yet against a rig session. *Deferred:* ghosts over the
   stim2 clip (touch there still comes from the clip timing), gauge
   insets, replaylib drawing inputs into exported movies, and a plugin
   hook for drawing inputs in a plugin's own world coordinates.
   *Live mirror built 2026-12-13* (stim2 `tools/lib/inputlay.tcl`,
   `docs/mirror.md`): the registry publishes `ess/inputs/declared` on
   every declare and retract, and the stim2 live mirror follows it and
   draws each input on its overlay from the description -- screen inputs
   as discs with trails and event rings, the rest as gauges. Checked
   against a stand-in dserv; not yet on a rig.
   *Device labels, 2026-12-14:* `meta device` on a declaration
   (`::ess::input_label` from a system, `setting inputs labels` from the
   rig; `docs/datafiles.md`) names the hardware in words, shown by
   ess_control's input panels, the mirror's gauges and the viewer's
   lanes. The mirror also draws a dial's committed bearing on its source's
   gauge and stops other readings of that source (the joystick's sectors
   of the same stick) flashing as if they had answered.

## 10. Decisions (2026-12-13)

**Compatibility principle.** No existing system breaks: what a system
records today keeps being recorded, and existing datapoints and formats
stay until their readers have moved. The visualization tools cover what
the registry sees: a protocol that uses the components (`slider_init`,
`dial_init`, `joystick_init`, `button_init`/`button_bind`, `touch_init`,
`roam_init`, `sling_init`) gets it; one that reads raw datapoints itself
(hapticvis, bounce's `mouse/event`, door's `ess/button/*`) does not. The
component that *reads* a device declares it — `dial_init -sources rate`
declares the stick itself, so no extra `slider_init` is needed to record
it.

1. **Unavailable at open: warn, don't refuse.** The declaration records
   "declared, not live", like `extio/record`. Refusal stays with
   `record_streams`, which is an explicit experimenter declaration; a
   registry entry is implied by a component init. Event-driven inputs
   (buttons, touch, the virtual slider) cannot be judged live at open, and
   a missing response device already fails at arm/init.
2. **Continuous inputs log unbuffered.** motiondir has been logging
   `ess/slider_pos` unbuffered as text at ~250 Hz all along; sessions are
   1-10 MB `.obs.dgz`. The rule is per kind, so buffering can return later
   with a time-carrying payload (roam's pose pattern) without a format
   change.
3. **Legacy GPIO: included generically, not cleaned up.** Every declared
   input records its ESS-level stream (`ess/button/<chan>`,
   `ess/joystick/dir`; host-stamped, and the declaration says so) plus the
   raw box stream when there is one. GPIO internals are left as they are.
4. **Old files: out of scope.** They lack `full_scale` and geometry, so any
   fallback would be guessed scaling. Same rule as pre-frame-record
   sessions in the viewer.
5. **The viewer reads inputs from the trials DG.**
   `df::add_recorded_streams` learns the inputs key and adds generic
   columns on the obs-onset clock the viewer already uses for eye data, so
   dg_viewer draws inputs without a render server. The stim2 replay is
   needed only to draw the same gauges into exported movies.
