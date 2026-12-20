// bootstrap.go - Bootstrap endpoint for provisioning new dserv boxes
//
// Serves a shell script at GET /setup that bootstraps a clean RPi (or similar)
// into a fully configured dserv data acquisition box.
//
// Usage from a fresh install:
//   curl -sSL http://server/setup | bash
//   curl -sSL http://server/setup?profile=incage | bash
//   curl -sSL http://server/setup?components=dserv,dlsh | bash
//   curl -sSL http://server/setup | bash -s -- --workgroup mylab
//
// Profiles define which components to install. The special "all" profile
// (and the default "incage" profile) installs everything.

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"strings"
	"text/template"
)

// mirrorRigRe: a host name, IPv4 address or host:port for ?mirror= -- it is
// interpolated into the script, so nothing that could quote or expand.
var mirrorRigRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.:-]{0,252}$`)

// outputNameRe: a display output as Xorg's modesetting driver names it
// (DP-1, HDMI-1, eDP-1, DisplayPort-0) for ?desk= and ?stim=. Interpolated
// into the script, so letters, digits and '-' only.
var outputNameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{0,31}$`)

// BootstrapProfile defines a named set of components to install
type BootstrapProfile struct {
	Name        string   `json:"name"`
	Title       string   `json:"title,omitempty"` // display name (the landing page's configurator)
	Description string   `json:"description"`
	Components  []string `json:"components"` // component IDs; empty or ["*"] means all

	// StimMode is how the display program should RUN, as opposed to which
	// components get installed -- the first thing a profile has needed to say
	// that is not a component list. "windowed" means a desktop development box:
	// leave the cage unit (own X server on tty1) disabled and install a
	// launcher instead. "mirror" means a live mirror of another rig's display:
	// stim2.service disabled, the mirror's two units (stim2's
	// tools/mirror/systemd) in its place, following the rig named by
	// ?mirror=HOST. "headless" means stim2 is there to render trial clips
	// (a server): stim2.service disabled, nothing in its place. "dualhead"
	// means one GPU driving two monitors: stim2.service stays enabled, and
	// stim2's tools/dualhead/install-dualhead.sh splits its X server into a
	// desktop screen and a stim2 screen on the outputs named by ?desk= and
	// ?stim=. Empty means the cage default, fullscreen via systemd.
	StimMode string `json:"stimMode,omitempty"`

	// Scripts means the box's ESS systems tree BELONGS to the registry: the
	// workgroup's scripts are synced by default (--skip-scripts opts out),
	// where every other profile leaves the tree alone unless --scripts asks.
	// A compute host is the case: a rig offloads generation to it by
	// remoteEval into its ess, which runs the chain/planko modules from its
	// OWN tree -- and a stale copy is refused (crc check) and the rig falls
	// back to computing locally. Nobody edits scripts on such a box, so the
	// sync's "registry copy wins" is exactly right there.
	Scripts bool `json:"scripts,omitempty"`

	// AllowReboot means the agent's panel may reboot the box (the agent's
	// --allow-reboot) unless someone said otherwise: a unit that already
	// records a choice -- --allow-reboot, or --allow-reboot=false from
	// --no-allow-reboot -- keeps it. Elsewhere reboot stays off until
	// --allow-reboot asks. An in-cage box has nobody at a keyboard beside
	// it, and a reboot is what an OS upgrade asks for.
	AllowReboot bool `json:"allowReboot,omitempty"`
}

// BootstrapConfig holds parameters for generating the bootstrap script
type BootstrapConfig struct {
	ServerURL string
	DefaultWG string
	Version   string
	// Both carry the JSON ALREADY shell-quoted (shellQuote), so the template
	// interpolates them bare. A component's detectCmd or description can hold
	// a single quote -- one did, and it truncated the assignment mid-JSON and
	// made every served script a syntax error at line 36.
	ComponentsJSON   string // filtered component list as JSON, with resolved release assets
	AgentReleaseJSON string // dserv-agent release {tag, assets:[{name,url}]} as JSON
	ProfileName      string
	StimMode         string // "" = cage default (fullscreen service); "windowed" = dev
	TimeRole         string // ?time_role= seed for TIME_ROLE; whitelist-validated
	MirrorRig        string // ?mirror= seed for MIRROR_RIG (a host); validated
	DeskOutput       string // ?desk= seed for DUALHEAD_DESK (an output name); validated
	StimOutput       string // ?stim= seed for DUALHEAD_STIM (an output name); validated
	SyncScripts      bool   // the profile syncs scripts by default (BootstrapProfile.Scripts)
	AllowReboot      bool   // panel reboot on by default (BootstrapProfile.AllowReboot)

	// With is the optional add-ons this run opts the box into (?with=, plus
	// any optional component a ?components= list names), space-separated,
	// ids validated against the roster. The install loop installs these;
	// other optional add-ons ride in the roster for the panel to offer.
	With string

	// ExplicitComponents is the raw ?components= list, empty when provisioning
	// by profile. The script forwards it on the sudo re-fetch, which used to
	// carry only ?profile= and silently resolved to the full incage set.
	ExplicitComponents string

	// RetireServices is a space-separated list of units owned by components
	// this profile deliberately EXCLUDES. Provisioning by profile declares
	// what the box IS, so a unit left enabled by its previous class (stim2 on
	// a retyped dev Pi, dserv on a box demoted to a display) is drift the
	// script turns off. Empty for ?components= runs, which are additive by
	// intent and retire nothing.
	RetireServices string
}

// bootstrapAsset is a release asset pre-resolved to a direct download URL.
// The URL points at GitHub's CDN, which is not rate-limited like the API.
type bootstrapAsset struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// bootstrapComponent is a Component plus its latest release, resolved
// server-side so the install script never has to call api.github.com.
type bootstrapComponent struct {
	Component
	LatestTag string           `json:"latestTag,omitempty"`
	Assets    []bootstrapAsset `json:"resolvedAssets,omitempty"`
}

// resolveReleaseAssets looks up the latest release for a repo (via the
// shared cache) and flattens its assets to {name, url}. Returns empty
// values on failure — the bootstrap script falls back to GitHub directly.
func (a *Agent) resolveReleaseAssets(repo string) (string, []bootstrapAsset) {
	if repo == "" {
		return "", nil
	}
	release := a.getLatestRelease(repo)
	if release == nil {
		return "", nil
	}
	assets := make([]bootstrapAsset, 0, len(release.Assets))
	for _, asset := range release.Assets {
		assets = append(assets, bootstrapAsset{Name: asset.Name, URL: asset.DownloadURL})
	}
	return release.TagName, assets
}

// Default profiles - can be overridden via profiles.json alongside components.json
var defaultProfiles = []BootstrapProfile{
	{
		Name:        "incage",
		Title:       "In-cage rig",
		Description: "Full in-cage data acquisition box (dserv + stim2 + dlsh)",
		Components:  []string{"*"},
		AllowReboot: true,
	},
	{
		// Alias for incage: a development box wants all three components too.
		// Kept as its own entry rather than a name-matching special case so it
		// shows up in /setup/profiles and reads as a deliberate choice at the
		// call site (?profile=dev) instead of "the in-cage one, on my desk".
		Name:        "dev",
		Title:       "Development box",
		Description: "Development box (dserv + stim2 + dlsh; stim2 windowed)",
		Components:  []string{"*"},
		StimMode:    "windowed",
	},
	{
		// The other half of a split rig: control on one box, display on
		// another. dlsh is listed explicitly even though resolveWithDeps
		// would pull it in via stim2's depends -- this profile's whole point
		// is being read at a glance by someone provisioning a display box.
		Name:        "stim",
		Title:       "Display box",
		Description: "Display box only (stim2 + dlsh, no dserv)",
		Components:  []string{"stim2", "dlsh"},
	},
	{
		// A second screen showing a rig's display live, drawn by a stim2 of
		// its own from the rig's stim/frame stream. The rig is not a
		// component: it comes from ?mirror=HOST (or --mirror), and a re-run
		// without one keeps the rig the box already follows. The display
		// unit follows the box's arch the way stim2.service does: X11 on
		// amd64, cage on arm64 (check_mirror picks it).
		Name:        "mirror",
		Title:       "Live mirror",
		Description: "Live mirror of a rig's display (stim2 + dlsh interpreter; ?mirror=RIG)",
		Components:  []string{"stim2", "dlsh", "dlsh-interp"},
		StimMode:    "mirror",
	},
	{
		// A data server shows no stimulus, but it is where the trial viewer
		// is opened, so it carries stim2 and the dlsh interpreter for
		// rendering trial clips: installed, never run as a display
		// (StimMode "headless" keeps stim2.service off). Rendering itself
		// is the optional stim2-render add-on -- ?with=stim2-render, or the
		// panel.
		Name:        "server",
		Title:       "Data server",
		Description: "Data server (dserv + dlsh; stim2 installed for trial clips, no display)",
		Components:  []string{"dserv", "dlsh", "stim2", "dlsh-interp"},
		StimMode:    "headless",
	},
	{
		// A machine sitting beside a rig, out of its hot path, doing two
		// jobs for it: the compute host the rig's `ess compute_host` names
		// (board/world generation by remoteEval into THIS box's ess, which
		// is why dserv is here and why the scripts sync by default), and a
		// live mirror of the rig's display (?mirror=RIG, as the mirror
		// profile). The mirror's stim2 is on ports 5610-5613, so it never
		// meets this box's own ess, which talks to stim2 only on demand.
		// Pointing the rig at it is the rig's setting, not this box's.
		Name:        "companion",
		Title:       "Rig companion",
		Description: "Compute host + live mirror for a rig (dserv + dlsh + stim2 mirror; ?mirror=RIG, scripts synced)",
		Components:  []string{"dserv", "dlsh", "stim2", "dlsh-interp"},
		StimMode:    "mirror",
		Scripts:     true,
	},
	{
		// One box, one GPU, two monitors on a desk: a desktop with a browser
		// on ess_control.html, and stim2 alone and fullscreen on the other
		// monitor (stim2's docs/dualhead.md). Components as incage; the
		// outputs are not components but ?desk=OUTPUT&stim=OUTPUT (or
		// --desk/--stim), and a re-run without them keeps the ones the box
		// already has. amd64 (Xorg) only.
		Name:        "deskrig",
		Title:       "Desk rig (two monitors)",
		Description: "Desk rig: dserv + stim2 + dlsh; desktop on one monitor, stim2 fullscreen on the other (amd64; ?desk=OUTPUT&stim=OUTPUT)",
		Components:  []string{"dserv", "stim2", "dlsh", "dlsh-interp"},
		StimMode:    "dualhead",
	},
	{
		Name:        "minimal",
		Title:       "Minimal",
		Description: "Minimal install (dserv + dlsh, agent only)",
		Components:  []string{"dserv", "dlsh"},
	},
}

