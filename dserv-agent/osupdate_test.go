package main

import (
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
	if newerKernelInstalled("6.18.65+rpt-rpi-2712", installed, less) {
		t.Fatal("running kernel is the newest 2712 image")
	}
	withNewer := append(installed, "linux-image-6.18.70+rpt-rpi-2712")
	if !newerKernelInstalled("6.18.65+rpt-rpi-2712", withNewer, less) {
		t.Fatal("a newer 2712 image should request a reboot")
	}
	// The other model does not count.
	other := append(installed, "linux-image-6.18.70+rpt-rpi-v8")
	if newerKernelInstalled("6.18.65+rpt-rpi-2712", other, less) {
		t.Fatal("a v8 image must not reboot a 2712 board")
	}
}
