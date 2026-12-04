package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseProcVersion(t *testing.T) {
	now := time.Date(2026, 12, 3, 15, 0, 0, 0, time.Local)
	pi := "Linux version 6.18.34+rpt-rpi-2712 (serge@raspberrypi.com) (aarch64-linux-gnu-gcc-14 (Debian 14.2.0-19) 14.2.0, GNU ld (GNU Binutils for Debian) 2.44) #1 SMP PREEMPT Debian 1:6.18.34-1+rpt1 (2026-06-09)\n"
	rel, built, age, ok := parseProcVersion(pi, now)
	if rel != "6.18.34+rpt-rpi-2712" || !ok || built != "2026-06-09" {
		t.Fatalf("pi kernel: rel=%q built=%q ok=%v", rel, built, ok)
	}
	when, _ := time.ParseInLocation("2006-01-02", "2026-06-09", now.Location())
	wantAge := int(now.Sub(when) / (24 * time.Hour))
	if age != wantAge {
		t.Fatalf("age %d, want %d", age, wantAge)
	}

	ubuntu := "Linux version 6.8.0-40-generic (buildd@host) (gcc (Ubuntu 13.2.0-23ubuntu4) 13.2.0) #40-Ubuntu SMP PREEMPT_DYNAMIC Thu Jul 18 10:42:00 UTC 2024\n"
	rel, built, _, ok = parseProcVersion(ubuntu, now)
	if rel != "6.8.0-40-generic" || ok || built != "" {
		t.Fatalf("ubuntu kernel should have no build day: rel=%q built=%q ok=%v", rel, built, ok)
	}

	hand := "Linux version 6.13.0-rc2-v8-16k-ninja+ (ninjaben@thinkpad) #1 SMP PREEMPT_RT Tue Dec 10 10:10:34 EST 2024\n"
	rel, _, _, ok = parseProcVersion(hand, now)
	if rel != "6.13.0-rc2-v8-16k-ninja+" || ok {
		t.Fatalf("hand-built kernel: rel=%q ok=%v", rel, ok)
	}
}

func TestParseAptUpgraded(t *testing.T) {
	n, ok := parseAptUpgraded("Reading package lists...\n0 upgraded, 0 newly installed, 0 to remove and 0 not upgraded.\n")
	if !ok || n != 0 {
		t.Fatalf("none: n=%d ok=%v", n, ok)
	}
	n, ok = parseAptUpgraded("42 upgraded, 1 newly installed, 0 to remove and 0 not upgraded.\n")
	if !ok || n != 42 {
		t.Fatalf("some: n=%d ok=%v", n, ok)
	}
	// The last summary wins.
	n, ok = parseAptUpgraded("0 upgraded, 0 newly installed, 0 to remove and 0 not upgraded.\n5 upgraded, 0 newly installed, 0 to remove and 0 not upgraded.\n")
	if !ok || n != 5 {
		t.Fatalf("last: n=%d ok=%v", n, ok)
	}
	if _, ok = parseAptUpgraded("E: Could not get lock\n"); ok {
		t.Fatal("expected no summary")
	}
}

func TestNewerKernelInstalled(t *testing.T) {
	less := func(a, b string) bool {
		// Enough for these release strings: compare the leading dotted number.
		return a < b
	}
	installed := []string{
		"linux-image-6.18.34+rpt-rpi-2712",
		"linux-image-6.18.39+rpt-rpi-2712",
		"linux-image-6.18.65+rpt-rpi-2712",
		"linux-image-6.18.65+rpt-rpi-v8",
		"linux-image-rpi-2712",
		"linux-image-rpi-v8",
	}
	if got := newestKernel("6.18.65+rpt-rpi-2712", installed, less); got != "" {
		t.Fatalf("running kernel is the newest 2712 image, got %q", got)
	}
	withNewer := append(installed, "linux-image-6.18.70+rpt-rpi-2712")
	if got := newestKernel("6.18.65+rpt-rpi-2712", withNewer, less); got != "6.18.70+rpt-rpi-2712" {
		t.Fatalf("a newer 2712 image should be reported, got %q", got)
	}
	// The other model does not count.
	other := append(installed, "linux-image-6.18.70+rpt-rpi-v8")
	if got := newestKernel("6.18.65+rpt-rpi-2712", other, less); got != "" {
		t.Fatalf("a v8 image must not ask a 2712 board to reboot, got %q", got)
	}
	// Debian amd64: no flavor filter.
	deb := []string{"linux-image-6.1.0-28-amd64", "linux-image-6.1.0-29-amd64", "linux-image-amd64"}
	if got := newestKernel("6.1.0-28-amd64", deb, less); got != "6.1.0-29-amd64" {
		t.Fatalf("amd64: got %q", got)
	}
	// A kernel no package owns (officepi's own build, booted by kernel= in
	// config.txt): packaged images are never booted, so no reboot helps.
	officepi := []string{"linux-image-6.18.29+rpt-rpi-2712", "linux-image-6.18.65+rpt-rpi-2712",
		"linux-image-6.18.65+rpt-rpi-v8", "linux-image-rpi-2712", "linux-image-rpi-v8"}
	if got := newestKernel("6.18.33-v8-16k-SheinbergLab+", officepi, less); got != "" {
		t.Fatalf("custom kernel: got %q, want no reboot", got)
	}
}