// parseWith reads ?with=ID[,ID]: component ids, each one in the roster.
func (a *Agent) parseWith(raw string) ([]string, error) {
	var ids []string
	seen := map[string]bool{}
	for _, id := range strings.Split(raw, ",") {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		known := false
		for _, c := range a.components {
			if c.ID == id {
				known = true
				break
			}
		}
		if !known {
			return nil, fmt.Errorf("invalid with: no component %q", id)
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, nil
}

// applyWith adds the ?with= components, and what they depend on, to a
// resolved set, and returns the set with the optional add-ons the install
// should opt into: those named in ?with=, and -- for an explicit
// ?components= list, where naming an optional component is the opt-in --
// the optional ones the list holds. Profile add-ons that merely ride along
// for the panel to offer stay out of it.
func (a *Agent) applyWith(components []Component, with []string, explicit bool) ([]Component, []string) {
	if len(with) > 0 {
		wanted := make(map[string]bool, len(components)+len(with))
		for _, c := range components {
			wanted[c.ID] = true
		}
		for _, id := range with {
			wanted[id] = true
		}
		components = a.resolveWithDeps(wanted)
	}
	optIn := map[string]bool{}
	for _, id := range with {
		optIn[id] = true
	}
	var addons []string
	for _, c := range components {
		if c.Optional && (optIn[c.ID] || explicit) {
			addons = append(addons, c.ID)
		}
	}
	return components, addons
}

// profileStimMode reports how this profile wants the display program to run.
// Unknown or unnamed profiles get the cage default, which is the safe answer:
// a box that should have been windowed merely runs fullscreen, whereas the
// reverse would leave a cage box with no display at all.
func (a *Agent) profileStimMode(profileName string) string {
	for _, p := range a.getProfiles() {
		if strings.EqualFold(p.Name, profileName) {
			return p.StimMode
		}
	}
	return ""
}

// profileAllowReboot reports whether this profile turns the agent's panel
// reboot on by default. Unknown profiles and ?components= runs do not.
func (a *Agent) profileAllowReboot(profileName string) bool {
	for _, p := range a.getProfiles() {
		if strings.EqualFold(p.Name, profileName) {
			return p.AllowReboot
		}
	}
	return false
}

// profileScripts reports whether this profile syncs the workgroup's scripts
// by default. Unknown profiles and ?components= runs do not: syncing unzips
// over the tree, so it is only ever the default where the profile says so.
func (a *Agent) profileScripts(profileName string) bool {
	for _, p := range a.getProfiles() {
		if strings.EqualFold(p.Name, profileName) {
			return p.Scripts
		}
	}
	return false
}

// getProfiles returns the active profile list.
// For now returns defaults; later can load from a profiles.json file.
func (a *Agent) getProfiles() []BootstrapProfile {
	return defaultProfiles
}

// filterComponents returns the subset of components matching a profile or
// explicit component list. Returns all components if profile is "all" or
// the profile's component list contains "*".
func (a *Agent) filterComponents(profileName string, explicitComponents string) []Component {
	// Explicit component list takes priority
	if explicitComponents != "" {
		wanted := make(map[string]bool)
		for _, id := range strings.Split(explicitComponents, ",") {
			id = strings.TrimSpace(id)
			if id != "" {
				wanted[id] = true
			}
		}
		// Always include dependencies of wanted components
		return a.resolveWithDeps(wanted)
	}

	// Profile lookup. Every all-components path filters to nonOptional:
	// profiles declare what a box IS, and optional add-ons (camera) are what
	// a box HAS -- they join only by explicit ?components= or panel install.
	if profileName == "" || profileName == "all" {
		return nonOptional(a.components)
	}

	for _, p := range a.getProfiles() {
		if strings.EqualFold(p.Name, profileName) {
			// "*" means all (non-optional)
			for _, c := range p.Components {
				if c == "*" {
					return nonOptional(a.components)
				}
			}
			wanted := make(map[string]bool)
			for _, id := range p.Components {
				wanted[id] = true
			}
			return a.resolveWithDeps(wanted)
		}
	}

	// Unknown profile - return all (non-optional) with a log
	return nonOptional(a.components)
}

// resolveWithDeps takes a set of wanted component IDs and adds any
// components they depend on (from the full component list).
//
// The agent is always added, whatever the profile asked for. step_install_agent
// puts one on every box by construction, so a profile that omitted it would be
// describing a box that does not exist -- and, worse, the filtered list is what
// lands in /etc/dserv-agent/components.json, so omitting it is precisely what
// would deny a display box the ability to update its own management plane.
func (a *Agent) resolveWithDeps(wanted map[string]bool) []Component {
	// By stable id, NOT isSelfComponent: that asks "is this the unit I am
	// running under", which is the right question when routing an install away
	// from this process, and the wrong one here -- a registry generates these
	// lists for other boxes, and its own unit name says nothing about theirs.
	wanted[agentComponentID] = true

	// Expand dependencies
	changed := true
	for changed {
		changed = false
		for _, comp := range a.components {
			if !wanted[comp.ID] {
				continue
			}
			for _, dep := range comp.Depends {
				if !wanted[dep] {
					wanted[dep] = true
					changed = true
				}
			}
		}
	}

	// Return in original order
	var result []Component
	for _, comp := range a.components {
		if wanted[comp.ID] {
			result = append(result, comp)
		}
	}
	return result
}

const bootstrapScriptTemplate = `#!/usr/bin/env bash
#
# dserv bootstrap - provision a data acquisition box
#
# Generated by dserv-agent {{.Version}} at {{.ServerURL}}
# Profile: {{.ProfileName}}
#
# Usage:
#   curl -sSL {{.ServerURL}}/setup | bash
#   curl -sSL {{.ServerURL}}/setup | bash -s -- --workgroup mylab
#
set -euo pipefail

# ============ Configuration ============

REGISTRY_URL="{{.ServerURL}}"
DEFAULT_WORKGROUP="{{.DefaultWG}}"
PROFILE="{{.ProfileName}}"
STIM_MODE="{{.StimMode}}"

# Non-empty when this invocation used an explicit ?components= list rather
# than a profile (PROFILE says "custom" then). Forwarded on the sudo re-fetch,
# which otherwise carries only ?profile= and loses the list.
COMPONENTS_ARG="{{.ExplicitComponents}}"

# Optional add-ons this run installs (?with=, or named in ?components=),
# space-separated. Others ride in the roster for the panel to offer.
WITH_ADDONS="{{.With}}"

# Units owned by components this profile deliberately excludes, resolved by
# the registry. step_retire_services turns these OFF if it finds them; empty
# for ?components= runs. See that step for why.
RETIRE_SERVICES="{{.RetireServices}}"

DSERV_INSTALL_DIR="/usr/local/dserv"
LOG_FILE="/tmp/dserv-bootstrap-$(date +%Y%m%d-%H%M%S).log"

# Component definitions (filtered by profile, with release assets pre-resolved
# by the registry so installs hit GitHub's CDN, not the rate-limited API).
# Already shell-quoted by the registry -- component fields are free text and a
# detectCmd may legitimately contain a single quote.
COMPONENTS_JSON={{.ComponentsJSON}}

# dserv-agent release, pre-resolved by the registry: {tag, assets:[{name,url}]}
AGENT_RELEASE_JSON={{.AgentReleaseJSON}}

# ============ Parse Arguments ============

ROLE=""
# Declared time role WITH its argument, e.g. "grandmaster eth0",
# "client eth0", "ntp-client 192.168.88.29". Recorded in box.conf and
# applied by step_time_role through the registry's /ptp/setup, so it works
# identically on a display box with no dserv package.
#
# Seeded from ?time_role= when the URL carried one -- the only channel that
# reaches a box the panel cannot open a socket to. The registry validates it
# against a strict whitelist before it lands here; --time-role below still
# overrides, and "none" clears a declaration.
TIME_ROLE="{{.TimeRole}}"
# The rig a mirror box shows (stim_mode "mirror"): its dserv host. Seeded from
# ?mirror= (validated by the registry); --mirror overrides; a re-run without
# either keeps the rig the box already follows (box.conf, else
# /etc/default/stim2-mirror).
MIRROR_RIG="{{.MirrorRig}}"
# A dual-head desk rig's two monitors (stim_mode "dualhead"), as Xorg's
# modesetting driver names the outputs (DP-1, HDMI-1). Seeded from ?desk= and
# ?stim= (validated by the registry); --desk/--stim override; a re-run without
# them keeps the box's own (box.conf, else /etc/default/stim2-dualhead).
DUALHEAD_DESK="{{.DeskOutput}}"
DUALHEAD_STIM="{{.StimOutput}}"
WORKGROUP="${DEFAULT_WORKGROUP}"
WORKGROUP_EXPLICIT=false
SYSTEMS_PATH=""
SYSTEMS_PATH_EXPLICIT=false
DRY_RUN=false
SKIP_AGENT=false
# Off unless asked (--scripts), except on a profile whose tree belongs to the
# registry (a compute host: PROFILE_SCRIPTS), where --skip-scripts opts out.
PROFILE_SCRIPTS={{if .SyncScripts}}true{{else}}false{{end}}
SYNC_SCRIPTS=$PROFILE_SCRIPTS
SKIP_SCRIPTS=false
SCRIPTS_ONLY=false
REINSTALL=false
# The agent's panel reboot (its --allow-reboot): it reboots whatever the box
# is doing, experiment included. REBOOT_ARG is this run's word on it (on/off,
# empty = none). Without one, a unit that records a choice keeps it, and a
# unit that records none gets the profile's default (PROFILE_REBOOT).
PROFILE_REBOOT={{if .AllowReboot}}true{{else}}false{{end}}
REBOOT_ARG=""
ESS_USER_ARG=""

while [[ $# -gt 0 ]]; do
    case "$1" in
        --role)        ROLE="$2"; shift 2 ;;
        --time-role)   TIME_ROLE="$2"; shift 2 ;;
        --mirror)      MIRROR_RIG="$2"; shift 2 ;;
        --desk)        DUALHEAD_DESK="$2"; shift 2 ;;
        --stim)        DUALHEAD_STIM="$2"; shift 2 ;;
        --workgroup)   WORKGROUP="$2"; WORKGROUP_EXPLICIT=true; shift 2 ;;
        --systems-path) SYSTEMS_PATH="$2"; SYSTEMS_PATH_EXPLICIT=true; shift 2 ;;
        --user)        ESS_USER_ARG="$2"; shift 2 ;;
        --dry-run)     DRY_RUN=true; shift ;;
        --skip-agent)  SKIP_AGENT=true; shift ;;
        --scripts)     SYNC_SCRIPTS=true; shift ;;
        --scripts-only) SCRIPTS_ONLY=true; SYNC_SCRIPTS=true; shift ;;
        --skip-scripts)
            # The old default synced a workgroup's scripts over ~/systems/ess
            # unless this flag said not to. The default flipped: a fresh box
            # runs the stock tree (blinky) and syncs nothing, so on most
            # profiles this flag is redundant -- accepted so old runbooks keep
            # working. On a profile that syncs by default it opts out.
            if $PROFILE_SCRIPTS; then
                SKIP_SCRIPTS=true
            else
                echo "note: --skip-scripts is the default now (use --scripts to sync)"
            fi
            shift ;;
        --reinstall)   REINSTALL=true; shift ;;
        --allow-reboot)    REBOOT_ARG=on; shift ;;
        --no-allow-reboot) REBOOT_ARG=off; shift ;;
        --help|-h)
            echo "dserv bootstrap - provision a data acquisition box"
            echo ""
            echo "Usage: curl -sSL ${REGISTRY_URL}/setup | bash -s -- [OPTIONS]"
            echo ""
            echo "Options:"
            echo "  --role ROLE          Box role (e.g., eyetracker, stim, control)"
            echo "  --time-role \"R ARG\"  Declared time role, applied at the end:"
            echo "                       \"grandmaster IFACE\" | \"client IFACE\" |"
            echo "                       \"ntp-client SERVER\" (quote role+arg together;"
            echo "                       re-runs preserve it; \"none\" clears it)"
            echo "  --mirror HOST        mirror/companion: the rig (its dserv host) whose"
            echo "                       display this box shows (also ?mirror=HOST;"
            echo "                       re-runs keep the rig already set)"
            echo "  --desk OUTPUT        deskrig: the desktop monitor's output, e.g. DP-1"
            echo "  --stim OUTPUT        deskrig: stim2's monitor's output, e.g. HDMI-1"
            echo "                       (also ?desk=&stim=; re-runs keep the outputs"
            echo "                       already set; run without them to list them)"
            echo "  --workgroup NAME     Workgroup name. Given, it is DECLARED on the box"
            echo "                       (local/rig.tcl), updating any earlier answer."
            echo "                       Without it the box keeps its own; a box with"
            echo "                       none gets: ${DEFAULT_WORKGROUP:-no workgroup}"
            echo "  --user USER          Local account owning the ESS systems tree"
            echo "                       (default: the user invoking sudo, else 'lab')"
            echo "  --dry-run            Show what would be done without making changes"
            echo "  --skip-agent         Skip dserv-agent install (components only)"
            echo "  --scripts            Also sync the workgroup's ESS scripts into"
            echo "                       ~/systems/ess. OFF by default: a fresh box"
            echo "                       runs the stock systems tree (blinky) with no"
            echo "                       workgroup scripts at all -- and the sync"
            echo "                       unzips OVER that tree, registry copy wins,"
            echo "                       so it must be asked for."
            echo "  --scripts-only       ONLY the scripts step, on a box provisioned"
            echo "                       earlier: declare the registry pair and pull"
            echo "                       the workgroup's tree. With --workgroup NAME,"
            echo "                       this is how a box joins a new workgroup's"
            echo "                       scripts without re-provisioning anything."
            echo "                       Without --workgroup, it refreshes the rig's"
            echo "                       own DECLARED workgroup."
            echo "  --systems-path DIR   Where the tree lives (default ~USER/systems)."
            echo "                       Given explicitly it is DECLARED as the rig's"
            echo "                       ess system_path -- workgroup and tree move"
            echo "                       TOGETHER, so keeping one tree per workgroup"
            echo "                       makes switching a re-run of the other pair:"
            echo "                         --scripts-only --workgroup a --systems-path ~/systems-a"
            echo "                         --scripts-only --workgroup b --systems-path ~/systems-b"
            echo "  --skip-scripts       Don't sync on a profile that syncs by default"
            echo "                       (companion); elsewhere the default, inert"
            echo "  --reinstall          Reinstall components even when already at the"
            echo "                       target version (repairs a broken install)"
            echo "  --allow-reboot       Let the agent's panel reboot this box"
            echo "  --no-allow-reboot    ...or not. Recorded in the agent's unit, and"
            echo "                       later runs without either keep it. A box with"
            echo "                       no choice recorded gets its profile's default:"
            echo "                       on for incage, off elsewhere"
            echo "  --help               Show this help"
            echo ""
            echo "Profiles (set via URL, e.g. /setup?profile=server):"
            echo "  incage    Full in-cage box (all components)"
            echo "  dev       Development box (all components; stim2 windowed)"
            echo "  stim      Display box only (stim2 + dlsh, no dserv)"
            echo "  mirror    Live mirror of a rig's display (?mirror=RIG)"
            echo "  server    Data server (stim2 installed for trial clips, no display)"
            echo "  companion Compute host + live mirror beside a rig (?mirror=RIG;"
            echo "            syncs the workgroup's scripts; point the rig's"
            echo "            ess compute_host at this box)"
            echo "  deskrig   Desk rig: desktop + stim2 on two monitors of one box"
            echo "            (amd64; ?desk=OUTPUT&stim=OUTPUT)"
            echo "  minimal   Minimal install (dserv + dlsh)"
            echo ""
            echo "Add-ons (set via URL, e.g. /setup?profile=server&with=stim2-render):"
            echo "  stim2-render  Trial clips for the trial viewer (needs dserv + stim2)"
            exit 0
            ;;
        *) echo "Unknown option: $1"; exit 1 ;;
    esac
done
# After the loop, so the order of flags does not matter. --scripts-only is
# asking for nothing BUT the sync, so it wins over an opt-out.
if $SKIP_SCRIPTS && ! $SCRIPTS_ONLY; then
    SYNC_SCRIPTS=false
fi

# ============ Helpers ============

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[0;33m'
BLUE='\033[0;34m'
BOLD='\033[1m'
NC='\033[0m'

info()  { echo -e "${BLUE}[info]${NC}  $*"; }
ok()    { echo -e "${GREEN}[ok]${NC}    $*"; }
warn()  { echo -e "${YELLOW}[warn]${NC}  $*"; }
fail()  { echo -e "${RED}[fail]${NC}  $*"; exit 1; }

run() {
    if $DRY_RUN; then
        info "[dry-run] $*"
    else
        "$@" >> "$LOG_FILE" 2>&1
    fi
}

# ---- Portability shims ----
#
# The full bootstrap provisions Debian boxes, but --scripts-only is a
# reasonable thing to run on a dev Mac, and these three are where every
# Linuxism in that path lives.

# sed -i is two incompatible flags. GNU takes the backup suffix ATTACHED
# (-i, -i.bak); BSD/macOS requires it as a SEPARATE argument -- so "sed -i -E"
# there consumes -E as the suffix, leaving a rig.tcl-E turd behind and running
# the expression as a BASIC regex, where (...) and + are literals. Every
# in-place edit then matched nothing while the caller printed success:
#   [ok] redeclared: setting registry workgroup jhu-monosov (was brown-sheinberg)
# with the file still saying brown-sheinberg. Only GNU sed answers --version.
if sed --version &>/dev/null; then SED_INPLACE=(sed -i); else SED_INPLACE=(sed -i ''); fi
sed_inplace() {
    local expr="$1" file="$2"
    run "${SED_INPLACE[@]}" -E "$expr" "$file"
}

# A user's home directory. getent is glibc's and does not exist on macOS,
# where the script died outright -- "getent: command not found", under
# errexit, taking the whole run with it. Directory Services answers there;
# ~user expansion is the last resort.
user_home_dir() {
    local u="$1" h=""
    if command -v getent &>/dev/null; then
        h=$(getent passwd "$u" 2>/dev/null | cut -d: -f6)
    elif command -v dscl &>/dev/null; then
        h=$(dscl . -read "/Users/${u}" NFSHomeDirectory 2>/dev/null | awk '{print $2}')
    fi
    if [[ -z "$h" ]]; then
        h=$(eval echo "~${u}")
        # Unexpanded means no such user.
        if [[ "$h" == "~${u}" ]]; then h=""; fi
    fi
    echo "$h"
}

# Who owns the scripts tree: --user > whoever invoked sudo > the invoking
# user when we did NOT escalate (see check_root) > the legacy default.
resolve_ess_user() {
    if [[ -n "$ESS_USER_ARG" ]];    then echo "$ESS_USER_ARG"; return; fi
    if [[ -n "${SUDO_USER:-}" ]];   then echo "$SUDO_USER";    return; fi
    local me; me=$(id -un)
    if [[ "$me" != "root" ]];       then echo "$me";           return; fi
    echo "lab"
}

# Run a step whose failure must not strand the box.
#
# Everything after the script sync is what makes a box a box: the recorded
# identity that IS its registration, its services, and its declared time role.
# A convenience step that refreshes ESS scripts has no business preventing any
# of them -- but under set -euo pipefail one nonzero status inside it did
# exactly that, and the wreckage was quiet: components installed, no box.conf,
# no time role, never appears in the fleet. It reads as "the installer works
# but does not register", which is a much harder thing to go looking for than
# a step that says it failed.
#
# The subshell re-arms errexit explicitly. Bash suppresses errexit for a
# command on the left of || -- INCLUDING inside a subshell there -- so the
# obvious "( step ) || warn" would let the step blunder on past its own
# failure, which is worse than aborting. This way it still stops at the first
# error, and only the parent is spared.
soft_step() {
    local name=$1 rc=0
    set +e
    ( set -e; "$name" )
    rc=$?
    set -e
    [[ $rc -eq 0 ]] || warn "${name} failed (exit ${rc}) — continuing; the box is still provisioned, recorded and registered"
}

# run() cannot guard a shell redirection, so every "cat > /etc/..." in this
# script used to write for real even under --dry-run: a preview of what the
# bootstrap WOULD do quietly rewrote the agent's unit file and config on a live
# box. write_file is the redirect-shaped sibling of run -- content on stdin,
# path as the argument. (No backticks in here: this whole script is a Go raw
# string literal, and one would end it.)
#
# The dry branch still drains stdin. A heredoc feeding a command that never
# reads it leaves the writer blocked or killed by SIGPIPE, so "do nothing" has
# to mean "read it and throw it away".
write_file() {
    local path="$1"
    if $DRY_RUN; then
        local bytes
        bytes=$(cat | wc -c | tr -d ' ')
        info "[dry-run] write ${path} (${bytes} bytes)"
    else
        mkdir -p "$(dirname "$path")"
        cat > "$path"
    fi
}

# Declare a rig fact in dserv's local/rig.tcl -- the settings module's file,
# one "setting <sub> <key> <value>" statement per line, parsed per-statement
# in a safe interp so appended lines compose with what the settings gear
# writes. Guarded PER KNOB: an existing declaration is rig policy (gear- or
# hand-written, or adopted by dserv from a legacy local/pre-*.tcl at first
# boot) and is never touched. This replaced the legacy pre-*.tcl env files,
# which dserv now flags as superseded at boot.
declare_setting() {
    local sub="$1" key="$2" value="$3"
    local rig="${DSERV_INSTALL_DIR}/local/rig.tcl"
    if [[ -f "$rig" ]] && \
       grep -qE "^setting[[:space:]]+${sub}[[:space:]]+${key}([[:space:]]|$)" "$rig"; then
        info "already declared: ${sub} ${key} (local/rig.tcl)"
        return 0
    fi
    if $DRY_RUN; then
        info "[dry-run] declare: setting ${sub} ${key} ${value}"
        return 0
    fi
    mkdir -p "${DSERV_INSTALL_DIR}/local"
    {
        echo "# declared by dserv bootstrap $(date +%F)"
        echo "setting ${sub} ${key} ${value}"
    } >> "$rig"
    ok "declared: setting ${sub} ${key} ${value} (local/rig.tcl)"
}

# Read one declared value back out of rig.tcl (last occurrence wins, the
# same rule the settings module's parser applies). Empty when the file or
# the line is absent.
rig_setting_value() {
    local rig="${DSERV_INSTALL_DIR}/local/rig.tcl"
    [[ -f "$rig" ]] || return 0
    sed -nE "s|^setting[[:space:]]+$1[[:space:]]+$2[[:space:]]+(.*)$|\1|p" "$rig" | tail -1
}

# The workgroup this run uses when --workgroup was not given: the box's OWN,
# never the registry's. Declared (rig.tcl) first, then box.conf, then the
# agent unit's flag; only a box with none of those gets DEFAULT_WORKGROUP --
# the URL's ?workgroup=, or the registry's --setup-workgroup, usually empty.
#
# This used to be DEFAULT_WORKGROUP outright, and a public registry's default
# was its OWN workgroup: a flagless re-run on another lab's box moved that
# box's agent into the registry's directory while rig.tcl still named the
# lab's.
resolve_workgroup() {
    $WORKGROUP_EXPLICIT && return 0
    local wg="" src="" conf="${DSERV_BOX_CONF:-/etc/dserv-agent/box.conf}"
    local unit="${DSERV_AGENT_UNIT:-/etc/systemd/system/dserv-agent.service}"
    wg=$(rig_setting_value registry workgroup); src="the rig's declaration"
    if [[ -z "$wg" && -f "$conf" ]]; then
        wg=$(sed -n 's/^workgroup=//p' "$conf" | head -1); src="box.conf"
    fi
    if [[ -z "$wg" && -f "$unit" ]]; then
        wg=$(agent_flag_value --workgroup "$unit"); src="the agent's unit"
        [[ "$wg" == YOUR-WORKGROUP-NAME ]] && wg=""   # the deb unit's placeholder
    fi
    if [[ -n "$wg" ]]; then
        WORKGROUP="$wg"
        info "workgroup: ${WORKGROUP} (${src})"
    else
        WORKGROUP="$DEFAULT_WORKGROUP"
    fi
}

# The forced sibling: an EXPLICIT operator answer replaces whatever is
# declared (all occurrences, the same rule as settings::put's own file
# rewrite), appending when nothing is. Use only for a value a flag named
# deliberately -- the guarded declare_setting above is for seeding.
redeclare_setting() {
    local sub="$1" key="$2" value="$3"
    local rig="${DSERV_INSTALL_DIR}/local/rig.tcl"
    if [[ -f "$rig" ]] && \
       grep -qE "^setting[[:space:]]+${sub}[[:space:]]+${key}([[:space:]]|$)" "$rig"; then
        local have
        have=$(sed -nE "s|^setting[[:space:]]+${sub}[[:space:]]+${key}[[:space:]]+(.*)$|\1|p" "$rig" | tail -1)
        if [[ "$have" == "$value" ]]; then
            info "already declared: ${sub} ${key} = ${value}"
            return 0
        fi
        if $DRY_RUN; then
            info "[dry-run] redeclare: setting ${sub} ${key} ${value} (was ${have})"
            return 0
        fi
        # || true so the check below is what reports, not errexit: a sed that
        # dies on a read-only rig.tcl should say which file and which knob.
        sed_inplace "s|^setting[[:space:]]+${sub}[[:space:]]+${key}([[:space:]].*)?$|setting ${sub} ${key} ${value}|" "$rig" || true
        # Verify rather than announce. This is the one write in the script
        # that REPLACES an operator's earlier answer, and a silent no-op here
        # aims the scripts sync at the old workgroup while the log says it
        # moved.
        local now
        now=$(rig_setting_value "$sub" "$key")
        if [[ "$now" != "$value" ]]; then
            fail "could not redeclare ${sub} ${key} in ${rig} (still ${now:-unset}) — edit it by hand"
        fi
        ok "redeclared: setting ${sub} ${key} ${value} (was ${have})"
        return 0
    fi
    declare_setting "$sub" "$key" "$value"
}

# ---- Profile shape ----
#
# The profile is already resolved into COMPONENTS_JSON by the registry, so the
# script never has to know profile NAMES -- it asks what it is actually
# installing. That keeps a display box (profile=stim: stim2 + dlsh, no dserv)
# from running the dserv-only steps, and lets a new profile work here for free.

# The agent is in EVERY profile's component list, so the panel on any box can
# update its own management plane. It is not installed or started like the
# others, though: step_install_agent owns it and runs first, so the steps below
# filter it out rather than doing the work twice.
AGENT_COMPONENT_ID="dserv-agent"

# The display program. Named here rather than matched inline because two
# separate decisions key off it: whether its service is enabled, and whether a
# windowed launcher is installed in its place.
STIM_COMPONENT_ID="stim2"

# A mirror box's units, shipped in stim2's tools/mirror/systemd: the mirror's
# own stim2 fullscreen (ports 5610-5613), and the driver that follows the
# rig's dserv (dlsh, tools/mirror/mirror.tcl). The display comes in two
# flavors that install under the one name: X11 (xinit) on amd64, cage on
# arm64 -- whichever stim2.service itself runs there. check_mirror sets
# MIRROR_DISPLAY_SRC to the file for this box.
MIRROR_DISPLAY_SVC="stim2-mirror-display"
MIRROR_DISPLAY_SRC=""
MIRROR_DRIVER_SVC="stim2-mirror"
MIRROR_TOOLS="/usr/local/stim2/tools/mirror"
MIRROR_DEFAULTS="/etc/default/stim2-mirror"
# A vendor Mali blob (NXP i.MX95): stim2.service is the Weston kiosk there,
# since cage segfaults on that GL stack, and the mirror has no Weston unit.
MIRROR_MALI_PATHS="/dev/mali0 /usr/lib/libmali.so.0"

# A dual-head desk rig (stim_mode "dualhead"), shipped in stim2's
# tools/dualhead: install-dualhead.sh turns the packaged stim2.service into
# two X screens of one server (desktop + stim2). It owns the files below;
# the bootstrap only reads them, and removes the two that make the box
# dual-head when a box it set up that way is retyped to something else.
DUALHEAD_TOOLS="/usr/local/stim2/tools/dualhead"
DUALHEAD_DEFAULTS="/etc/default/stim2-dualhead"
DUALHEAD_XCONF="/etc/X11/xorg.conf.d/20-stim2-dualhead.conf"
DUALHEAD_DROPIN="/etc/systemd/system/stim2.service.d/dualhead.conf"
DUALHEAD_SKIP=false

has_component() {
    echo "$COMPONENTS_JSON" | jq -e --arg id "$1" \
        '.components[] | select(.id == $id)' &>/dev/null
}

# Services this box actually runs, in component order (e.g. "dserv", "stim2").
# Excludes the agent: it is the thing doing the managing, not a thing being
# managed, and pinning --service to it would have the panel report the agent
# where the box's actual payload service belongs.
profile_services() {
    local exclude="$AGENT_COMPONENT_ID"
    # A windowed (development) box must NOT have stim2.service enabled. That
    # unit starts its OWN X server on tty1 as user stim and conflicts with
    # getty -- correct in a cage, a fight on a desktop already running a
    # compositor on graphical.target. Excluding it here keeps it out of both
    # the enable/start loop and the verify loop, so a bootstrap re-run stops
    # switching back on what someone deliberately turned off.
    #
    # A mirror box likewise: stim2.service and the mirror's display both want
    # the X server on vt1. Its two units take stim2's place in the list, so
    # the start step enables and verifies them and the agent manages the
    # display as the box's primary service.
    #
    # A headless box (a server) has stim2 only to render trial clips: its
    # display unit never runs there.
    #
    # Optional add-ons are left out too. They ride in the roster whether or
    # not the box opted in, and their packages enable their own units on
    # install (stim2-render) -- enabling one here would turn an add-on on for
    # every box that merely could have it, and re-enable one an admin turned
    # off.
    if [[ "$STIM_MODE" == "windowed" || "$STIM_MODE" == "mirror" || "$STIM_MODE" == "headless" ]]; then
        exclude="${exclude}|${STIM_COMPONENT_ID}"
    fi
    echo "$COMPONENTS_JSON" | jq -r --arg ex "$exclude" \
        '.components[] | select(.optional != true) | select(.id | test("^(" + $ex + ")$") | not) | .service // empty'
    if [[ "$STIM_MODE" == "mirror" ]]; then
        echo "$MIRROR_DISPLAY_SVC"
        echo "$MIRROR_DRIVER_SVC"
    fi
}

# The unit the agent manages as its primary: dserv where there is one,
# otherwise the first component that has a service (stim2 on a display box).
primary_service() {
    if has_component dserv; then
        echo "dserv"
    else
        profile_services | head -1
    fi
}

# ---- Agent unit reconciliation ----
#
# The declared configuration wins. These used to be add-if-absent only, which
# meant a unit that already had --registry was pronounced "already configured"
# and a WRONG value survived every future bootstrap -- a workgroup typo, or the
# unsubstituted --service __STIM2_SERVICE__ we found on a deployed display box.
# Re-running the provisioner should converge the box, not ratify its drift.

# The current value of one ExecStart flag, or empty. Handles both layouts we
# ship: the multi-line continuation form this script writes, and a single-line
# ExecStart from a packaged unit. Values never contain spaces, so stopping at
# whitespace also stops safely before a trailing line-continuation.
agent_flag_value() {
    sed -nE "s|^.*[[:space:]]$1[[:space:]]+([^[:space:]]+).*$|\1|p" "$2" | head -1
}

# Set one ExecStart flag to the declared value: replace in place if present,
# append after the binary if not, and say so either way. Silent when it already
# matches -- the common case, and not worth a line of output.
#
# Appending goes right after the binary, which is the first word: a greedy
# ExecStart=.*dserv-agent ran on to the LAST "dserv-agent" in the line, and a
# one-line unit names /etc/dserv-agent/components.json -- the flag landed
# inside that path.
add_agent_arg() {
    sed_inplace "s|^(ExecStart=[^[:space:]]*dserv-agent)|\1 $2|" "$1"
}

set_agent_flag() {
    local f="$1" flag="$2" want="$3" have
    have=$(agent_flag_value "$flag" "$f")
    [[ "$have" == "$want" ]] && return 0
    if [[ -z "$have" ]]; then
        add_agent_arg "$f" "${flag} ${want}"
        ok "  ${flag} ${want} (added)"
    else
        sed_inplace "s|([[:space:]]${flag}[[:space:]]+)[^[:space:]]+|\1${want}|" "$f"
        ok "  ${flag}: ${have} -> ${want}"
    fi
}

# What the unit says about --allow-reboot: on, off (--allow-reboot=false,
# which --no-allow-reboot writes so the choice is RECORDED, and a profile
# that defaults on does not flip it back), or unset. Values are Go's
# ParseBool's. Commented-out lines say nothing.
agent_reboot_state() {
    if grep -qE '^[^#]*[[:space:]]--allow-reboot=(false|FALSE|False|f|F|0)([[:space:]]|$)' "$1"; then
        echo off
    elif grep -qE '^[^#]*[[:space:]]--allow-reboot(=[^[:space:]]*)?([[:space:]]|$)' "$1"; then
        echo on
    else
        echo unset
    fi
}

# What this run should make it: the run's own word, else the profile's
# default for a unit (or none yet) that records no choice, else nothing.
reboot_wanted() {
    if [[ -n "$REBOOT_ARG" ]]; then echo "$REBOOT_ARG"; return; fi
    if $PROFILE_REBOOT && { [[ ! -f "$1" ]] || [[ $(agent_reboot_state "$1") == unset ]]; }; then
        echo on
    fi
}

# Make the unit say on or off. A change is made IN PLACE (the token swaps for
# --allow-reboot=false and back) rather than by deleting it, which could leave
# a continuation line dangling into the next directive.
set_agent_reboot() {
    local f="$1" want="$2" have tok=--allow-reboot
    have=$(agent_reboot_state "$f")
    [[ "$have" == "$want" ]] && return 0
    [[ "$want" == off ]] && tok=--allow-reboot=false
    if [[ "$have" == unset ]]; then
        add_agent_arg "$f" "$tok"
        ok "  ${tok} (added)"
    else
        sed_inplace "/^[[:space:]]*#/!s/([[:space:]])--allow-reboot(=[^[:space:]]*)?([[:space:]]|$)/\1${tok}\3/" "$f"
        ok "  panel reboot: ${have} -> ${want}"
    fi
}

check_not_registry() {
    [[ "${DSERV_BOOTSTRAP_FORCE:-}" == "1" ]] && return 0
    local status
    status=$(curl -sSL "http://localhost/setup/status" 2>/dev/null) || return 0
    if echo "$status" | jq -re '.mode == "server"' &>/dev/null; then
        fail "This appears to be the registry server — aborting. Set DSERV_BOOTSTRAP_FORCE=1 to override."
    fi
}

# --scripts-only writes exactly two places: the declarations in
# <install>/local/rig.tcl and the workgroup tree under the ess user's home,
# which is the invoking user's own. No packages, no units, no /etc. Where the
# operator can already write the declarations, root buys nothing -- and NOT
# escalating is better than escalating, because the tree then belongs to the
# person who ran the command rather than to root-then-chown. Boxes where
# /usr/local/dserv is root-owned (every Debian install, and a Mac that
# installed from the pkg) still ask for a password; that part is real.
scripts_only_needs_root() {
    local dir="${DSERV_INSTALL_DIR}/local" rig="${DSERV_INSTALL_DIR}/local/rig.tcl"
    if [[ -f "$rig" && ! -w "$rig" ]]; then return 0; fi
    if [[ -d "$dir" ]]; then
        if [[ -w "$dir" ]]; then return 1; fi
        return 0
    fi
    if [[ -d "$DSERV_INSTALL_DIR" && -w "$DSERV_INSTALL_DIR" ]]; then return 1; fi
    return 0
}

check_root() {
    if [[ $EUID -ne 0 ]]; then
        if $SCRIPTS_ONLY && ! scripts_only_needs_root; then
            return 0
        fi
        if command -v sudo &>/dev/null; then
            info "Re-running with sudo..."
            # An ARRAY, not a string: --time-role's value contains a space
            # ("client eth0"), and word-splitting a concatenated string would
            # hand the role and its argument to the parser as separate flags.
            # Every other flag rides along quoted correctly for free.
            local -a fwd=()
            [[ -n "$ROLE" ]]      && fwd+=(--role "$ROLE")
            [[ -n "$TIME_ROLE" ]] && fwd+=(--time-role "$TIME_ROLE")
            [[ -n "$MIRROR_RIG" ]] && fwd+=(--mirror "$MIRROR_RIG")
            [[ -n "$DUALHEAD_DESK" ]] && fwd+=(--desk "$DUALHEAD_DESK")
            [[ -n "$DUALHEAD_STIM" ]] && fwd+=(--stim "$DUALHEAD_STIM")
            # Only when EXPLICIT: the variable always holds the template
            # default, and forwarding that unconditionally would make the
            # root re-run treat it as an operator declaration (which now
            # rewrites the box's declared workgroup). The re-fetched script
            # carries the same default, so not forwarding loses nothing.
            $WORKGROUP_EXPLICIT   && fwd+=(--workgroup "$WORKGROUP")
            $SYSTEMS_PATH_EXPLICIT && fwd+=(--systems-path "$SYSTEMS_PATH")
            [[ -n "$ESS_USER_ARG" ]] && fwd+=(--user "$ESS_USER_ARG")
            $DRY_RUN              && fwd+=(--dry-run)
            $SKIP_AGENT           && fwd+=(--skip-agent)
            # Must be forwarded, like every other flag here: this branch
            # re-fetches and re-runs the script as root, so anything missed
            # is silently dropped -- and dropping these would silently NOT
            # sync the scripts someone explicitly asked for.
            $SCRIPTS_ONLY         && fwd+=(--scripts-only)
            $SYNC_SCRIPTS && ! $SCRIPTS_ONLY && ! $PROFILE_SCRIPTS && fwd+=(--scripts)
            # The re-fetched script carries the profile's default again, so
            # an opt-out must ride along or the root run would sync anyway.
            $SKIP_SCRIPTS         && fwd+=(--skip-scripts)
            $REINSTALL            && fwd+=(--reinstall)
            [[ "$REBOOT_ARG" == on ]]  && fwd+=(--allow-reboot)
            [[ "$REBOOT_ARG" == off ]] && fwd+=(--no-allow-reboot)

            # Re-fetch into a variable and CHECK IT, rather than substituting
            # the download straight into bash -c.
            #
            # Inline, a failed second fetch expands to the empty string and the
            # whole thing becomes "sudo bash -c '' -- args": does nothing,
            # exits 0. The operator sees "Re-running with sudo..." then silence
            # and a success status, having installed nothing. -sSL without -f
            # made that likelier still -- an HTTP 502 from the registry is
            # delivered as a body, so bash would have been handed an error page
            # to execute.
            #
            # -f turns an HTTP error into a curl failure; the shebang test
            # rejects anything that came back but is not this script (proxy
            # interstitial, captive portal, error page).
            # Forward the SHAPE of the original request too: an explicit
            # component list is not a profile, and re-fetching ?profile=custom
            # would resolve to the full set instead of the list the operator
            # typed.
            local refetch="${REGISTRY_URL}/setup?profile=${PROFILE}"
            [[ -n "$COMPONENTS_ARG" ]] && refetch="${REGISTRY_URL}/setup?components=${COMPONENTS_ARG}"
            [[ -n "$WITH_ADDONS" ]] && refetch="${refetch}&with=${WITH_ADDONS// /,}"
            # And the URL's ?workgroup=. It is the script's DEFAULT, not a
            # declaration, so it never rides as --workgroup -- and without
            # this the root run fetched the registry's own default instead,
            # silently putting the box in some other workgroup. The registry
            # validated it (URL-safe) before it landed here.
            [[ -n "$DEFAULT_WORKGROUP" ]] && refetch="${refetch}&workgroup=${DEFAULT_WORKGROUP}"
            local script=""
            script=$(curl -fsSL "$refetch") || script=""
            if [[ -z "$script" || "${script:0:2}" != '#!' ]]; then
                fail "Could not re-fetch the installer from ${REGISTRY_URL} to run as root — re-run this command under sudo yourself"
            fi
            # ${arr[@]+...} because a plain "${fwd[@]}" on an EMPTY array is an
            # unbound-variable error under set -u in bash 3.2 -- which is
            # /bin/bash on macOS, and exactly what "curl | bash" runs there.
            # A flagless invocation died here instead of re-running.
            exec sudo bash -c "$script" -- "${fwd[@]+"${fwd[@]}"}"
        else
            fail "This script must be run as root"
        fi
    fi
}

# ============ Detection ============

KNOWN_CODENAMES="bullseye bookworm trixie forky jammy noble focal"

detect_platform() {
    ARCH=$(uname -m)
    case "$ARCH" in
        aarch64|arm64) PLATFORM="arm64" ;;
        armv7l|armhf)  PLATFORM="armhf" ;;
        x86_64)        PLATFORM="amd64" ;;
        *)             PLATFORM="$ARCH" ;;
    esac

    CODENAME=""
    if [[ -r /etc/os-release ]]; then
        CODENAME=$(. /etc/os-release && echo "${VERSION_CODENAME:-}")
    fi

    RPI_MODEL=""
    if [[ -f /proc/device-tree/model ]]; then
        RPI_MODEL=$(tr -d '\0' < /proc/device-tree/model)
    fi

    HOSTNAME_VAL=$(hostname)
    IP_ADDR=$(hostname -I 2>/dev/null | awk '{print $1}' || echo "unknown")

    echo ""
    info "Platform:  ${PLATFORM} (${ARCH})"
    [[ -n "$CODENAME" ]]  && info "Codename:  ${CODENAME}"
    info "Hostname:  ${HOSTNAME_VAL}"
    info "IP:        ${IP_ADDR}"
    [[ -n "$RPI_MODEL" ]] && info "Hardware:  ${RPI_MODEL}"
    [[ -n "$ROLE" ]]      && info "Role:      ${ROLE}"
    info "Workgroup: ${WORKGROUP}"
    info "Profile:   ${PROFILE}"
}

# ============ Component Install ============

# Fallback only: query GitHub directly and normalize to the same shape the
# registry inlines — {tag, assets:[{name,url}]}. Used when the registry could
# not pre-resolve a release (e.g. its cache was cold and GitHub was down).
github_release_fallback() {
    local repo="$1"
    curl -sSL "https://api.github.com/repos/${repo}/releases/latest" 2>/dev/null \
        | jq -c '{tag: .tag_name, assets: [.assets[] | {name: .name, url: .browser_download_url}]}' 2>/dev/null
}

# find_asset picks a download URL from a normalized assets array
# ([{name,url}, ...]) by pattern + arch.
find_asset() {
    local assets_json="$1"
    local pattern="$2"
    local arch="$3"

    # If the asset name embeds a known Debian/Ubuntu codename, only accept it
    # when that codename matches this host. Assets with no codename in the name
    # pass through (platform-independent). If $cn is empty (no /etc/os-release),
    # disable the filter entirely.
    local jq_codename_filter='
        ($known | split(" ")) as $cns
        | (.name | ascii_downcase) as $n
        | (([$cns[] as $c | select($n | contains($c)) | $c] | first) // "") as $assetCN
        | select($cn == "" or $assetCN == "" or $assetCN == ($cn | ascii_downcase))
    '

    # Arch-specific match first
    local url
    url=$(echo "$assets_json" | jq -r \
        --arg pat "$pattern" --arg arch "$arch" \
        --arg cn "$CODENAME" --arg known "$KNOWN_CODENAMES" \
        ".[] | select(.name | test(\$pat)) | select(.name | test(\$arch)) | ${jq_codename_filter} | .url" \
        | head -1)

    # Fall back to pattern only (arch-independent assets)
    if [[ -z "$url" || "$url" == "null" ]]; then
        url=$(echo "$assets_json" | jq -r \
            --arg pat "$pattern" \
            --arg cn "$CODENAME" --arg known "$KNOWN_CODENAMES" \
            ".[] | select(.name | test(\$pat)) | ${jq_codename_filter} | .url" \
            | head -1)
    fi

    echo "$url"
}

# What is installed right now, or empty. Mirrors how the agent reports a
# component's current version: a versionFile if the component declares one
# (dlsh), otherwise dpkg.
#
# For a dpkg component the STATUS matters as much as the version. A package can
# sit at the right version and still be half-configured -- the display box was
# found with "iF stim2 0.23.9", a failed postinst, and reinstalling is exactly
# what repaired it. Reporting a version for that state would make the skip
# below step over the one box that needed the work.
installed_version() {
    local comp_json="$1"
    local vfile pkg status_version
    vfile=$(echo "$comp_json" | jq -r '.versionFile // empty')
    pkg=$(echo "$comp_json" | jq -r '.package // empty')

    if [[ -n "$vfile" ]]; then
        [[ -f "$vfile" ]] && head -1 "$vfile" | tr -d '[:space:]'
        return 0
    fi
    if [[ -n "$pkg" ]]; then
        status_version=$(dpkg-query -W -f='${Status}|${Version}' "$pkg" 2>/dev/null || true)
        case "$status_version" in
            "install ok installed|"*) echo "${status_version#*|}" ;;
        esac
    fi
}

install_component() {
    local comp_json="$1"
    local comp_id=$(echo "$comp_json" | jq -r '.id')
    local comp_name=$(echo "$comp_json" | jq -r '.name')
    local repo=$(echo "$comp_json" | jq -r '.repo // empty')
    local asset_pattern=$(echo "$comp_json" | jq -r '.assetPattern // empty')
    local install_cmd=$(echo "$comp_json" | jq -r '.installCmd // empty')

    if [[ -z "$repo" ]]; then
        warn "${comp_id}: no repo, skipping"
        return 0
    fi

    info "Installing ${comp_name}..."

    # Release assets are normally pre-resolved by the registry and inlined
    # above, so this install touches GitHub's CDN only — no api.github.com call.
    local tag=$(echo "$comp_json" | jq -r '.latestTag // empty')
    local assets_json=$(echo "$comp_json" | jq -c '.resolvedAssets // empty')

    if [[ -z "$assets_json" || "$assets_json" == "null" ]]; then
        warn "  ${comp_id}: no pre-resolved release, querying GitHub..."
        local fallback
        fallback=$(github_release_fallback "$repo")
        if [[ -n "$fallback" && "$fallback" != "null" ]]; then
            tag=$(echo "$fallback" | jq -r '.tag // empty')
            assets_json=$(echo "$fallback" | jq -c '.assets')
        fi
    fi

    if [[ -z "$assets_json" || "$assets_json" == "null" ]]; then
        warn "${comp_id}: cannot determine release for ${repo}"
        return 1
    fi

    [[ -n "$tag" ]] && info "  Release: ${tag}"

    # Already at the target version: do nothing. Without this, re-running the
    # bootstrap to pick up a fix reinstalls every component, which stops and
    # starts their services -- on a display box that is a visible interruption
    # for no gain, and it is the only reason a re-run was disruptive rather
    # than merely idempotent. --reinstall forces the work anyway, which is the
    # escape hatch for a package that is present, correctly versioned, and
    # nonetheless broken.
    local have="" want="${tag#v}"
    have=$(installed_version "$comp_json")
    if [[ -n "$have" && "$have" == "$want" ]] && ! $REINSTALL; then
        ok "${comp_name} ${have} already current"
        return 0
    fi

    if [[ -z "$asset_pattern" ]]; then
        warn "${comp_id}: no assetPattern, skipping"
        return 1
    fi

    local asset_url
    asset_url=$(find_asset "$assets_json" "$asset_pattern" "$PLATFORM")

    if [[ -z "$asset_url" || "$asset_url" == "null" ]]; then
        warn "${comp_id}: no asset matching '${asset_pattern}' for ${PLATFORM}"
        return 1
    fi

    local asset_name=$(basename "$asset_url")
    local download_path="/tmp/${asset_name}"

    info "  Downloading ${asset_name}..."
    run curl -sSL -o "$download_path" "$asset_url"

    if [[ -n "$install_cmd" ]]; then
        local expanded="${install_cmd//\{file\}/$download_path}"
        expanded="${expanded//\{version\}/$tag}"
        info "  Custom install..."
        run bash -c "$expanded"
    elif [[ "$asset_name" == *.deb ]]; then
        info "  Installing .deb..."
        run dpkg -i "$download_path" || run apt-get install -f -y -qq -o DPkg::Lock::Timeout=300
    else
        warn "${comp_id}: no installCmd and not a .deb (${asset_name})"
        rm -f "$download_path"
        return 1
    fi

    rm -f "$download_path"
    ok "${comp_name} ${tag}"
    return 0
}

# ============ Steps ============

step_prerequisites() {
    info "Installing prerequisites..."
    # Always install (even in dry-run) — jq is needed by this script
    if ! command -v jq &>/dev/null; then
        apt-get update -qq >> "$LOG_FILE" 2>&1
        apt-get install -y -qq curl jq ca-certificates >> "$LOG_FILE" 2>&1
    fi

    # alsa-utils, asked for here rather than declared as a dserv Depends.
    #
    # dserv only RECOMMENDS it, so that a box which cannot reach a mirror still
    # takes its dserv upgrade instead of having it refused over an optional
    # convenience. But this script installs component debs with dpkg -i plus
    # apt-get install -f, and that path satisfies Depends while never pulling
    # Recommends -- so on a provisioned box the Recommends alone would never
    # arrive. Asking explicitly is what closes that gap, and failing to get it
    # is a warning here rather than a refused update.
    #
    # Both consumers fail SILENTLY without it: soundconf unmutes the card
    # through amixer inside a catch, and shared output probes formats with
    # aplay --dump-hw-params. A box with a muted card and no amixer looks
    # perfectly configured and plays to nobody.
    if ! command -v amixer &>/dev/null; then
        run apt-get install -y -qq -o DPkg::Lock::Timeout=300 alsa-utils \
            || warn "alsa-utils not installed: a muted card cannot be unmuted, and shared audio output is unavailable"
    fi

    # unzip: the script sync unpacks the registry's export with it. A minimal
    # Debian install (netinst, no desktop task) has none, and the sync then
    # skipped with a warning on the very run that asked for --scripts.
    if ! command -v unzip &>/dev/null; then
        run apt-get install -y -qq -o DPkg::Lock::Timeout=300 unzip \
            || warn "unzip not installed: the script sync will be skipped"
    fi
    ok "Prerequisites"
}

# Optional add-ons ride in the roster for the panel to offer, but a profile
# install never opts a box in unless ?with= names one. A box that DID opt in
# earlier has a version, and updates like anything else -- which is also how
# a re-run without ?with= keeps an add-on.
skip_addon() {
    local comp_json="$1" comp_id
    [[ $(echo "$comp_json" | jq -r '.optional // false') == "true" ]] || return 1
    comp_id=$(echo "$comp_json" | jq -r '.id')
    [[ " $WITH_ADDONS " == *" $comp_id "* ]] && return 1
    [[ -n $(installed_version "$comp_json") ]] && return 1
    info "${comp_id}: optional add-on -- skipping (opt in from the agent panel, or ?with=${comp_id})"
    return 0
}

step_install_components() {
    local count=$(echo "$COMPONENTS_JSON" | jq '.components | length')
    local names=$(echo "$COMPONENTS_JSON" | jq -r '[.components[].name] | join(", ")')
    info "Components to install: ${names}"

    if [[ "$count" -eq 0 ]]; then
        warn "No components in profile"
        return
    fi

    # Dependency-ordered install
    local -a installed=()
    local -a remaining=()

    for i in $(seq 0 $((count - 1))); do
        remaining+=($i)
    done

    local max_passes=$((count + 1))
    local pass=0

    while [[ ${#remaining[@]} -gt 0 && $pass -lt $max_passes ]]; do
        local progress=false
        local -a next_remaining=()

        for i in "${remaining[@]}"; do
            local comp_json=$(echo "$COMPONENTS_JSON" | jq ".components[$i]")
            local comp_id=$(echo "$comp_json" | jq -r '.id')
            local deps=$(echo "$comp_json" | jq -r '.depends // [] | .[]' 2>/dev/null)

            local deps_met=true
            for dep in $deps; do
                local found=false
                for inst in "${installed[@]+"${installed[@]}"}"; do
                    [[ "$inst" == "$dep" ]] && found=true && break
                done
                $found || { deps_met=false; break; }
            done

            if $deps_met; then
                if [[ "$comp_id" == "$AGENT_COMPONENT_ID" ]]; then
                    # Already handled by step_install_agent. Counted as installed
                    # so the tally is honest and anything depending on it resolves.
                    installed+=("$comp_id")
                elif skip_addon "$comp_json"; then
                    :
                else
                    install_component "$comp_json" && installed+=("$comp_id") || warn "Failed: ${comp_id}"
                fi
                progress=true
            else
                next_remaining+=($i)
            fi
        done

        remaining=("${next_remaining[@]+"${next_remaining[@]}"}")
        pass=$((pass + 1))

        if ! $progress && [[ ${#remaining[@]} -gt 0 ]]; then
            warn "Unresolvable dependencies, installing remaining"
            for i in "${remaining[@]}"; do
                local comp_json=$(echo "$COMPONENTS_JSON" | jq ".components[$i]")
                local comp_id=$(echo "$comp_json" | jq -r '.id')
                [[ "$comp_id" == "$AGENT_COMPONENT_ID" ]] && { installed+=("$comp_id"); continue; }
                skip_addon "$comp_json" && continue
                install_component "$comp_json" && installed+=("$comp_id") || warn "Failed: ${comp_id}"
            done
            break
        fi
    done

    echo ""
    ok "Installed ${#installed[@]}/${count}: ${installed[*]}"
}

step_install_agent() {
    if $SKIP_AGENT; then
        info "Skipping dserv-agent (--skip-agent)"
        return
    fi

    # No early-out on an existing binary. That check dated from when the agent
    # rode inside the dserv package, where "already there" meant "as new as
    # dserv is". It ships as its own dserv-agent deb now, so an agent already
    # on the box is exactly the one that may be stale -- skipping it is how a
    # display box ends up years behind with no way forward.
    info "Installing dserv-agent..."

    # Pre-resolved by the registry; falls back to GitHub if absent.
    local tag=$(echo "$AGENT_RELEASE_JSON" | jq -r '.tag // empty')
    local assets_json=$(echo "$AGENT_RELEASE_JSON" | jq -c '.assets // empty')

    if [[ -z "$assets_json" || "$assets_json" == "null" ]]; then
        local fallback
        # SheinbergLab/dserv, not SheinbergLab/dserv-agent: the agent has no
        # repo of its own and ships as an asset of the dserv release. The other
        # spelling 404s, so this fallback -- the one that runs precisely when
        # the registry could not resolve the release -- was guaranteed to fail
        # too. Same defect as the registry-side agentRepo, one layer down.
        fallback=$(github_release_fallback "SheinbergLab/dserv")
        if [[ -n "$fallback" && "$fallback" != "null" ]]; then
            tag=$(echo "$fallback" | jq -r '.tag // empty')
            assets_json=$(echo "$fallback" | jq -c '.assets')
        fi
    fi

    if [[ -z "$assets_json" || "$assets_json" == "null" ]]; then
        warn "Cannot fetch dserv-agent release"
        return
    fi

    [[ -n "$tag" ]] && info "  Release: ${tag}"

    # Already at this version: nothing to do. Deliberately keyed on the PACKAGE,
    # so a box still carrying the loose pre-split binary reports nothing here
    # and gets migrated -- which is the case this step exists for. Only a
    # properly installed package short-circuits it, for the same reason
    # install_component checks dpkg status and not just a version string.
    local have="" want="${tag#v}"
    have=$(installed_version '{"package":"'"$AGENT_COMPONENT_ID"'"}')
    if [[ -n "$have" && "$have" == "$want" ]] && ! $REINSTALL; then
        ok "dserv-agent ${have} already current"
        return 0
    fi

    local deb_url
    deb_url=$(find_asset "$assets_json" "dserv-agent.*\\.deb$" "$PLATFORM")

    if [[ -n "$deb_url" && "$deb_url" != "null" ]]; then
        local deb_file="/tmp/dserv-agent-${tag}.deb"
        run curl -sSL -o "$deb_file" "$deb_url"
        run dpkg -i "$deb_file" || run apt-get install -f -y -qq -o DPkg::Lock::Timeout=300
        rm -f "$deb_file"
    else
        local bin_url
        bin_url=$(find_asset "$assets_json" "dserv-agent.*linux.*${PLATFORM}" "$PLATFORM")
        if [[ -z "$bin_url" || "$bin_url" == "null" ]]; then
            warn "No dserv-agent package for ${PLATFORM}"
            return
        fi
        run curl -sSL -o /usr/local/bin/dserv-agent "$bin_url"
        run chmod +x /usr/local/bin/dserv-agent
    fi

    ok "dserv-agent ${tag}"
}

step_configure_agent() {
    if $SKIP_AGENT; then return; fi

    info "Configuring dserv-agent for mesh..."

    local svc_file="/etc/systemd/system/dserv-agent.service"
    local svc_primary
    svc_primary=$(primary_service)

    # Pin the agent to what this box actually has. Without these two flags it
    # falls back to --service dserv and the built-in component list, so a
    # display box would report a dserv that isn't there and offer to install
    # one. The unit name stays dserv-agent everywhere -- the flavour lives in
    # the flags, not in a second unit to keep in step.
    echo "$COMPONENTS_JSON" | jq '.' | write_file /etc/dserv-agent/components.json
    ok "agent components: $(profile_services | tr '\n' ' ')(primary: ${svc_primary:-none})"

    # No workgroup, no flag: the agent then runs without a mesh, and an
    # empty --workgroup would swallow the next flag as its value.
    local wg_arg=""
    [[ -n "$WORKGROUP" ]] && wg_arg=" \\
    --workgroup ${WORKGROUP}"
    local rb_want rb_arg=""
    rb_want=$(reboot_wanted "$svc_file")
    [[ "$rb_want" == on ]]  && rb_arg=" \\
    --allow-reboot"
    [[ "$rb_want" == off ]] && rb_arg=" \\
    --allow-reboot=false"

    if [[ ! -f "$svc_file" ]]; then
        # No service file (standalone install) — create one
        write_file "$svc_file" <<EOF
[Unit]
Description=dserv management agent
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=/usr/local/bin/dserv-agent \\
    --registry ${REGISTRY_URL}${wg_arg} \\
    --service ${svc_primary} \\
    --components /etc/dserv-agent/components.json${rb_arg} \\
    --listen 0.0.0.0:80
Restart=always
RestartSec=5
Environment=DSERV_AGENT_TOKEN=

[Install]
WantedBy=multi-user.target
EOF
        ok "dserv-agent service created"
    else
        # Unit already exists (deb-shipped, hand-rolled, or a previous run).
        # Converge its four managed flags on what this run declares, leaving
        # every other flag alone -- --no-tls, --allow-reboot and --listen are
        # site decisions this script has no business overwriting (the one
        # exception: --allow-reboot, when this run or the profile's default
        # says so -- see reboot_wanted).
        #
        # Backed up first: a unit this script mangles is a box that cannot
        # start its own agent, which is the failure with no way back in.
        if ! $DRY_RUN; then
            cp -a "$svc_file" "${svc_file}.bootstrap-bak" 2>/dev/null || true
        fi
        ok "dserv-agent service exists — reconciling"
        set_agent_flag "$svc_file" --registry   "${REGISTRY_URL}"
        [[ -n "$WORKGROUP" ]] && set_agent_flag "$svc_file" --workgroup "${WORKGROUP}"
        set_agent_flag "$svc_file" --service    "${svc_primary}"
        set_agent_flag "$svc_file" --components /etc/dserv-agent/components.json
        [[ -n "$rb_want" ]] && set_agent_reboot "$svc_file" "$rb_want"
    fi
    if ! $DRY_RUN; then
        case $(agent_reboot_state "$svc_file") in
            on) info "Panel reboot is on (--no-allow-reboot turns it off)" ;;
            *)  info "Panel reboot is off (--allow-reboot turns it on)" ;;
        esac
    fi

    run systemctl daemon-reload
    run systemctl enable dserv-agent
}

step_stim_launcher() {
    if [[ "$STIM_MODE" != "windowed" ]]; then
        # The reverse reclassification. A box leaving the windowed class
        # (dev -> incage, dev -> server) must not keep the development
        # launcher: it shadows nothing -- the cage unit execs
        # /usr/local/stim2/stim2 directly -- but a leftover "stim2" command
        # that opens a desktop window is exactly the identity confusion a
        # retype exists to end. The marker comment is the ownership test, so
        # a hand-written wrapper at the same path survives.
        if [[ -f /usr/local/bin/stim2 ]] && \
           grep -q "installed by the dserv bootstrap" /usr/local/bin/stim2 2>/dev/null; then
            info "Removing windowed stim2 launcher (this box is no longer windowed)"
            run rm -f /usr/local/bin/stim2
        fi
        return
    fi
    if ! has_component "$STIM_COMPONENT_ID"; then
        return
    fi

    info "Installing windowed stim2 launcher (development box)..."

    # Deliberately a command, not a service. stim2 is an X11 program, so on a
    # labwc desktop it runs through XWayland -- a system unit would have to
    # guess DISPLAY and XAUTHORITY out of a user session's runtime dir and
    # would break on the next logout. A script inherits all of that from
    # whoever runs it, and matches how development actually goes: stim2 stopped
    # and restarted constantly, with its output in front of you.
    #
    # No -F, and no xrandr --rate: forcing 120 Hz is right for a cage display
    # and wrong for whatever monitor is on a desk.
    write_file /usr/local/bin/stim2 <<'LAUNCHER'
#!/bin/sh
# Windowed stim2 for a development box (installed by the dserv bootstrap).
#
# Runs in the session that invokes it, so DISPLAY / XWayland come from your
# desktop. The cage unit stim2.service -- which starts its own X server on
# tty1 -- is deliberately left disabled on this kind of box.
#
#   stim2                          1024x768 window
#   STIM2_WIDTH=1280 STIM2_HEIGHT=1024 stim2
#   stim2 -F                       fullscreen anyway; extra args win
#
# For ESS to drive this rather than a remote display, point ess/rmt_host at
# localhost -- that is a per-session choice, so provisioning does not set it.
exec /usr/local/stim2/stim2 \
    -w "${STIM2_WIDTH:-1024}" -h "${STIM2_HEIGHT:-768}" \
    -f /usr/local/stim2/config/linux.cfg "$@"
LAUNCHER
    run chmod 0755 /usr/local/bin/stim2
    ok "stim2 (windowed) -- run 'stim2' from a desktop terminal"

    # Reclassification, not merely installation.
    #
    # Every other step here only ever turns things ON: it enables what the new
    # profile declares and never touches what a previous class left running.
    # That is fine everywhere except here. Converting an incage box to dev
    # would otherwise leave the cage unit enabled and holding tty1 with its own
    # X server, while ALSO installing the windowed launcher -- both display
    # paths at once, which is the exact confusion this profile exists to end.
    # Choosing "windowed" is a statement that the cage unit must not run.
    local stim_svc
    stim_svc=$(echo "$COMPONENTS_JSON" | jq -r --arg id "$STIM_COMPONENT_ID" \
        '.components[] | select(.id == $id) | .service // empty')
    [[ -z "$stim_svc" ]] && return

    if systemctl is-enabled "$stim_svc" &>/dev/null || \
       systemctl is-active --quiet "$stim_svc" 2>/dev/null; then
        warn "Disabling ${stim_svc}: it runs fullscreen on its own X server, which a windowed box must not do"
        run systemctl disable --now "$stim_svc" || \
            warn "  could not disable ${stim_svc}; do it by hand before using the launcher"
    fi
}

# Settle the mirror's rig before anything is installed, so a mirror box that
# cannot be one fails at the top rather than after its packages land.
check_mirror() {
    [[ "$STIM_MODE" == "mirror" ]] || return 0

    local arch p
    arch=$(dpkg --print-architecture 2>/dev/null || true)
    case "$arch" in
        amd64) MIRROR_DISPLAY_SRC="${MIRROR_DISPLAY_SVC}.service" ;;
        arm64)
            for p in $MIRROR_MALI_PATHS; do
                if [[ -e "$p" ]]; then
                    fail "This board runs stim2 under Weston (vendor Mali GL, ${p}); the mirror has no Weston display unit yet"
                fi
            done
            MIRROR_DISPLAY_SRC="${MIRROR_DISPLAY_SVC}-cage.service" ;;
        *)
            fail "The mirror profile needs an amd64 (X11) or arm64 (cage) box; this one is ${arch:-unknown}" ;;
    esac

    if [[ "$MIRROR_RIG" == none ]]; then
        fail "A mirror box needs a rig: --mirror none only makes sense for leaving the mirror profile"
    fi
    if [[ -z "$MIRROR_RIG" ]]; then
        # A re-run keeps the rig the box already follows.
        local prev="${DSERV_BOX_CONF:-/etc/dserv-agent/box.conf}"
        [[ -f "$prev" ]] && MIRROR_RIG=$(sed -n 's/^mirror=//p' "$prev" | head -1)
        if [[ -z "$MIRROR_RIG" && -f "$MIRROR_DEFAULTS" ]]; then
            MIRROR_RIG=$(sed -n 's/^MIRROR_DSERV=//p' "$MIRROR_DEFAULTS" | head -1)
        fi
        [[ -n "$MIRROR_RIG" ]] && info "Preserving mirrored rig: ${MIRROR_RIG} (pass --mirror HOST to change it)"
    fi
    if [[ -z "$MIRROR_RIG" ]]; then
        fail "The mirror profile needs the rig to show: ?mirror=HOST in the URL, or --mirror HOST"
    fi
    if [[ ! "$MIRROR_RIG" =~ ^[A-Za-z0-9][A-Za-z0-9.:-]*$ ]]; then
        fail "--mirror wants a host name or address, not '${MIRROR_RIG}'"
    fi
    ok "Mirror of ${MIRROR_RIG}"
}

# A headless box (the server profile) has stim2 to render trial clips and
# never as a display: a box retyped to one from incage or dev must not keep
# stim2.service, which would take vt1 with an X server or cage of its own.
step_stim_headless() {
    [[ "$STIM_MODE" == "headless" ]] || return 0
    local stim_svc
    stim_svc=$(echo "$COMPONENTS_JSON" | jq -r --arg id "$STIM_COMPONENT_ID" \
        '.components[] | select(.id == $id) | .service // empty')
    [[ -n "$stim_svc" ]] || return 0
    if systemctl is-enabled "$stim_svc" &>/dev/null || \
       systemctl is-active --quiet "$stim_svc" 2>/dev/null; then
        warn "Disabling ${stim_svc}: a ${PROFILE} box has stim2 for trial clips, not as a display"
        run systemctl disable --now "$stim_svc" || \
            warn "  could not disable ${stim_svc}; do it by hand: systemctl disable --now ${stim_svc}"
    fi
}

step_stim_mirror() {
    local svc
    if [[ "$STIM_MODE" != "mirror" ]]; then
        # The reverse reclassification, as for the windowed launcher: a box
        # leaving the mirror class must not go on showing another rig's
        # display (nor hold vt1 against its own stim2.service).
        for svc in "$MIRROR_DRIVER_SVC" "$MIRROR_DISPLAY_SVC"; do
            if systemctl is-enabled "$svc" &>/dev/null || \
               systemctl is-active --quiet "$svc" 2>/dev/null; then
                warn "Disabling ${svc}: this box is no longer a mirror"
                run systemctl disable --now "$svc" || \
                    warn "  could not disable ${svc}; do it by hand: systemctl disable --now ${svc}"
            fi
        done
        return
    fi
    if ! has_component "$STIM_COMPONENT_ID"; then
        return
    fi

    info "Setting up the live mirror of ${MIRROR_RIG}..."

    # The display unit for this arch, not just the tools: a stim2 from before
    # the cage flavor has mirror.tcl but no unit an arm64 box can run.
    if [[ ! -f "${MIRROR_TOOLS}/mirror.tcl" || ! -f "${MIRROR_TOOLS}/systemd/${MIRROR_DISPLAY_SRC}" ]] && ! $DRY_RUN; then
        fail "stim2 has no ${MIRROR_DISPLAY_SRC} (${MIRROR_TOOLS}/systemd): it needs a newer stim2 (--reinstall after updating)"
    fi
    # stim2's postinst creates the stim user; the driver runs as it on every
    # arch, and so does the X11 display (the cage one runs as root, like the
    # cage stim2.service).
    if ! id stim &>/dev/null && ! $DRY_RUN; then
        fail "no 'stim' user: stim2's package creates it -- re-run with --reinstall after updating stim2"
    fi
    # the display, and the render node (VAAPI, a headless stim2)
    local g
    for g in video render; do
        if grep -q "^${g}:" /etc/group 2>/dev/null; then
            run adduser stim "$g" || true
        fi
    done

    # The units: package-shipped, refreshed when stim2 brings new ones.
    # Either display flavor lands under the one unit name.
    local changed=false unit src dst
    for unit in "${MIRROR_DISPLAY_SVC}:${MIRROR_DISPLAY_SRC}" \
                "${MIRROR_DRIVER_SVC}:${MIRROR_DRIVER_SVC}.service"; do
        src="${MIRROR_TOOLS}/systemd/${unit#*:}"
        dst="/etc/systemd/system/${unit%%:*}.service"
        if ! cmp -s "$src" "$dst" 2>/dev/null; then
            run install -m 0644 "$src" "$dst"
            changed=true
        fi
    done
    for src in "${MIRROR_TOOLS}"/start-stim2-mirror*.sh; do
        [[ -f "$src" ]] && run chmod 0755 "$src"
    done

    # The settings: the rig, and options the site may have edited (kept).
    if [[ ! -f "$MIRROR_DEFAULTS" ]]; then
        run install -m 0644 "${MIRROR_TOOLS}/systemd/stim2-mirror.default" "$MIRROR_DEFAULTS"
        changed=true
    fi
    local current=""
    [[ -f "$MIRROR_DEFAULTS" ]] && current=$(sed -n 's/^MIRROR_DSERV=//p' "$MIRROR_DEFAULTS" | head -1)
    if [[ "$current" != "$MIRROR_RIG" ]]; then
        sed_inplace "s/^MIRROR_DSERV=.*/MIRROR_DSERV=${MIRROR_RIG}/" "$MIRROR_DEFAULTS"
        changed=true
    fi
    run systemctl daemon-reload

    # stim2.service and the mirror's display both want the display on vt1.
    local stim_svc
    stim_svc=$(echo "$COMPONENTS_JSON" | jq -r --arg id "$STIM_COMPONENT_ID" \
        '.components[] | select(.id == $id) | .service // empty')
    if [[ -n "$stim_svc" ]] && { systemctl is-enabled "$stim_svc" &>/dev/null || \
                                 systemctl is-active --quiet "$stim_svc" 2>/dev/null; }; then
        warn "Disabling ${stim_svc}: a mirror box's display is ${MIRROR_DISPLAY_SVC}"
        run systemctl disable --now "$stim_svc" || \
            warn "  could not disable ${stim_svc}; do it by hand before the mirror can start"
    fi

    # Running units pick up a new rig or new units now; the start step
    # enables them (and starts them on a fresh box).
    if $changed; then
        run systemctl try-restart "$MIRROR_DISPLAY_SVC" "$MIRROR_DRIVER_SVC" || true
    fi
    ok "mirror of ${MIRROR_RIG}: journalctl -fu ${MIRROR_DRIVER_SVC}"
}

# Settle a desk rig's two outputs before anything is installed, as
# check_mirror does a mirror's rig. With none named anywhere the box is still
# provisioned (stim2 on one screen) and step_stim_dualhead says how to finish;
# half a pair, or a name that is not an output name, stops here.
check_dualhead() {
    [[ "$STIM_MODE" == "dualhead" ]] || return 0

    local arch
    arch=$(dpkg --print-architecture 2>/dev/null || true)
    if [[ "$arch" != amd64 ]]; then
        fail "The ${PROFILE} profile needs an amd64 box with Xorg (two X screens of one GPU); this one is ${arch:-unknown}"
    fi

    if [[ -z "$DUALHEAD_DESK" || -z "$DUALHEAD_STIM" ]]; then
        # A re-run keeps the box's own outputs: box.conf, else the settings
        # of a dual-head install-dualhead.sh finished by hand (its X config
        # is there; a failed run leaves only the seeded defaults).
        local prev="${DSERV_BOX_CONF:-/etc/dserv-agent/box.conf}" d="" s="" kept=false
        if [[ -f "$prev" ]]; then
            d=$(sed -n 's/^desk_output=//p' "$prev" | head -1)
            s=$(sed -n 's/^stim_output=//p' "$prev" | head -1)
        fi
        if [[ -z "$d" && -z "$s" && -f "$DUALHEAD_DEFAULTS" && -f "$DUALHEAD_XCONF" ]]; then
            d=$(sed -n 's/^DESK_OUTPUT=//p' "$DUALHEAD_DEFAULTS" | head -1)
            s=$(sed -n 's/^STIM_OUTPUT=//p' "$DUALHEAD_DEFAULTS" | head -1)
        fi
        if [[ -z "$DUALHEAD_DESK" && -n "$d" ]]; then DUALHEAD_DESK="$d"; kept=true; fi
        if [[ -z "$DUALHEAD_STIM" && -n "$s" ]]; then DUALHEAD_STIM="$s"; kept=true; fi
        if $kept; then
            info "Preserving dual-head outputs: desk ${DUALHEAD_DESK:-?}, stim ${DUALHEAD_STIM:-?} (pass --desk/--stim to change them)"
        fi
    fi

    if [[ -z "$DUALHEAD_DESK" && -z "$DUALHEAD_STIM" ]]; then
        DUALHEAD_SKIP=true
        warn "No outputs named for the two monitors (?desk=&stim= or --desk/--stim):"
        warn "  provisioning goes on with stim2 on one screen; the outputs are listed at the end"
        return 0
    fi
    if [[ -z "$DUALHEAD_DESK" || -z "$DUALHEAD_STIM" ]]; then
        fail "Name both monitors' outputs, --desk OUTPUT --stim OUTPUT (have desk '${DUALHEAD_DESK}', stim '${DUALHEAD_STIM}')"
    fi
    local o
    for o in "$DUALHEAD_DESK" "$DUALHEAD_STIM"; do
        if [[ ! "$o" =~ ^[A-Za-z][A-Za-z0-9-]*$ ]]; then
            fail "--desk/--stim want an output name such as DP-1 or HDMI-1, not '${o}'"
        fi
    done
    if [[ "$DUALHEAD_DESK" == "$DUALHEAD_STIM" ]]; then
        fail "--desk and --stim must be different outputs (both are ${DUALHEAD_DESK})"
    fi
    ok "Two monitors: desktop on ${DUALHEAD_DESK}, stim2 on ${DUALHEAD_STIM}"
}

# The box's display outputs, in the modesetting driver's names (the kernel's
# HDMI-A-1 is the driver's HDMI-1), for picking --desk and --stim.
dualhead_list_outputs() {
    local c name
    for c in /sys/class/drm/card[0-9]*-*; do
        [[ -f "$c/status" ]] || continue
        name=${c##*/}
        name=${name#card*-}
        name=${name/#HDMI-[AB]-/HDMI-}
        printf '        %-10s %s\n' "$name" "$(cat "$c/status" 2>/dev/null)"
    done
}

# A desk rig: stim2's own installer makes stim2.service two X screens of one
# server. Runs before the windowed, mirror and headless steps: taking a
# dual-head away restarts stim2.service, and those steps then turn it off
# where the new class has no use for it.
step_stim_dualhead() {
    local prev="${DSERV_BOX_CONF:-/etc/dserv-agent/box.conf}"
    if [[ "$STIM_MODE" != "dualhead" ]]; then
        # The reverse reclassification, as for the mirror -- but only on a
        # box the bootstrap made a desk rig. A dual-head set up by hand on an
        # incage box is the site's, and an incage re-run that only updates
        # components must not take it down.
        [[ -f "$DUALHEAD_XCONF" || -f "$DUALHEAD_DROPIN" ]] || return 0
        if [[ -f "$prev" ]] && grep -qx 'stim_mode=dualhead' "$prev"; then
            warn "Removing the two-monitor setup: this box is no longer a desk rig"
            if [[ -f "${DUALHEAD_TOOLS}/install-dualhead.sh" ]]; then
                run sh "${DUALHEAD_TOOLS}/install-dualhead.sh" --remove || \
                    warn "  could not remove it; do it by hand: sudo sh ${DUALHEAD_TOOLS}/install-dualhead.sh --remove"
            else
                run rm -f "$DUALHEAD_XCONF" "$DUALHEAD_DROPIN"
                run systemctl daemon-reload
            fi
        else
            info "Two-monitor (dual-head) setup found, set up by hand: kept."
            info "  ?profile=deskrig manages it; ${DUALHEAD_TOOLS}/install-dualhead.sh --remove takes it away"
        fi
        return 0
    fi
    has_component "$STIM_COMPONENT_ID" || return 0

    if $DUALHEAD_SKIP; then
        warn "No outputs named for the two monitors, so stim2 runs on one screen for now."
        warn "  This box's outputs:"
        dualhead_list_outputs
        warn "  Finish with: curl -sSL \"${REGISTRY_URL}/setup?profile=${PROFILE}&desk=OUTPUT&stim=OUTPUT\" | bash"
        return 0
    fi
    if [[ ! -f "${DUALHEAD_TOOLS}/install-dualhead.sh" ]] && ! $DRY_RUN; then
        warn "stim2 has no ${DUALHEAD_TOOLS}: it needs a newer stim2 (--reinstall after updating)."
        warn "  stim2 runs on one screen for now."
        return 0
    fi

    info "Setting up the two monitors: desktop on ${DUALHEAD_DESK}, stim2 on ${DUALHEAD_STIM}..."
    # The desktop runs as the box's developer: the user who owns the ESS
    # tree (resolve_ess_user, as the script sync uses), so the browser
    # profile and anything a terminal there makes are theirs. An account
    # that does not exist (the 'lab' fallback on a box with none, as in a
    # panel retype) is not passed, and the installer keeps the user it has.
    local -a args=(--desk "$DUALHEAD_DESK" --stim "$DUALHEAD_STIM")
    local desk_user
    desk_user=$(resolve_ess_user)
    if [[ -n "$desk_user" ]] && id "$desk_user" &>/dev/null; then
        args+=(--desk-user "$desk_user")
    fi
    if $DRY_RUN; then
        info "[dry-run] sh ${DUALHEAD_TOOLS}/install-dualhead.sh ${args[*]}"
        return 0
    fi
    # Its output is short and says what the box has (the outputs it found,
    # and why it refused if it did), so it is shown, not only logged. It
    # installs the desktop's packages and restarts stim2.service.
    local out rc=0
    out=$(sh "${DUALHEAD_TOOLS}/install-dualhead.sh" "${args[@]}" 2>&1) || rc=$?
    echo "$out" >> "$LOG_FILE"
    echo "$out" | sed 's/^/        /'
    if [[ $rc -eq 0 ]]; then
        ok "two monitors: desktop on ${DUALHEAD_DESK}, stim2 on ${DUALHEAD_STIM} (check: sh ${DUALHEAD_TOOLS}/check-dualhead.sh)"
    else
        warn "The two-monitor setup did not complete (its output above says why); stim2 is left on one screen."
        warn "  Fix it and re-run with --desk OUTPUT --stim OUTPUT"
    fi
}

step_configure_dserv() {
    if ! has_component dserv; then
        info "No dserv in profile ${PROFILE} — skipping dserv config"
        return
    fi

    info "Configuring dserv..."

    # The registry pair, DECLARED (local/rig.tcl): mesh, the scripts sync
    # and netmon all take it from these settings via config/rig_settings.tcl,
    # which exports them to the environment before any subprocess starts.
    # etc/mesh.conf is not written any more -- nothing ever read it (not
    # dserv, not the agent; the same disease as role.conf below), and
    # existing copies are inert. Clean by hand:
    #   rm -f ${DSERV_INSTALL_DIR}/etc/mesh.conf
    declare_setting registry url "${REGISTRY_URL}"
    if [[ -z "$WORKGROUP" ]]; then
        info "no workgroup to declare (join one any time: --scripts-only --workgroup NAME)"
    elif $WORKGROUP_EXPLICIT; then
        # An explicit --workgroup IS the operator declaring: it replaces an
        # earlier answer (a box moving workgroups), and a running dserv
        # adopts it at its next restart. The template default only SEEDS.
        redeclare_setting registry workgroup "${WORKGROUP}"
    else
        declare_setting registry workgroup "${WORKGROUP}"
    fi

    # No role.conf here. It was written whenever --role was given and read by
    # nothing -- not dserv, not the agent, not a Tcl script. The declaration
    # that matters is role= in box.conf, which the agent reads on every status
    # call and reports to the fleet page. A second copy could only ever drift
    # from it, and being written by the provisioner made it look authoritative.
    #
    # Deliberately NOT removing an existing one: deleting files a profile does
    # not own is not this step's business, and the orphans are inert. Clean
    # them by hand:  rm -f ${DSERV_INSTALL_DIR}/etc/role.conf

    ok "dserv configured"
}

step_sync_scripts() {
    # This step unzips the registry's export OVER ~/systems/ess with -o, so the
    # registry copy wins every collision. That is right for a box being
    # provisioned and wrong for one already in service: the .sync_base.json
    # files in that tree exist because a 3-way conflict-detecting sync owns it,
    # and this step knows nothing about them. That is why the whole step is
    # OPT-IN (--scripts / --scripts-only): the default box runs the stock
    # systems tree that ships with dserv (blinky) and syncs nothing -- which
    # also means it declares NO ess system_path, so essconf's stock fallback
    # stays in charge. Everything below, the declaration included, happens
    # only when a sync was asked for.
    # ESS systems are run by dserv; a display box has nothing to run them with.
    if ! has_component dserv; then
        info "No dserv in profile ${PROFILE} — skipping ESS script sync"
        return
    fi

    if ! $SYNC_SCRIPTS && $PROFILE_SCRIPTS; then
        warn "ESS scripts not synced (--skip-scripts): a ${PROFILE} box computes for a"
        warn "rig from its OWN tree, and a stale one is refused. Sync before use:"
        warn "  curl -sSL ${REGISTRY_URL}/setup | sudo bash -s -- --scripts-only --workgroup NAME"
        return
    fi
    if ! $SYNC_SCRIPTS; then
        info "ESS scripts not synced (the default): this box runs the stock"
        info "systems tree (blinky). Pull a workgroup's scripts any time with:"
        info "  curl -sSL ${REGISTRY_URL}/setup | sudo bash -s -- --scripts-only --workgroup NAME"
        return
    fi
    if [[ -z "$WORKGROUP" ]]; then
        warn "No workgroup to pull scripts from: name one with --workgroup NAME"
        return
    fi

    # Scripts live in <ess user>/systems/ess/, owned by that user. The user
    # resolves through resolve_ess_user, and the home dir through
    # user_home_dir -- never from a hardcoded /home path; the /home/lab
    # hardcode silently skipped the sync on any box provisioned from a
    # personal account.
    local ess_user user_home
    ess_user=$(resolve_ess_user)
    user_home=$(user_home_dir "$ess_user")

    if [[ -z "$user_home" || ! -d "$user_home" ]]; then
        warn "No home directory for user '${ess_user}' (--user to override), skipping script sync"
        return
    fi

    # Where the tree lives, and pointing ESS at it: "ess system_path",
    # DECLARED (local/rig.tcl). Without a declaration, essconf's fallback
    # aims ESS_SYSTEM_PATH at the deb's own /usr/local/dserv/systems
    # payload -- a stale packaged tree -- and the sync below lands in a
    # directory ESS never reads, while the sync badge reports the deb
    # tree's drift as pending changes. ESS_DATA_DIR stays a rig choice and
    # is deliberately not declared here.
    #
    # An EXPLICIT --systems-path both aims the sync and REDECLARES the
    # path: the workgroup and the tree must move together, because the
    # scripts subprocess's ongoing sync pulls the DECLARED workgroup into
    # the DECLARED path -- a mismatched pair would pull one workgroup's
    # scripts into another's tree. One tree per workgroup is the
    # two-workgroup pattern, and switching is a re-run of the other pair
    # (a near-no-op sync); a running dserv adopts the staged pair at its
    # next restart.
    local sys_root
    if $SYSTEMS_PATH_EXPLICIT; then
        sys_root="${SYSTEMS_PATH}"
        redeclare_setting ess system_path "${sys_root}"
    else
        sys_root="${user_home}/systems"
        # Three cases, because this bootstrap USED to write
        # local/pre-systemdir.tcl and rigs in the field carry every vintage:
        local systemdir_conf="${DSERV_INSTALL_DIR}/local/pre-systemdir.tcl"
        local rig_file="${DSERV_INSTALL_DIR}/local/rig.tcl"
        if [[ -f "$rig_file" ]] && \
           grep -qE '^setting[[:space:]]+ess[[:space:]]+system_path([[:space:]]|$)' "$rig_file"; then
            # Declared already (the gear, an earlier run, or dserv's
            # first-boot adoption of a legacy file). Sync into the DECLARED
            # tree, not the default: the declaration is the rig's answer.
            local declared_root
            declared_root=$(rig_setting_value ess system_path)
            [[ -n "$declared_root" ]] && sys_root="$declared_root"
            # A leftover bootstrap-written pre-systemdir.tcl is superseded
            # -- retire it, but only when it is purely ours: our marker and
            # nothing but our one statement.
            if [[ -f "$systemdir_conf" ]] && \
               grep -q "written by dserv bootstrap" "$systemdir_conf" && \
               [[ $(grep -cvE '^[[:space:]]*(#|$)' "$systemdir_conf") -eq 1 ]]; then
                run mv "$systemdir_conf" "${systemdir_conf}.retired-$(date +%F)"
                ok "retired bootstrap-written pre-systemdir.tcl (superseded by the declaration)"
            fi
        elif [[ -f "$systemdir_conf" ]]; then
            # Legacy file, not yet adopted: dserv's first boot on a current
            # build adopts its value into rig.tcl and flags the file as
            # superseded. Leave both alone -- declaring a recomputed path
            # here could disagree with a hand-tuned one.
            info "legacy pre-systemdir.tcl present; dserv adopts it into rig.tcl at first boot"
        else
            declare_setting ess system_path "${sys_root}"
        fi
    fi

    info "Syncing ESS scripts from registry (workgroup ${WORKGROUP} -> ${sys_root}/ess)..."

    # The export endpoint returns a zip of all systems + libs for the workgroup
    local export_url="${REGISTRY_URL}/api/v1/ess/export/${WORKGROUP}"
    local zip_file="/tmp/ess-export-${WORKGROUP}.zip"

    # Check if the registry has ESS scripts for this workgroup
    local resp_code
    resp_code=$(curl -sSL -o /dev/null -w "%{http_code}" "$export_url" 2>/dev/null || echo "000")

    if [[ "$resp_code" != "200" ]]; then
        info "No ESS scripts available for ${WORKGROUP} (HTTP ${resp_code}), skipping"
        return
    fi

    # step_prerequisites installs unzip, but --scripts-only skips that step
    # and an install can fail, and on a minimal image this was the second way
    # this step took the run down with it -- an unguarded command substitution
    # under errexit. Skip the sync rather than abort: scripts are recoverable
    # from the panel, an unregistered box is not.
    if ! command -v unzip &>/dev/null; then
        warn "unzip is not installed — skipping script sync (apt install unzip, then re-run)"
        return
    fi

    # Checked, retried, and tested whole before anything is unpacked. run()
    # sends curl's error to the log only, and --scripts-only runs this step
    # bare under errexit: a transfer cut short (curl 56, a TLS read error, on
    # the MeLE 2026-12-20) ended the run right here with nothing on the
    # console. -f makes an HTTP error a failure rather than a body to unzip;
    # unzip -t catches a truncated zip that curl did not report.
    if $DRY_RUN; then
        info "[dry-run] download ${export_url} and unpack it into ${sys_root}/ess"
        return
    fi
    local try fetched=false
    for try in 1 2 3; do
        rm -f "$zip_file"
        if run curl -fsSL -o "$zip_file" "$export_url" && [[ -s "$zip_file" ]] \
           && unzip -tqq "$zip_file" &>/dev/null; then
            fetched=true
            break
        fi
        if [[ $try -lt 3 ]]; then
            warn "Scripts download incomplete (try ${try}/3), retrying..."
            sleep 2
        fi
    done
    if ! $fetched; then
        rm -f "$zip_file"
        warn "Could not download the workgroup's scripts (curl's error is in ${LOG_FILE}); the tree is unchanged"
        warn "  re-run with --scripts-only to try again"
        return
    fi

    local dest="${sys_root}/ess"

    # Say what is about to be replaced. unzip -o is silent about collisions, so
    # without this the log of a destructive step looks identical to a first
    # install -- and "how many scripts were already there" is the one number
    # you want when someone asks what happened to their edits.
    # -d first: find exits 1 on a missing path, and under set -euo pipefail
    # that status propagates out of the pipeline and kills the whole bootstrap.
    # On a FRESH box $dest does not exist yet -- mkdir is two lines below -- so
    # counting what was there stranded exactly the boxes with nothing to count.
    # The provision died here, before identity was recorded or the time role
    # applied, and looked like a components-only install that would not register.
    local existing=0
    if [[ -d "$dest" ]]; then
        existing=$(find "$dest" -type f \( -name "*.tcl" -o -name "*.tm" \) 2>/dev/null | wc -l || echo 0)
    fi
    if [[ "$existing" -gt 0 ]]; then
        warn "Overwriting ${existing} existing scripts in ${dest} (the registry copy wins; push local work first)"
    fi

    # dserv runs as root but the ess user keeps ownership of their tree.
    # The group is LOOKED UP, not assumed to match the user name: that is a
    # Debian useradd convention, not a rule. On macOS the primary group is
    # staff, so "sheinb:sheinb" fails -- and the || true made that silent,
    # leaving a whole workgroup's tree root-owned inside someone's home.
    local ess_group
    ess_group=$(id -gn "$ess_user" 2>/dev/null || echo "$ess_user")

    run mkdir -p "$dest"
    local zip_list
    zip_list=$(unzip -Z1 "$zip_file" 2>/dev/null) || zip_list=""
    if ! run unzip -o "$zip_file" -d "$dest"; then
        # Part of the tree may be unpacked, as root: hand it back before
        # saying so, rather than leaving root-owned files in their home.
        rm -f "$zip_file"
        run chown -R "${ess_user}:${ess_group}" "$dest" || true
        warn "Unpacking the workgroup's scripts failed (see ${LOG_FILE}); the tree may be partly updated"
        warn "  re-run with --scripts-only to finish it"
        return
    fi
    rm -f "$zip_file"

    # Provisioning treats the registry as the whole truth for this tree:
    # unzip -o makes the registry win every collision, and this block makes
    # it win on existence too. A script file the export does not contain
    # (leftover from a re-provisioned or cloned box, or deleted from the
    # registry since the box last synced) would otherwise sit in the tree
    # as a "local new" sync-badge entry forever. Quarantine, never delete:
    # same .trash naming the Sync modal's stash uses, so it's recoverable.
    # Scope mirrors the sync scan exactly -- *.tcl/*.js at system and
    # protocol depth plus lib/*.tm; deeper paths (db/, data/, scripts/)
    # are not sync-managed and are left alone.
    local stamp trash rel n_quarantined=0
    stamp=$(date +%Y%m%d_%H%M%S)
    trash="${dest}/.trash"
    while IFS= read -r rel; do
        [[ -z "$rel" ]] && continue
        if ! grep -qxF "$rel" <<< "$zip_list"; then
            run mkdir -p "$trash"
            run mv "${dest}/${rel}" "${trash}/${stamp}_${rel//\//_}"
            warn "Quarantined ${rel} (not in registry) -> .trash/"
            n_quarantined=$((n_quarantined+1))
        fi
    done < <(cd "$dest" && find . -mindepth 2 -maxdepth 3 -type f \
        \( -name '*.tcl' -o -name '*.js' -o \( -path './lib/*' -name '*.tm' \) \) \
        ! -path '*/.*' 2>/dev/null | sed 's|^\./||')
    if [[ "$n_quarantined" -gt 0 ]]; then
        info "Quarantined ${n_quarantined} unknown script(s) to ${trash}"
    fi

    if ! run chown -R "${ess_user}:${ess_group}" "$dest"; then
        warn "Could not chown ${dest} to ${ess_user}:${ess_group} — fix ownership by hand"
    fi

    local file_count
    file_count=$(find "$dest" -type f \( -name "*.tcl" -o -name "*.tm" \) 2>/dev/null | wc -l)
    ok "Synced ${file_count} scripts to ${dest}"
}

step_power_mgmt() {
    info "Disabling network power management (wired EEE + Wi-Fi powersave)..."

    # Both were found ON by default on production Pis (2026-08-03) and both
    # sit directly on paths this platform cares about: EEE's low-power-idle
    # wake latency jitters PTP and burst delivery on the wired port, and
    # brcmfmac Wi-Fi powersave is a known goes-deaf/drops-association cause
    # (worst at in-cage signal levels), compounded by NetworkManager giving
    # up re-association after 4 tries. Canonical copies + full rationale:
    # dserv repo systemd/dserv-disable-eee@.service + wifi-powersave-off.conf.
    #
    # Applying the EEE setting renegotiates the link (~5 s) -- fine during
    # provisioning, which is why this runs before services start.

    if ! $DRY_RUN; then
        write_file /etc/systemd/system/dserv-disable-eee@.service <<'UNIT'
[Unit]
# Force Energy-Efficient Ethernet OFF on %i at every boot. LPI wake latency
# sits on the PTP/box path; the distro default is not off. Host-side disable
# is sufficient for the link (EEE is negotiated). Tolerant ExecStart: a NIC
# without EEE already IS off. Canonical copy: dserv repo systemd/.
Description=Disable Energy-Efficient Ethernet on %i (latency/PTP jitter)
ConditionPathExists=/sys/class/net/%i
After=sys-subsystem-net-devices-%i.device

[Service]
Type=oneshot
ExecStart=-/usr/sbin/ethtool --set-eee %i eee off
RemainAfterExit=yes

[Install]
WantedBy=multi-user.target
UNIT
    fi
    run systemctl daemon-reload

    local wired
    wired=$(ip -o link show 2>/dev/null | awk -F': ' '$2 ~ /^(eth|en)/ {print $2; exit}')
    if [[ -n "$wired" ]]; then
        # Guarded like every other --now in this script, and for a reason that
        # cost a provision: inside a chroot systemd refuses --now outright
        # ("cannot be used when systemd is not running"), the unguarded run
        # returned nonzero, and errexit took the whole bootstrap down HERE --
        # upstream of step_record_identity, so the box installed everything and
        # was left with no profile, no time role and no registration. Enabling
        # still succeeded; only the immediate start could not happen, which on
        # an image being baked is exactly right: it starts on first boot.
        if run systemctl enable --now "dserv-disable-eee@${wired}"; then
            ok "EEE off on ${wired} (persists across boots)"
        else
            warn "Could not start dserv-disable-eee@${wired} now (no running systemd?); it is enabled and will apply on boot"
        fi
    else
        info "No wired interface detected; enable later: systemctl enable --now dserv-disable-eee@<iface>"
    fi

    if [[ -d /etc/NetworkManager/conf.d ]]; then
        if ! $DRY_RUN; then
            write_file /etc/NetworkManager/conf.d/wifi-powersave-off.conf <<'NMCONF'
# Installed by the dserv bootstrap. Canonical copy + rationale: dserv repo
# systemd/wifi-powersave-off.conf. [connection] keys are NM-level DEFAULTS,
# so netplan profile regeneration cannot revert them.
[connection]
# 2 = disable Wi-Fi power save (brcmfmac goes-deaf/drop syndrome)
wifi.powersave = 2
# 0 = retry association forever (NM default blocks the profile after 4 tries)
connection.autoconnect-retries = 0
NMCONF
        fi
        # Same guard: NetworkManager is not running in a chroot, and this
        # step is tuning -- never a reason to strand the box unrecorded.
        run systemctl reload NetworkManager || \
            warn "Could not reload NetworkManager (not running?); the config applies on its next start"
        local wifi
        wifi=$(ip -o link show 2>/dev/null | awk -F': ' '$2 ~ /^wl/ {print $2; exit}')
        if [[ -n "$wifi" ]] && command -v iw &>/dev/null; then
            run iw dev "$wifi" set power_save off
        fi
        ok "Wi-Fi powersave off + retry-forever (NetworkManager conf.d)"
    else
        info "No NetworkManager conf.d (dhcpcd-era OS): add 'iw dev wlan0 set power_save off' to a boot script if Wi-Fi matters"
    fi
}

step_retire_services() {
    # Turn OFF what the profile excludes. Every install step only ever turns
    # things on, so without this a retype leaves the previous class running
    # underneath the new one: the old dev Pi still starting fullscreen stim2
    # on every boot, the box demoted to a display still running dserv.
    # RETIRE_SERVICES is resolved by the registry from the components this
    # profile does NOT include, and is empty for explicit ?components= runs.
    # (The windowed case is different -- stim2 IS in the dev profile, its
    # service just must not run -- and stays with step_stim_launcher and
    # profile_services.)
    local svc
    for svc in $RETIRE_SERVICES; do
        if systemctl is-enabled "$svc" &>/dev/null || \
           systemctl is-active --quiet "$svc" 2>/dev/null; then
            warn "Disabling ${svc}: the ${PROFILE} profile does not include it"
            run systemctl disable --now "$svc" || \
                warn "  could not disable ${svc}; do it by hand: systemctl disable --now ${svc}"
        fi
    done
}

step_record_identity() {
    # A re-run WITHOUT --role/--time-role PRESERVES what box.conf already
    # declares: an absent flag means "no change", not "erase" -- otherwise a
    # routine components-only retype would silently strip declarations made
    # earlier (and a preserved time_role also re-applies below, which is the
    # convergence re-runs promise). Pass the literal word "none" to
    # deliberately clear one.
    local prev="${DSERV_BOX_CONF:-/etc/dserv-agent/box.conf}"
    if [[ "$ROLE" == none ]]; then
        ROLE=""
    elif [[ -z "$ROLE" && -f "$prev" ]]; then
        ROLE=$(sed -n 's/^role=//p' "$prev" | head -1)
    fi
    if [[ "$TIME_ROLE" == none ]]; then
        TIME_ROLE=""
    elif [[ -z "$TIME_ROLE" && -f "$prev" ]]; then
        TIME_ROLE=$(sed -n 's/^time_role=//p' "$prev" | head -1)
        [[ -n "$TIME_ROLE" ]] && info "Preserving declared time role: ${TIME_ROLE} (pass --time-role none to clear)"
    fi

    # The durable record of what this box was provisioned AS. Every other
    # trace of the profile is a side effect -- which packages landed, which
    # units are enabled -- so before this file existed a box could not be
    # asked what it is, and a repurposed one kept its old behavior with
    # nothing to flag the mismatch. Re-running the bootstrap with a different
    # ?profile= rewrites it, which makes that re-run the retype operation of
    # record. The agent reads this file and reports it on /api/status.
    local installed_components
    installed_components=$(echo "$COMPONENTS_JSON" | jq -r '[.components[].id] | join(",")')
    # Only a mirror box follows a rig; check_mirror has settled which.
    local mirror_rig=""
    [[ "$STIM_MODE" == "mirror" ]] && mirror_rig="$MIRROR_RIG"
    # Only a desk rig has two monitors; check_dualhead has settled which.
    local desk_output="" stim_output=""
    if [[ "$STIM_MODE" == "dualhead" ]]; then
        desk_output="$DUALHEAD_DESK"
        stim_output="$DUALHEAD_STIM"
    fi
    write_file /etc/dserv-agent/box.conf <<EOF
# Declared identity for this box -- written by the dserv bootstrap.
# Retype: curl -sSL ${REGISTRY_URL}/setup?profile=<name> | bash
# (script sync is opt-in, so local work in ~/systems/ess is kept)
#
# stim_mode "" = cage default (stim2.service fullscreen on its own X server);
# "windowed" = development launcher, fullscreen unit disabled;
# "mirror" = live mirror of the rig in mirror=, stim2.service disabled;
# "headless" = stim2 for trial clips only (server), stim2.service disabled;
# "dualhead" = desktop on desk_output, stim2.service fullscreen on stim_output.
profile=${PROFILE}
stim_mode=${STIM_MODE}
components=${installed_components}
workgroup=${WORKGROUP}
registry=${REGISTRY_URL}
role=${ROLE}
time_role=${TIME_ROLE}
mirror=${mirror_rig}
desk_output=${desk_output}
stim_output=${stim_output}
provisioned=$(date -u +%Y-%m-%dT%H:%M:%SZ)
EOF
    ok "Recorded identity: profile=${PROFILE}${STIM_MODE:+ (${STIM_MODE})} in /etc/dserv-agent/box.conf"
}

# Converge a service's unit file on the payload: install it when systemd has
# never been shown one, refresh it when the /etc copy has fallen behind.
#
# The package owns the INSTALL now -- dserv's postinst places dserv.service the
# same way stim2's places its own -- but it deliberately never overwrites, so
# nothing in the system refreshes a copy once it exists. Two gaps land here:
#   - the run where the package never got a say. The bootstrap SKIPS installing
#     a component already at the target version, so a box carrying a dserv from
#     before that postinst change gets no postinst and therefore no unit, and a
#     re-run to repair it would skip the deb and repair nothing.
#   - the box whose unit predates settings the payload has since gained. See
#     the refresh branch: this is the entire deployed fleet.
#
# The symptom is worth recognizing: the whole start step collapses into
# "dserv failed to enable/start" and then "dserv not running", for a unit
# systemd has simply never been shown (dserv-dev, amd64/trixie, 2026-08-24).
# Every message points at dserv; none of them says "no such unit".
#
# Sourced only from the dserv payload, and named only by the service. stim2's
# postinst installs its own unit AND PICKS THE FLAVOR while doing it (x11 on
# amd64, cage or weston on arm64, all landing as stim2.service), so copying
# /usr/local/stim2/systemd/stim2.service by name would install the arm64 cage
# unit onto an amd64 box -- a working service replaced by a plausible one.
ensure_unit() {
    local svc="$1"
    local src="/usr/local/dserv/systemd/${svc}.service"
    local dst="/etc/systemd/system/${svc}.service"

    [[ -f "$src" ]] || return 0

    # An /etc copy that has fallen behind the payload gets REFRESHED, not
    # merely reported.
    #
    # This started as a warning, on the theory that a unit under
    # /etc/systemd/system is admin territory. The fleet says otherwise. Both
    # rig Pis were checked before this was written (raspberrypi.local,
    # rpi500.local, 2026-08-24) and both were running units copied once by
    # install-dserv-service.sh and never touched since -- rpi500's from March,
    # raspberrypi's from July -- each missing two settings that had shipped in
    # the payload in the meantime:
    #     Environment=UWS_HTTP_MAX_HEADERS_SIZE=32768   (the 431-on-FQDN fix)
    #     TimeoutStopSec=20                             (else 90s on every stop)
    # Neither carried a single line the payload did not. Nothing has ever
    # propagated a unit change to a deployed box, and a warning on a box nobody
    # is watching propagates nothing either.
    #
    # Safe because per-site customization has a place that survives this: a
    # drop-in under ${svc}.service.d/ is untouched by replacing the unit FILE,
    # and this unit's own comments already steer edits there ("don't edit this
    # unit; mask the waiter"). The office-stim core-dump trap is exactly that
    # shape and rides through.
    #
    # The backup is written ONCE and never overwritten. The irreplaceable thing
    # is whatever was here before the bootstrap first touched it -- a hand-edit
    # somebody made years ago; every later state is just a payload version,
    # recoverable from the payload itself. Overwriting the backup on each
    # refresh would quietly destroy the only copy worth keeping.
    if [[ -f "$dst" ]]; then
        if cmp -s "$src" "$dst"; then return 0; fi
        if [[ ! -e "${dst}.bootstrap-bak" ]]; then
            run cp -a "$dst" "${dst}.bootstrap-bak"
        fi
        run install -m 0644 "$src" "$dst"
        run systemctl daemon-reload
        ok "refreshed ${svc}.service from the payload (previous kept at ${dst}.bootstrap-bak)"
        # Says it plainly rather than acting: a running unit keeps the settings
        # it started with, and restarting dserv is not something a provisioning
        # re-run gets to do to a rig that may be mid-session. Same call the
        # component install already makes about a dserv replaced underneath
        # itself -- announce the skew, let a human pick the moment.
        info "  ${svc} keeps its old settings until the next restart"
        return 0
    fi

    # No /etc copy. If systemd still knows the unit it lives somewhere else --
    # /lib, /run, a distro package -- and that is someone else's answer.
    if systemctl cat "${svc}.service" &>/dev/null; then return 0; fi

    run install -m 0644 "$src" "$dst"
    run systemctl daemon-reload
    ok "installed ${svc}.service from the dserv payload"
}

step_start_services() {
    info "Starting services..."

    if ! $SKIP_AGENT; then
        # restart, not start: we just replaced /usr/local/bin/dserv-agent, and
        # start is a no-op on a unit that is already running -- which would
        # leave the OLD binary serving from an unlinked inode, so a bootstrap
        # re-run to update the agent would appear to work and change nothing.
        # restart also starts a stopped unit, so it covers the fresh case.
        run systemctl restart dserv-agent || warn "dserv-agent failed to start"
    fi

    # Start what this profile installed, not a hardcoded dserv. On a display
    # box that is stim2; starting (and verifying) dserv there reported a
    # failure for something that was never meant to exist.
    #
    # enable --now, not start. A package install deliberately does not enable
    # daemons (see dpkg/postinst), but provisioning a box is the opposite
    # decision: the whole point is that it comes back by itself after a power
    # cut. Starting without enabling is how the display box ended up one
    # reboot away from coming up dark -- running, but only until it wasn't.
    local svc
    for svc in $(profile_services); do
        ensure_unit "$svc"
        run systemctl enable --now "$svc" || warn "${svc} failed to enable/start"
    done

    sleep 2

    for svc in $(profile_services); do
        if systemctl is-active --quiet "$svc" 2>/dev/null; then
            ok "${svc} running"
        else
            warn "${svc} not running (journalctl -u ${svc})"
        fi
    done

    if ! $SKIP_AGENT; then
        if systemctl is-active --quiet dserv-agent 2>/dev/null; then
            ok "dserv-agent running"
        else
            warn "dserv-agent not running (journalctl -u dserv-agent)"
        fi
    fi
}

step_time_role() {
    [[ -z "$TIME_ROLE" ]] && return

    # Converge the DECLARED time role, exactly as a human would: fetch the
    # registry's own /ptp/setup installer and hand it the declaration. That
    # detour is what makes this work on a display box with no dserv package,
    # and keeps role semantics in one place -- dserv-ptp-setup still owns
    # every preflight and refusal.
    #
    # Failures WARN, never abort: a box whose grandmaster happens to be down
    # at provision time is still correctly provisioned -- the declaration is
    # already recorded in box.conf, and the panel's "Apply declared" (or a
    # re-run) converges it later.
    local trole="${TIME_ROLE%% *}"
    local targ="${TIME_ROLE#* }"
    case "$trole" in
        grandmaster|client|ntp-client) ;;
        *) warn "Unknown time role '${trole}' (grandmaster|client|ntp-client) — recorded but not applied"; return ;;
    esac
    if [[ "$targ" == "$TIME_ROLE" || -z "$targ" ]]; then
        warn "Time role '${trole}' needs an argument (IFACE or SERVER) — recorded but not applied"
        return
    fi

    info "Applying declared time role: ${trole} ${targ}..."
    local ts
    ts=$(curl -fsSL "${REGISTRY_URL}/ptp/setup") || ts=""
    if [[ -z "$ts" || "${ts:0:2}" != '#!' ]]; then
        warn "Could not fetch ${REGISTRY_URL}/ptp/setup — apply later: dserv-ptp-setup ${trole} ${targ}"
        return
    fi
    if $DRY_RUN; then
        info "[dry-run] dserv-ptp-setup ${trole} ${targ}"
        return
    fi
    if bash -c "$ts" ptp-setup "$trole" "$targ"; then
        ok "Time role applied: ${trole} ${targ}"
    else
        warn "Time role apply did not complete — its own output above says why."
        warn "  The declaration is recorded; converge later with: dserv-ptp-setup ${trole} ${targ}"
    fi
}

step_verify() {
    info "Verifying registry..."
    local resp
    resp=$(curl -sSL -o /dev/null -w "%{http_code}" \
        "${REGISTRY_URL}/setup/status" 2>/dev/null || echo "000")

    if [[ "$resp" == "200" ]]; then
        ok "Registry reachable"
    else
        warn "Registry not reachable (HTTP ${resp}) - agent will retry"
    fi
}

# ============ Main ============

main() {
    # The full provision is apt, dpkg, systemd units and /etc drop-ins:
    # Debian/Ubuntu only. --scripts-only is portable and runs anywhere.
    # Checked FIRST so a Mac gets this sentence rather than a password
    # prompt followed by a failure three steps into a component install.
    if [[ "$(uname -s)" != "Linux" ]] && ! $SCRIPTS_ONLY; then
        fail "The full bootstrap provisions Debian/Ubuntu boxes; on $(uname -s) only --scripts-only is supported"
    fi

    check_not_registry
    check_root
    resolve_workgroup

    echo ""
    echo -e "${BOLD}╔══════════════════════════════════════════╗${NC}"
    echo -e "${BOLD}║       dserv bootstrap installer          ║${NC}"
    echo -e "${BOLD}╚══════════════════════════════════════════╝${NC}"
    echo -e "  registry:  ${REGISTRY_URL}"
    echo -e "  workgroup: ${WORKGROUP:-(none)}"
    echo -e "  profile:   ${PROFILE}"
    $DRY_RUN && echo -e "  ${YELLOW}** DRY RUN **${NC}"
    echo ""

    # Scripts-only: the registry pair + the workgroup tree, nothing else --
    # how an already-provisioned box joins a (new) workgroup's scripts
    # without touching agent, components or services.
    if $SCRIPTS_ONLY; then
        info "Log: ${LOG_FILE}"
        echo ""
        # step_prerequisites is part of the full provision and does not run
        # here, so this path has to check for itself rather than fail three
        # steps in with something cryptic. unzip is checked where it is used
        # (that one is a warn-and-skip).
        local missing=()
        for t in curl jq; do command -v "$t" &>/dev/null || missing+=("$t"); done
        if [[ ${#missing[@]} -gt 0 ]]; then
            fail "missing required tool(s): ${missing[*]} — install them and re-run"
        fi
        # Without an explicit --workgroup, resolve_workgroup (above) found
        # the rig's own -- never the registry's, which would silently fetch
        # some other workgroup's tree onto a rig that moved.
        if [[ -z "$WORKGROUP" ]]; then
            fail "This box declares no workgroup: name one with --workgroup NAME"
        fi
        step_configure_dserv
        step_sync_scripts
        echo ""
        ok "Done. A running dserv adopts the declarations and sees the tree"
        ok "at its next restart or system load."
        exit 0
    fi

    detect_platform
    check_mirror
    check_dualhead

    echo ""
    info "Log: ${LOG_FILE}"
    echo ""

    step_prerequisites
    # Management plane first. The dserv package now Depends on dserv-agent, so
    # unpacking dserv before the agent exists would fail outright -- and even
    # without that, an agent that is already up is what lets you reach a box
    # whose component install went wrong.
    step_install_agent
    step_configure_agent
    step_install_components
    step_stim_dualhead
    step_stim_launcher
    step_stim_mirror
    step_stim_headless
    step_configure_dserv
    # Soft: refreshing ESS scripts is a convenience, and it sits upstream of
    # every step that makes the box registrable. Scripts are recoverable from
    # the panel; an unregistered box is not.
    soft_step step_sync_scripts
    # Soft for the same reason as the sync: power tuning is an optimisation
    # sitting upstream of everything that makes the box registrable.
    soft_step step_power_mgmt
    # Retire before start: a unit the new profile excludes goes down before
    # anything it might race with comes up. Identity is recorded before the
    # services start so a failed start still leaves the box declared.
    step_retire_services
    step_record_identity
    step_start_services
    # After services: apt work from the component installs is done, so the
    # role's own apt (linuxptp/chrony) contends only with the deferred agent
    # migration -- both sides now wait on the dpkg lock instead of failing.
    step_time_role
    step_verify

    local ip_addr
    ip_addr=$(hostname -I 2>/dev/null | awk '{print $1}' || echo "localhost")

    echo ""
    echo -e "${BOLD}╔══════════════════════════════════════════╗${NC}"
    echo -e "${BOLD}║          Bootstrap complete!             ║${NC}"
    echo -e "${BOLD}╚══════════════════════════════════════════╝${NC}"
    echo ""
    ok "Agent UI:  http://${ip_addr}/"
    if [[ -n "$WORKGROUP" ]]; then
        ok "Mesh:      ${REGISTRY_URL}/w/${WORKGROUP}"
    else
        ok "Mesh:      none (no workgroup); re-run with --workgroup NAME to join one"
    fi
    if $SYNC_SCRIPTS; then
        ok "Scripts:   ~/systems/ess from workgroup ${WORKGROUP}"
    else
        ok "Scripts:   stock tree (blinky); join a workgroup any time:"
        ok "           curl -sSL ${REGISTRY_URL}/setup | sudo bash -s -- --scripts-only --workgroup NAME"
    fi
    # A compute host is used by the rig, not by itself: the rig names it.
    if $PROFILE_SCRIPTS && has_component dserv; then
        ok "Compute:   on the rig, set ess compute_host to $(hostname) (settings gear)"
    fi
    ok "Log:       ${LOG_FILE}"
    echo ""
}

main "$@"
`

var bootstrapTmpl *template.Template

func init() {
	bootstrapTmpl = template.Must(template.New("bootstrap").Parse(bootstrapScriptTemplate))
}

// GET /setup - serve the bootstrap install script
//
// Query parameters:
//
//	profile    - named profile (default: "incage")
//	components - explicit comma-separated component IDs (overrides profile)
//	workgroup  - the script's default workgroup (the --workgroup flag DECLARES one)
//	with       - optional add-ons to install now (stim2-render)
//	mirror     - the rig a mirror- or companion-profile box shows
//	desk, stim - a deskrig box's two monitors (output names, e.g. DP-1)
//	time_role  - declared time role ("client eth0"); --time-role overrides
//
// GET /setup/plan takes the same parameters and reports, as JSON, what the
// script they select would install, offer and turn off (the landing page's
// configurator).
//
// Examples:
//
//	curl -sSL http://server/setup | bash              # incage profile (all)
//	curl -sSL http://server/setup?profile=server | bash
//	curl -sSL http://server/setup?components=dserv,dlsh | bash
func (a *Agent) handleBootstrap(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	host := r.Host
	if host == "" {
		host = r.Header.Get("Host")
	}
	serverURL := fmt.Sprintf("%s://%s", scheme, host)

	res, err := a.resolveBootstrap(r.URL.Query())
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	components := res.Components

	// Pre-resolve each component's latest release server-side (shared cache),
	// so fresh boxes download straight from GitHub's CDN without ever calling
	// the rate-limited api.github.com.
	resolved := make([]bootstrapComponent, 0, len(components))
	for _, c := range components {
		tag, assets := a.resolveReleaseAssets(c.Repo)
		resolved = append(resolved, bootstrapComponent{Component: c, LatestTag: tag, Assets: assets})
	}

	compJSON, _ := json.Marshal(struct {
		Components []bootstrapComponent `json:"components"`
	}{Components: resolved})

	// dserv-agent itself is installed by step_install_agent; resolve it too.
	agentTag, agentAssets := a.resolveReleaseAssets(agentRepo)
	agentJSON, _ := json.Marshal(struct {
		Tag    string           `json:"tag"`
		Assets []bootstrapAsset `json:"assets"`
	}{Tag: agentTag, Assets: agentAssets})

	cfg := BootstrapConfig{
		ServerURL:        serverURL,
		DefaultWG:        res.Workgroup,
		Version:          version,
		ComponentsJSON:   shellQuote(string(compJSON)),
		AgentReleaseJSON: shellQuote(string(agentJSON)),
		ProfileName:      res.Profile,
		StimMode:         res.StimMode,
		TimeRole:         res.TimeRole,
		MirrorRig:        res.MirrorRig,
		DeskOutput:       res.DeskOutput,
		StimOutput:       res.StimOutput,
		SyncScripts:      res.Scripts,
		AllowReboot:      res.AllowReboot,
		With:             strings.Join(res.With, " "),

		ExplicitComponents: res.Explicit,
		RetireServices:     strings.Join(res.Retire, " "),
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", "inline; filename=\"dserv-setup.sh\"")

	if err := bootstrapTmpl.Execute(w, cfg); err != nil {
		http.Error(w, "Template error: "+err.Error(), 500)
	}
}

// bootstrapResolution is what a /setup query resolves to: the box the script
// will make. handleBootstrap renders it into the script and handleSetupPlan
// reports it as JSON, so the landing page's configurator shows exactly what
// the served script will do rather than a second opinion of it.
type bootstrapResolution struct {
	Workgroup   string
	Profile     string // "custom" for an explicit ?components= list
	StimMode    string
	TimeRole    string
	MirrorRig   string
	DeskOutput  string      // ?desk=: the dual-head box's desktop output
	StimOutput  string      // ?stim=: the dual-head box's stim2 output
	Scripts     bool        // the profile syncs the workgroup's scripts by default
	AllowReboot bool        // panel reboot on by default (a unit's own choice wins)
	Explicit    string      // raw ?components=, empty when provisioning by profile
	Components  []Component // the roster the box gets, add-ons riding along included
	With        []string    // optional add-ons this run installs
	Retire      []string    // units of components the profile excludes
}

// workgroupRe: ?workgroup= lands in the script inside double quotes and is
// forwarded on the sudo re-fetch's URL, so nothing that expands or needs
// escaping.
var workgroupRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// resolveBootstrap validates a /setup query and resolves it to the box it
// describes. Errors are the operator's (a 400), never the server's.
func (a *Agent) resolveBootstrap(q url.Values) (*bootstrapResolution, error) {
	workgroup := q.Get("workgroup")
	if workgroup != "" && !workgroupRe.MatchString(workgroup) {
		return nil, fmt.Errorf("invalid workgroup (letters, digits, '.', '_' and '-')")
	}
	if workgroup == "" {
		workgroup = a.cfg.SetupWorkgroup
	}

	profileName := q.Get("profile")
	if profileName == "" {
		profileName = "incage"
	}
	explicitComponents := q.Get("components")

	// ?time_role=grandmaster+eth0 pre-declares the box's time role, so a box
	// reachable ONLY by running this script -- one behind NAT at another site,
	// where the panel's browser-to-box socket can never land -- can still be
	// given a role. --time-role still overrides it: the flag is parsed after
	// this assignment, and check_root forwards the flag across the sudo
	// re-exec, so an operator's explicit choice always wins over the URL's.
	timeRole := strings.TrimSpace(q.Get("time_role"))
	if timeRole != "" && !timeRoleDeclRe.MatchString(timeRole) {
		return nil, fmt.Errorf("invalid time_role (want \"grandmaster IFACE\", \"client IFACE\", \"ntp-client SERVER\", or \"none\")")
	}

	// ?mirror=HOST: the rig a mirror box shows. It lands in the script
	// unquoted (MIRROR_RIG="..."), so only host characters pass.
	mirrorRig := strings.TrimSpace(q.Get("mirror"))
	if mirrorRig != "" && !mirrorRigRe.MatchString(mirrorRig) {
		return nil, fmt.Errorf("invalid mirror (want the rig's dserv host name or address)")
	}

	// ?desk=OUTPUT&stim=OUTPUT: the two monitors of a dual-head box, as the
	// modesetting driver names them. They land in the script unquoted.
	deskOutput := strings.TrimSpace(q.Get("desk"))
	if deskOutput != "" && !outputNameRe.MatchString(deskOutput) {
		return nil, fmt.Errorf("invalid desk (want a display output name such as DP-1 or HDMI-1)")
	}
	stimOutput := strings.TrimSpace(q.Get("stim"))
	if stimOutput != "" && !outputNameRe.MatchString(stimOutput) {
		return nil, fmt.Errorf("invalid stim (want a display output name such as DP-1 or HDMI-1)")
	}
	if deskOutput != "" && deskOutput == stimOutput {
		return nil, fmt.Errorf("desk and stim must be different outputs")
	}

	// ?with=ID[,ID]: optional add-ons to install now (stim2-render), with
	// whatever they depend on. Ids land in the script unquoted, so they are
	// checked against the roster before anything else.
	with, err := a.parseWith(q.Get("with"))
	if err != nil {
		return nil, err
	}

	// Filter components based on profile or explicit list
	components := a.filterComponents(profileName, explicitComponents)

	// Profile mode also CARRIES eligible optional add-ons (camera): they ride
	// into the box's /etc/dserv-agent/components.json so the panel can offer
	// them, but the install loop skips them unless already installed. Eligible
	// means every dependency is in the profile's set -- a display box without
	// dserv gets no camera row, matching the deb's own Depends. Explicit
	// ?components= lists stay exactly as named: naming an optional is the
	// opt-in.
	if explicitComponents == "" {
		included := make(map[string]bool, len(components))
		for _, c := range components {
			included[c.ID] = true
		}
		for _, c := range a.components {
			if !c.Optional || included[c.ID] {
				continue
			}
			eligible := true
			for _, dep := range c.Depends {
				if !included[dep] {
					eligible = false
					break
				}
			}
			if eligible {
				components = append(components, c)
			}
		}
	}

	components, with = a.applyWith(components, with, explicitComponents != "")

	// An explicit ?components= list is not a profile. Without this the banner,
	// the recorded identity, and the sudo re-fetch all claim "incage" for a
	// box that was given a hand-picked set.
	if explicitComponents != "" {
		profileName = "custom"
	}

	// Units owned by components the profile leaves out -- see RetireServices.
	var retire []string
	if explicitComponents == "" {
		included := make(map[string]bool, len(components))
		for _, c := range components {
			included[c.ID] = true
		}
		for _, c := range a.components {
			if c.Service != "" && !included[c.ID] {
				retire = append(retire, c.Service)
			}
		}
	}

	return &bootstrapResolution{
		Workgroup:   workgroup,
		Profile:     profileName,
		StimMode:    a.profileStimMode(profileName),
		TimeRole:    timeRole,
		MirrorRig:   mirrorRig,
		DeskOutput:  deskOutput,
		StimOutput:  stimOutput,
		Scripts:     explicitComponents == "" && a.profileScripts(profileName),
		AllowReboot: explicitComponents == "" && a.profileAllowReboot(profileName),
		Explicit:    explicitComponents,
		Components:  components,
		With:        with,
		Retire:      retire,
	}, nil
}

// GET /setup/status - health check for bootstrap script verification
func (a *Agent) handleBootstrapStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]interface{}{
		"ok":       true,
		"version":  version,
		"mode":     "server",
		"platform": runtime.GOOS + "/" + runtime.GOARCH,
	})
}

