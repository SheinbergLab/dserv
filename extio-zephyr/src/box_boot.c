/*
 * box_boot.c -- see box_boot.h.
 */
#include "box_boot.h"
#include <box_version.h>   /* BOX_VERSION: generated per build, see CMakeLists */

#include <zephyr/kernel.h>
#include <zephyr/drivers/hwinfo.h>
#include <errno.h>
#include <stdio.h>
#include <string.h>

#if defined(CONFIG_MCUBOOT_IMG_MANAGER)
#include <zephyr/dfu/mcuboot.h>
#include <zephyr/storage/flash_map.h>
#endif

#if defined(BOX_HAVE_PERSIST)
#include "box_flash.h"
#endif

/* ---- the persisted breadcrumb ----
 *
 * Deliberately NOT part of the box_persist config blob. That blob is written by
 * `cmd/save`, i.e. by the operator, and carries whatever the live config happens
 * to be -- so arming an update would silently persist unsaved config edits, and
 * an operator's `save` could roll back OTA bookkeeping. Different lifetime,
 * different writer, different record. */
#define BOOT_REC_MAGIC   0x42544f31u   /* "BTO1" */
#define BOOT_REC_VER     1u

struct boot_rec {
	uint32_t magic;
	uint8_t  ver;
	uint8_t  armed;        /* an update was armed and has not resolved   */
	uint8_t  trial_seen;   /* ...and we have since booted it unconfirmed */
	uint8_t  pad;
	uint16_t reverts;
	uint16_t rejects;
	uint16_t updates;
	uint16_t pad2;
	char     arm_ver[16];  /* version we armed, for "what was it becoming?" */
};

static struct boot_rec rec;
static int  rec_valid;                 /* a store exists and was readable */

static const char *reason = "unknown";
static uint32_t    raw_cause;

/* ---- the fault record (i.MX RT10xx: Teensy 4.x) ----
 *
 * Zephyr's own fatal handler prints the faulting PC to the board console, which
 * on a Teensy is LPUART6 on pins 0/1 -- not USB -- and then HALTS. So a box that
 * faults in the field goes dark with the only evidence on a header nobody has a
 * wire on: no publishes, no ping, a silent USB console. Seen 2026-11-30, a
 * Teensy 4.1 dying ~30 s into running its Ethernet uplink.
 *
 * Instead: write reason/PC/LR/thread/uptime into a record at the top of DTCM
 * and reboot. The next boot latches the record, clears it, reports boot=fault
 * and publishes the details as state/fault. PC/LR resolve with addr2line on
 * zephyr.elf.
 *
 * WHY DTCM. Neither the app nor MCUboot places anything there (both run from
 * OCRAM, zephyr,sram; the map's .dtcm_* sections are empty), the boot ROM
 * works in OCRAM, and TCM is not cleared by a system reset -- so the record
 * survives the reboot and the bootloader between. The SNVS_LP general purpose
 * registers were tried first (+118..+120) and read back as unwritable from
 * Zephyr even with CCGR5 CG14/15 on; not worth more OTA rounds to find out why.
 *
 * Retention is CHECKED, not assumed: each boot leaves a canary in the record
 * and the next one reports whether it was still there, so "none" can only mean
 * "no fault" once a reset has been seen to keep the record. */
#if defined(CONFIG_SOC_SERIES_IMXRT10XX) && DT_HAS_CHOSEN(zephyr_dtcm)
#include <zephyr/devicetree.h>
#include <zephyr/fatal.h>
#include <zephyr/sys/reboot.h>

#define FAULT_MAGIC  0xFA170000u       /* | reason (8 bits) */
#define FAULT_CANARY 0xC0FFEE17u
#define FAULT_REC    ((volatile uint32_t *) (DT_REG_ADDR(DT_CHOSEN(zephyr_dtcm)) + \
			DT_REG_SIZE(DT_CHOSEN(zephyr_dtcm)) - 32))
/*   [0] magic | reason   -- written last, marks it complete
 *   [1] PC  [2] LR  [3..4] thread name (8 chars)  [5] canary  [6] uptime s
 * The reason is a k_fatal_error_reason, which on ARM runs past 16
 * (K_ERR_ARCH_START): +121 kept 4 bits and printed a bus fault (25) as 9. */