// Only installed packages count: a removed kernel with its config files
// left ("rc") is not one the box can boot.
func TestInstalledPackages(t *testing.T) {
	out := "ii  linux-image-6.1.0-28-amd64\nrc  linux-image-6.1.0-30-amd64\nii  linux-image-amd64\nun  linux-image-foo\n"
	got := installedPackages(out)
	if len(got) != 2 || got[0] != "linux-image-6.1.0-28-amd64" || got[1] != "linux-image-amd64" {
		t.Fatalf("installedPackages = %v", got)
	}
}

const aptSimSample = `NOTE: This is only a simulation!
      apt-get needs root privileges for real execution.
Reading package lists...
Building dependency tree...
Calculating upgrade...
The following NEW packages will be installed:
  linux-image-6.12.25+rpt-rpi-2712
The following packages have been kept back:
  libcamera0.4 rpicam-apps
  python3-picamera2
The following packages will be upgraded:
  libc6 libdrm2 zstd
3 upgraded, 1 newly installed, 0 to remove and 3 not upgraded.
Inst libc6 [2.36-9+deb12u7] (2.36-9+deb12u8 Debian-Security:12/stable-security [arm64]) []
Inst linux-image-6.12.25+rpt-rpi-2712 (1:6.12.25-1+rpt1 Raspberry Pi Foundation:stable [arm64])
Inst zstd [1.5.4+dfsg2-5] (1.5.4+dfsg2-5+b1 Debian:12.9/stable [arm64])
Inst libdrm2:armhf [2.4.114-1] (2.4.114-1+rpi1 Raspberry Pi Foundation:stable [armhf])
Conf libc6 (2.36-9+deb12u8 Debian-Security:12/stable-security [arm64])
Conf zstd (1.5.4+dfsg2-5+b1 Debian:12.9/stable [arm64])
`