// GET /setup/profiles - list available profiles
func (a *Agent) handleBootstrapProfiles(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]interface{}{
		"profiles": a.getProfiles(),
	})
}

// setupPlanComponent is one roster entry as the configurator shows it.
type setupPlanComponent struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Selected    bool   `json:"selected,omitempty"` // add-ons: installed by this run
}

// setupPlan is GET /setup/plan: what /setup with the same query would do.
type setupPlan struct {
	Profile     string               `json:"profile"`
	StimMode    string               `json:"stimMode"`
	Workgroup   string               `json:"workgroup,omitempty"`
	Mirror      string               `json:"mirror,omitempty"`
	Desk        string               `json:"desk,omitempty"` // dualhead: the desktop's output
	Stim        string               `json:"stim,omitempty"` // dualhead: stim2's output
	TimeRole    string               `json:"timeRole,omitempty"`
	Scripts     bool                 `json:"scripts"`     // syncs the workgroup's scripts unless --skip-scripts
	AllowReboot bool                 `json:"allowReboot"` // panel reboot on unless the unit says off
	Install     []setupPlanComponent `json:"install"`     // installed and kept current
	Addons      []setupPlanComponent `json:"addons"`      // optional add-ons this box can have
	Retire      []string             `json:"retire"`      // units turned off if present
}