void k_sys_fatal_error_handler(unsigned int why, const struct arch_esf *esf)
{
	volatile uint32_t *r = FAULT_REC;
	const char *tn = k_thread_name_get(k_current_get());
	char name[8] = {0};
	uint32_t w0, w1;
	uint32_t up_s = (uint32_t) (k_uptime_get() / 1000);

	if (tn) {
		strncpy(name, tn, sizeof name);
	}
	memcpy(&w0, name, 4);
	memcpy(&w1, name + 4, 4);
	r[1] = esf ? esf->basic.pc : 0;
	r[2] = esf ? esf->basic.lr : 0;
	r[3] = w0;
	r[4] = w1;
	r[6] = up_s;
	r[0] = FAULT_MAGIC | (why & 0xffu);
	__DSB();
	sys_reboot(SYS_REBOOT_COLD);
	CODE_UNREACHABLE;
}
#define HAVE_FAULT_REC 1
#endif

static char fault_str[96] = "none";

static void fault_load(void)
{
#if defined(HAVE_FAULT_REC)
	volatile uint32_t *r = FAULT_REC;
	uint32_t m = r[0];
	int kept = (r[5] == FAULT_CANARY);

	r[5] = FAULT_CANARY;              /* for the NEXT boot to find */
	if ((m & 0xffff0000u) != FAULT_MAGIC) {
		/* Power-on leaves TCM random, so no canary after a cold start is
		 * expected; after a reset it means the record cannot survive one. */
		strcpy(fault_str, kept ? "none" : "none (record not retained by last reset)");
		return;
	}
	char name[9] = {0};
	uint32_t w0 = r[3], w1 = r[4];

	memcpy(name, &w0, 4);
	memcpy(name + 4, &w1, 4);
	snprintf(fault_str, sizeof fault_str,
		 "reason %u pc 0x%08x lr 0x%08x thread %s up_s %u",
		 (unsigned) (m & 0xffu), (unsigned) r[1], (unsigned) r[2],
		 name[0] ? name : "?", (unsigned) r[6]);
	r[0] = 0;                          /* latch and clear, like the cause */
	reason = "fault";
#endif
}

const char *box_boot_fault(void) { return fault_str; }
static char        img_ver[16];
static int         on_trial;

static void rec_load(void)
{
#if defined(BOX_HAVE_PERSIST)
	uint8_t buf[sizeof rec];
	int n = box_flash_load_boot(buf, sizeof buf);

	if (n == (int) sizeof rec) {
		memcpy(&rec, buf, sizeof rec);
		if (rec.magic == BOOT_REC_MAGIC && rec.ver == BOOT_REC_VER) {
			rec_valid = 1;
			return;
		}
	}
	/* Absent or from an older layout: start clean rather than guess. Losing
	 * the lifetime counters once is a fair price for never misreporting a
	 * revert, which is the whole point of the record. */
	memset(&rec, 0, sizeof rec);
	rec.magic = BOOT_REC_MAGIC;
	rec.ver   = BOOT_REC_VER;
	rec_valid = 1;
#endif
}

static int rec_store(void)
{
#if defined(BOX_HAVE_PERSIST)
	if (!rec_valid) {
		return -ENODEV;
	}
	return box_flash_save_boot((const uint8_t *) &rec, sizeof rec);
#else
	return -ENOTSUP;
#endif
}

/* ---- reset cause ---- */

static const char *cause_str(uint32_t c)
{
	/* Order matters: the register ACCUMULATES within a power session, so a
	 * watchdog reset followed by a commanded reboot can present both bits.
	 * Report the most alarming one -- a wedge you have to hear about outranks
	 * a reboot you asked for. (Clearing, below, keeps this rare.) */
	if (c & RESET_WATCHDOG)   return "watchdog";
	/* LOCKUP *AND* SOFTWARE TOGETHER IS A COMMANDED REBOOT, not a wedge.
	 *
	 * The i.MX RT10xx has no dedicated lockup bit: MIMXRT1062_features.h sets
	 * FSL_FEATURE_SRC_HAS_SRSR_LOCKUP to 0 and _LOCKUP_SYSRESETREQ to 1, i.e.
	 * SRC_SRSR carries ONE bit meaning "CPU lockup OR software SYSRESETREQ" and
	 * the silicon cannot tell them apart. Zephyr's hwinfo_mcux_src.c therefore
	 * raises BOTH flags for that single bit, so every `reboot` on a Teensy
	 * reported 0x102 and printed "lockup" -- the alarming half of an ambiguous
	 * pair, on the boot the operator had just asked for. Seen 2026-08-21 during
	 * the MCUboot migration, where it read as a bootloader fault.
	 *
	 * Both bits set therefore means the combined-bit SoC, and a commanded reset
	 * is overwhelmingly the cause; a genuine lockup there is indistinguishable
	 * and would be caught by the fault handler and the watchdog anyway. On a
	 * part with separate bits a real lockup sets ONLY RESET_CPU_LOCKUP and
	 * still reports "lockup" -- which is why this tests for the PAIR rather
	 * than reordering the checks. Safe because the register is cleared every
	 * boot (below), so the pair cannot be an accumulation of two real events. */
	if ((c & RESET_CPU_LOCKUP) && (c & RESET_SOFTWARE)) return "software";
	if (c & RESET_CPU_LOCKUP) return "lockup";
	if (c & RESET_SECURITY)   return "security";
	if (c & RESET_BROWNOUT)   return "brownout";
	if (c & RESET_DEBUG)      return "debug";
	if (c & RESET_SOFTWARE)   return "software";
	if (c & RESET_PIN)        return "pin";
	if (c & RESET_POR)        return "power";
	/* The RW612 has no power-on bit at all (fsl_power.h power_reset_cause_t
	 * stops at ResetB) and reports RESET_HARDWARE for the external reset line,
	 * which a cold start also drives -- so "hardware" here is not a fault, it
	 * is the ordinary cold boot on that SoC. */
	if (c & RESET_HARDWARE)   return "hardware";
	return c ? "other" : "power";
}