func TestParseAptSim(t *testing.T) {
	pkgs, remove, held := parseAptSim(aptSimSample)
	if len(remove) != 0 {
		t.Errorf("remove = %v", remove)
	}
	if strings.Join(held, " ") != "libcamera0.4 rpicam-apps python3-picamera2" {
		t.Errorf("held = %v", held)
	}
	var got []string
	for _, p := range pkgs {
		got = append(got, p.Name+"|"+p.From+"|"+p.To+"|"+p.Note)
	}
	want := []string{
		// noted first, by name; then the rest
		"libc6|2.36-9+deb12u7|2.36-9+deb12u8|system",
		"libdrm2:armhf|2.4.114-1|2.4.114-1+rpi1|graphics",
		"linux-image-6.12.25+rpt-rpi-2712||1:6.12.25-1+rpt1|kernel",
		"zstd|1.5.4+dfsg2-5|1.5.4+dfsg2-5+b1|",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("packages:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	_, remove, _ = parseAptSim("Remv dserv [0.9.1]\nInst foo [1] (2 x [arm64])\n0 upgraded, 0 newly installed, 1 to remove and 0 not upgraded.\n")
	if len(remove) != 1 || remove[0] != "dserv" {
		t.Errorf("remove = %v", remove)
	}
}

func TestOSPackageNote(t *testing.T) {
	for name, want := range map[string]string{
		"linux-image-6.1.0-29-amd64": "kernel",
		"linux-headers-6.1.0-29":     "",
		"raspi-firmware":             "firmware",
		"rpi-eeprom":                 "firmware",
		"libgl1-mesa-dri":            "graphics",
		"mesa-vulkan-drivers":        "graphics",
		"chrony":                     "timing",
		"linuxptp":                   "timing",
		"systemd-timesyncd":          "system",
		"libc6":                      "system",
		"libc6-dev":                  "",
		"tcl9.0":                     "tcl",
		"libtcl8.6":                  "tcl",
		"curl":                       "",
	} {
		if got := osPackageNote(name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
}

func TestAptWarnings(t *testing.T) {
	out := "Hit:1 http://deb.debian.org bookworm InRelease\nErr:2 http://archive.raspberrypi.com bookworm InRelease\n  Temporary failure resolving 'archive.raspberrypi.com'\nW: Failed to fetch http://archive.raspberrypi.com/debian/dists/bookworm/InRelease\nW: Some index files failed to download.\n"
	w := aptWarnings(out)
	if len(w) != 2 || !strings.HasPrefix(w[0], "W: Failed to fetch") {
		t.Errorf("warnings = %v", w)
	}
	if !offline(out) || offline("Hit:1 http://deb.debian.org bookworm InRelease\n") {
		t.Error("offline detection")
	}
}

func TestRebootRequiredReason(t *testing.T) {
	dir := t.TempDir()
	if got := rebootRequiredReason(dir); got != "" {
		t.Fatalf("no file: %q", got)
	}
	os.WriteFile(filepath.Join(dir, "reboot-required"), []byte("*** System restart required ***\n"), 0o644)
	if got := rebootRequiredReason(dir); got != "a package asked for a reboot" {
		t.Fatalf("no pkgs: %q", got)
	}
	os.WriteFile(filepath.Join(dir, "reboot-required.pkgs"), []byte("linux-base\nlibc6\nlinux-base\n"), 0o644)
	if got := rebootRequiredReason(dir); got != "requested by linux-base, libc6" {
		t.Fatalf("pkgs: %q", got)
	}
}

func TestOSCheckRoundTrip(t *testing.T) {
	old := osCheckPath
	osCheckPath = filepath.Join(t.TempDir(), "sub", "os-check.json")
	defer func() { osCheckPath = old }()
	if readOSCheck() != nil {
		t.Fatal("no file should read as nil")
	}
	pkgs, _, held := parseAptSim(aptSimSample)
	in := &OSCheck{Checked: time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC), Packages: pkgs, Held: held}
	if err := writeOSCheck(in); err != nil {
		t.Fatal(err)
	}
	out := readOSCheck()
	if out == nil || !out.Checked.Equal(in.Checked) || len(out.Packages) != 4 || len(out.Held) != 3 {
		t.Fatalf("round trip = %+v", out)
	}
}

// The upgrade is `apt-get upgrade --with-new-pkgs` in its own unit, never
// full-upgrade (which may remove our dpkg -i packages), and never restarts
// services through needrestart.
func TestOSUpgradeArgv(t *testing.T) {
	argv := strings.Join(osUpgradeArgv("/usr/bin/apt-get", "/usr/bin/stdbuf"), " ")
	for _, want := range []string{
		"systemd-run --unit " + osUpgradeUnit,
		"--setenv=DEBIAN_FRONTEND=noninteractive",
		"--setenv=NEEDRESTART_MODE=l",
		"/usr/bin/stdbuf -oL -eL /usr/bin/apt-get upgrade --with-new-pkgs -y",
		"Dpkg::Options::=--force-confold",
	} {
		if !strings.Contains(argv, want) {
			t.Errorf("argv lacks %q:\n%s", want, argv)
		}
	}
	for _, bad := range []string{"full-upgrade", "dist-upgrade", "--collect", "reboot"} {
		if strings.Contains(argv, bad) {
			t.Errorf("argv has %q:\n%s", bad, argv)
		}
	}
	if strings.Contains(strings.Join(osUpgradeArgv("/usr/bin/apt-get", ""), " "), "stdbuf") {
		t.Error("stdbuf used when absent")
	}
}

// refreshOSCheck: re-simulate only when apt's lists or the installed
// packages moved, date the check by the lists, and never loop on a cache
// it cannot write.
func TestRefreshOSCheck(t *testing.T) {
	dir := t.TempDir()
	saved := []*string{&osCheckPath, &aptListsDir, &dpkgStatusPath}
	old := []string{osCheckPath, aptListsDir, dpkgStatusPath}
	oldSim := simulate
	defer func() {
		for i, p := range saved {
			*p = old[i]
		}
		simulate = oldSim
	}()
	osCheckPath = filepath.Join(dir, "state", "os-check.json")
	aptListsDir = filepath.Join(dir, "lists")
	dpkgStatusPath = filepath.Join(dir, "status")
	os.Mkdir(aptListsDir, 0o755)
	os.WriteFile(dpkgStatusPath, nil, 0o644)

	t0 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	os.Chtimes(aptListsDir, t0, t0)
	os.Chtimes(dpkgStatusPath, t0, t0)

	runs := 0
	pending := 4
	simulate = func() (*OSCheck, error) {
		runs++
		pkgs, _, _ := parseAptSim(aptSimSample)
		return &OSCheck{Checked: time.Now(), Packages: pkgs[:pending]}, nil
	}
	a := &Agent{}

	// Never checked: a first check from the lists on disk, dated by them.
	if !a.refreshOSCheck() || runs != 1 {
		t.Fatalf("first refresh: runs=%d", runs)
	}
	c := readOSCheck()
	if c == nil || !c.Checked.Equal(t0) || !c.Basis.Equal(t0) || len(c.Packages) != 4 {
		t.Fatalf("first check = %+v", c)
	}

	// Nothing moved: no simulation.
	if a.refreshOSCheck() || runs != 1 {
		t.Fatalf("unchanged: runs=%d", runs)
	}

	// Packages installed by hand (dpkg status moves, lists do not): the
	// check is redone but keeps its date and warnings.
	c.Warnings = []string{"W: mirror down"}
	writeOSCheck(c)
	t1 := t0.Add(time.Hour)
	os.Chtimes(dpkgStatusPath, t1, t1)
	pending = 2
	if !a.refreshOSCheck() || runs != 2 {
		t.Fatalf("dpkg moved: runs=%d", runs)
	}
	c = readOSCheck()
	if !c.Checked.Equal(t0) || !c.Basis.Equal(t1) || len(c.Packages) != 2 || len(c.Warnings) != 1 {
		t.Fatalf("after dpkg change = %+v", c)
	}

	// Someone ran apt-get update: newer lists date the check, and the old
	// warnings no longer describe them.
	t2 := t0.Add(2 * time.Hour)
	os.Chtimes(aptListsDir, t2, t2)
	if !a.refreshOSCheck() || runs != 3 {
		t.Fatalf("lists moved: runs=%d", runs)
	}
	c = readOSCheck()
	if !c.Checked.Equal(t2) || len(c.Warnings) != 0 {
		t.Fatalf("after lists change = %+v", c)
	}

	// A check made by hand later than the lists keeps its own date.
	manual := t2.Add(time.Hour)
	c.Checked = manual
	writeOSCheck(c)
	t3 := t2.Add(2 * time.Hour)
	os.Chtimes(dpkgStatusPath, t3, t3)
	a.refreshOSCheck()
	if c = readOSCheck(); !c.Checked.Equal(manual) {
		t.Fatalf("manual date lost: %v", c.Checked)
	}

	// A cache that cannot be written: one try per change, not every pass.
	osCheckPath = filepath.Join(dpkgStatusPath, "cannot", "os-check.json") // under a file
	t4 := t3.Add(time.Hour)
	os.Chtimes(dpkgStatusPath, t4, t4)
	before := runs
	a.refreshOSCheck()
	a.refreshOSCheck()
	a.refreshOSCheck()
	if runs != before+1 {
		t.Fatalf("unwritable cache: %d simulations, want 1", runs-before)
	}

	// A busy agent (a check running) does not simulate alongside it.
	osCheckPath = filepath.Join(dir, "state", "os-check.json")
	t5 := t4.Add(time.Hour)
	os.Chtimes(dpkgStatusPath, t5, t5)
	a.osBusy = true
	if a.refreshOSCheck() {
		t.Fatal("refreshed while a check was running")
	}
}
