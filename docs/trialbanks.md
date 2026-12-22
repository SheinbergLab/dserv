# Trial banks: making trials offline

A **bank** is a dg file of ready-made trials, worlds or configurations.
Making one offline suits anything slow to compute, anything that must be
identical on every rig, and anything generated outside Tcl. The bank is
published as a [resource](ESS_SYNC_README.md#resources-generated-data);
rigs fetch it when they sync, and its hash goes into every data file.

An ESS loader is already a trial generator (arguments in, `stimdg` out), so
most banks are just **a loader run ahead of time**.

```bash
trialbank preview my.bank.tcl -html look.html   # one run of each condition
trialbank build   my.bank.tcl                   # NAME and NAME.json, here
trialbank publish my.bank.tcl -m "first set"    # to the registry
```

`trialbank` is `scripts/trialbank` (`/usr/local/dserv/scripts/trialbank` when
installed). It needs `dlsh` on the PATH, not a running dserv. Publishing
needs the workgroup's resource token.

## A definition

One short Tcl file per bank. It is what lets someone make the bank again, so
push it to the registry with the scripts (the bank itself goes up with
`trialbank publish`). Name it for where it lives, or `dservctl push --add`
skips it: `bounce/bounce_standard.bank.tcl` in a protocol, or
`planko_hits.bank.tcl` beside `planko.tcl`
([naming](ESS_SYNC_README.md#script-names)).

```tcl
bank name      bounce_standard.dgz
bank target    planko/bounce            ;# SYSTEM or SYSTEM/PROTOCOL
bank seed      1729
bank variant   planko bounce standard   ;# this variant's loader and defaults
bank param     nr 10                    ;# override one argument
bank condition nplanks {4 8}            ;# cross these values
bank repeat    10                       ;# runs of each condition
```

| Directive | |
|---|---|
| `name`, `target`, `doc` | The resource's name, where it is published, a description |
| `seed N` | Everything random follows from it. Required to build |
| `variant SYS PROTO VARIANT` | Run a variant's loader with its default arguments |
| `loader SYS PROTO LOADER` | Run a loader; give every argument with `param`/`condition` |
| `make {p} {...}` | Or your own code: gets a dict of params and conditions, returns a dg |
| `param NAME VALUE` | A loader argument, or an entry of `p` |
| `condition NAME {VALUES}` | The same, crossed over several values |
| `repeat N` | Runs of each condition, each with its own seed |
| `screen HX HY` | Screen half-size in degrees that a loader sees (default 16 9) |
| `require PKG`, `setup {...}` | Packages from the project's `lib/`, and code to run once first |
| `column NAME TYPE` | The bank must have this column: `long`, `float`, `string`, `list/float`, ... |
| `unique COL ...` | No two rows may have the same values in these |
| `rows N` | Exactly this many rows |
| `show {g i} {...}` | Draw row `i` of dg `g`, for previews |

A full example is planko's `glance/glance_worlds.bank.tcl`, in the registry
with the rest of `planko/glance`: its own `make`, for matched sets of worlds
that no loader selects.

**A bank freezes what its loader reads.** A loader that uses the screen size
bakes in `bank screen`; one that reads a system parameter gets its default.
Neither follows the rig any more.

## Reading it in a protocol

A bank made from a loader is a complete `stimdg`:

```tcl
$s add_loader from_bank { bank } {
    if { [dg_exists stimdg] } { dg_delete stimdg }
    set g [dg_read [ess::resource $bank]]
    if { $g ne "stimdg" } { dg_rename $g stimdg }
    return stimdg
}
```

A bank of worlds is a library to choose from. It is named after its file, so
reading one does not disturb the `stimdg` being built:

```tcl
set w [dg_read [ess::resource planko_hits.dgz]]
dg_select $w [dl_eq $w:nhit 3]
```

then add `stimtype`, `remaining` and whatever else the protocol needs.

To try a bank before publishing it, put the file in `<protocol>/data/`.

## Made again

The same definition and scripts give the same bytes, however many processes
did the work (`-j N`). Each run's seed comes from the bank's seed, its
condition's values and its number, so adding a condition or more repeats
leaves the trials you already had unchanged.

`build` checks this: it redoes one run by itself and warns if the result
differs. The usual causes are a clock, threads, and variables carried over
from one run to the next. A generator with a warning still gives a usable
bank, just not one that can be rebuilt.

`NAME.json` records the seed, parameters, conditions, platform and hashes of
the definition and the main scripts. `publish` sends it along and refuses a
bank that does not match it. Tested on one Mac only: different platforms may
round differently, so rebuild on the platform the record names.

## Bring your own

Python, MATLAB or R can make the file instead. Write a definition with no
`variant`, `loader` or `make`. It is then the contract between the protocol
and whoever makes the trials:

```tcl
bank name      my_trials.dgz
bank target    planko/bounce
bank condition side {0 1}
bank column    ball_x list/float
bank unique    ball_x
```

```bash
trialbank check   my.bank.tcl my_trials.dgz
trialbank publish my.bank.tcl my_trials.dgz
```

`publish` runs the same check first, so a missing column or an empty
condition is caught on the author's machine and not at the rig.

## From a GUI or a script

The command is a thin layer over `lib/trialbank-1.0.tm`, which has no UI:

```tcl
package require trialbank
trialbank::load my.bank.tcl
set g [trialbank::preview]      ;# a dg: dg_view $g, trialbank::show $g 3
trialbank::make_file $dir       ;# build, check, write
```

These wait until the work is done. Tests: `ctest -R trialbank`.