/* ---- MCUboot image headers ---- */

int box_boot_image_ver(int slot, char *buf, uint32_t len)
{
#if defined(CONFIG_MCUBOOT_IMG_MANAGER)
	struct mcuboot_img_header h;
	uint8_t area = (slot == 0) ? FIXED_PARTITION_ID(slot0_partition)
				   : FIXED_PARTITION_ID(slot1_partition);
	/* boot_read_bank_header() applies boot_get_image_start_offset() itself, so
	 * it looks in the second sector for slot1 under swap-using-offset -- the
	 * same rule box_ota_flash_image_base() encodes for writing. Two independent
	 * statements of the same offset, which is why a header read is a real check
	 * on where we put the image and not a tautology. */
	int rc = boot_read_bank_header(area, &h, sizeof h);

	if (rc != 0) {
		return rc;
	}
	if (h.mcuboot_version != 1U) {
		return -ENOTSUP;
	}
	snprintf(buf, len, "%u.%u.%u+%u",
		 h.h.v1.sem_ver.major, h.h.v1.sem_ver.minor,
		 h.h.v1.sem_ver.revision, (unsigned) h.h.v1.sem_ver.build_num);
	return 0;
#else
	ARG_UNUSED(slot);
	ARG_UNUSED(buf);
	ARG_UNUSED(len);
	return -ENOTSUP;
#endif
}

/* ---- init ---- */

void box_boot_init(void)
{
	if (hwinfo_get_reset_cause(&raw_cause) != 0) {
		raw_cause = 0;
		reason = "unknown";
	} else {
		reason = cause_str(raw_cause);
	}

	/* CLEAR IT. The cause register is sticky: nothing in the SoC resets it
	 * between boots, so an uncleared register reports the union of every reset
	 * since power-on. One watchdog trip would make the box answer "watchdog"
	 * to every boot for the rest of its power cycle -- a field reporting
	 * memory instead of reality, which is the failure shape this tree keeps
	 * meeting (net.ip, sync/source, persist=FAILED). Read once, latch, clear;
	 * every later caller gets the latch. */
	(void) hwinfo_clear_reset_cause();
	fault_load();          /* a recorded fault outranks the reset bits */

	rec_load();

#if defined(CONFIG_MCUBOOT_IMG_MANAGER)
	if (box_boot_image_ver(0, img_ver, sizeof img_ver) != 0) {
		/* We are demonstrably running, so this cannot mean "no image" -- it
		 * means the header is not where the tooling thinks. Say so rather
		 * than inventing a version. */
		strcpy(img_ver, "unreadable");
	}
	on_trial = boot_is_img_confirmed() ? 0 : 1;

	if (rec.armed) {
		if (on_trial) {
			/* The armed image is running and unconfirmed: this is the trial.
			 * Record that we SAW it, so the next boot can tell a rollback
			 * apart from an image MCUboot never took. Persisted now, because
			 * the interesting failure from here is a power cut. */
			if (!rec.trial_seen) {
				rec.trial_seen = 1;
				(void) rec_store();
			}
			reason = "trial";
		} else if (rec.trial_seen) {
			/* Armed, ran, and we are back on a confirmed image: the trial was
			 * not kept. Whether that was a wedge, a power cut, or simply
			 * nobody sending cmd/ota/confirm, the outcome is the same and the
			 * fleet needs to see it. */
			rec.armed = 0;
			rec.trial_seen = 0;
			rec.reverts++;
			(void) rec_store();
			reason = "revert";
		} else {
			/* Armed, never ran. MCUboot declined the image: bad signature,
			 * wrong header, or an image written where the bootloader does not
			 * look (step 4's offset bug). Distinct from a revert and much
			 * cheaper to diagnose when it is named. */
			rec.armed = 0;
			rec.rejects++;
			(void) rec_store();
			reason = "rejected";
		}
	}
#endif
}