// GET /setup/plan - resolve a /setup query without rendering the script.
// No release lookups: this is about WHICH components, not which versions.
func (a *Agent) handleSetupPlan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	res, err := a.resolveBootstrap(r.URL.Query())
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	with := make(map[string]bool, len(res.With))
	for _, id := range res.With {
		with[id] = true
	}
	plan := setupPlan{
		Profile:     res.Profile,
		StimMode:    res.StimMode,
		Workgroup:   res.Workgroup,
		Mirror:      res.MirrorRig,
		Desk:        res.DeskOutput,
		Stim:        res.StimOutput,
		TimeRole:    res.TimeRole,
		Scripts:     res.Scripts,
		AllowReboot: res.AllowReboot,
		Install:     []setupPlanComponent{},
		Addons:      []setupPlanComponent{},
		Retire:      res.Retire,
	}
	if plan.Retire == nil {
		plan.Retire = []string{}
	}
	for _, c := range res.Components {
		pc := setupPlanComponent{ID: c.ID, Name: c.Name, Description: c.Description}
		if c.Optional {
			// The install loop installs an add-on only when this run opts
			// in (?with=, or named in ?components=); the rest ride in the
			// roster for the panel to offer later.
			pc.Selected = with[c.ID]
			plan.Addons = append(plan.Addons, pc)
			if !pc.Selected {
				continue
			}
		}
		plan.Install = append(plan.Install, pc)
	}
	writeJSON(w, 200, plan)
}

// registerBootstrapHandlers adds bootstrap endpoints to the mux.
// No auth required — fresh boxes need bare curl access.
func registerBootstrapHandlers(mux *http.ServeMux, agent *Agent) {
	mux.HandleFunc("/setup", agent.handleBootstrap)
	mux.HandleFunc("/setup/status", agent.handleBootstrapStatus)
	mux.HandleFunc("/setup/profiles", agent.handleBootstrapProfiles)
	mux.HandleFunc("/setup/plan", agent.handleSetupPlan)

	// Board-side sibling: curl -fsSL http://server/extio/setup | bash
	mux.HandleFunc("/extio/setup", agent.handleExtioSetup)

	// Zephyr-board first flash (Teensy 4.x, FRDM-MCXN947):
	//   curl -sSL "http://server/extio/flash?board=frdm_mcxn947" | bash
	// (extio_flash.go; /info is the same lookup as JSON, for the landing page).
	// /extio/teensy is the original URL, the same endpoint for teensy boards only.
	mux.HandleFunc("/extio/flash", agent.handleFlashSetup)
	mux.HandleFunc("/extio/flash/info", agent.handleFlashInfo)
	mux.HandleFunc("/extio/teensy", agent.handleTeensySetup)
	mux.HandleFunc("/extio/teensy/info", agent.handleTeensyInfo)

	// Time-role sibling: curl -sSL http://server/ptp/setup | sudo bash -s -- client IFACE
	// (the PTP tooling ships in the dserv .deb; this is how a box WITHOUT
	// dserv -- a stim-profile display box -- gets it. See ptp_setup.go.)
	mux.HandleFunc("/ptp/setup", agent.handlePTPSetup)

	mux.HandleFunc("/setup/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/setup")
		path = strings.TrimPrefix(path, "/")
		switch path {
		case "", "index.sh":
			agent.handleBootstrap(w, r)
		case "status":
			agent.handleBootstrapStatus(w, r)
		case "profiles":
			agent.handleBootstrapProfiles(w, r)
		case "plan":
			agent.handleSetupPlan(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}