const char *box_boot_reason(void)       { return reason; }
uint32_t    box_boot_reset_cause(void)  { return raw_cause; }
int         box_boot_on_trial(void)     { return on_trial; }

const char *box_boot_img_ver(void)
{
#if defined(CONFIG_MCUBOOT_IMG_MANAGER)
	return img_ver;
#else
	/* NO MCUBOOT HEADER TO READ, so report what the BUILD baked in.
	 *
	 * Returning NULL here is what left the UF2 boards (the nRF52840 dongles,
	 * the XIAO) publishing no version at all: nothing on the box and nothing on
	 * the shelf entry to compare, so "is this dongle up to date?" had no answer
	 * and extio_fw_check could only say "cannot compare".
	 *
	 * BOX_VERSION is `git describe` regenerated on every build
	 * (cmake/gen_box_version.cmake) -- deliberately the SAME command publish.sh
	 * uses for the shelf's version, so the two are comparable strings from one
	 * source rather than two conventions that merely look alike.
	 *
	 * The FORMAT therefore differs by board, and that is intended: an MCUboot
	 * box reports the semver from the header it actually booted, a UF2 box
	 * reports its build. Each is compared against the matching shelf field
	 * (imgVersion for one, version for the other), so like meets like. What
	 * both have in common is the only property that matters -- it is what the
	 * RUNNING IMAGE says about itself, and it travels with the image across an
	 * update rather than being asserted by whoever last flashed it. */
	return BOX_VERSION;
#endif
}

int box_boot_reverts(void) { return rec_valid ? (int) rec.reverts : -1; }
int box_boot_rejects(void) { return rec_valid ? (int) rec.rejects : -1; }
int box_boot_updates(void) { return rec_valid ? (int) rec.updates : -1; }

const char *box_boot_last_arm_ver(void)
{
	return (rec_valid && rec.arm_ver[0]) ? rec.arm_ver : "none";
}

int box_boot_note_arm(const char *staged_ver)
{
	if (!rec_valid) {
		return -ENODEV;
	}
	rec.armed      = 1;
	rec.trial_seen = 0;
	if (staged_ver) {
		strncpy(rec.arm_ver, staged_ver, sizeof rec.arm_ver - 1);
		rec.arm_ver[sizeof rec.arm_ver - 1] = '\0';
	}
	return rec_store();
}

int box_boot_note_confirm(void)
{
	if (!rec_valid) {
		return -ENODEV;
	}
	/* Only counts as an update if there was something to keep. A confirm on an
	 * already-confirmed image is a no-op here, not a phantom update. */
	if (rec.armed) {
		rec.updates++;
	}
	rec.armed      = 0;
	rec.trial_seen = 0;
	on_trial       = 0;
	return rec_store();
}

/* ---- entering the UF2 bootloader (see the header for why this exists) ---- */

#if defined(BOX_HAVE_UF2_BOOTLOADER)
#include <hal/nrf_power.h>
#include <zephyr/sys/reboot.h>

int box_boot_enter_uf2(void)
{
	/* 0x57 = DFU_MAGIC_UF2_RESET in Adafruit's nRF52 bootloader. GPREGRET
	 * survives a soft reset BY DESIGN -- that is what the register is for --
	 * so the bootloader reads it on the way up and stops in UF2 mode instead
	 * of chaining to us.
	 *
	 * Its siblings 0xA8 (OTA) and 0xB0 (serial-only) are deliberately NOT
	 * offered: nothing here uses those paths, and a verb that half-works is
	 * worse than one that is honestly absent.
	 *
	 * If a board ever gets flashed at 0x0 with no bootloader beneath it, the
	 * magic is simply ignored and this degrades to an ordinary cold reset --
	 * which is the right failure. */
	nrf_power_gpregret_set(NRF_POWER, 0, 0x57);
	sys_reboot(SYS_REBOOT_COLD);
	return 1;                      /* not reached */
}
#else
int box_boot_enter_uf2(void)
{
	return 0;                      /* no UF2 bootloader on this board */
}
#endif
