/*
 * cmp_track.h -- the comparator's plateau tracker (box_cmp.c), on its own so
 * the host can test it (host/cmp_track_test.c). Dependency-free.
 *
 * A PLATEAU is the light holding one level. Through +127 that meant every
 * sample within +/-32 counts of the run's level for 3 ms, which is right for
 * an OLED (flat between changes) and can never happen on a display whose
 * backlight is pulse-width dimmed: on hm0's in-cage panel (2026-12-01) the
 * dark patch read 2590..3190 in a steady cycle (~240 Hz PWM against the
 * sampler), so the dark level never settled, learning never finished, and
 * the comparator never reported an edge.
 *
 * So stillness is judged on WINDOW MEANS. Samples are gathered in windows of
 * CMP_TRK_WIN_US (8 ms -- two periods of 240 Hz PWM, more than one of
 * 160 Hz), and two consecutive windows are a plateau when their means agree
 * within
 *
 *     band = max(floor, min(range_a, range_b) / 2)
 *
 * where range is a window's max - min: the ripple, when the light is
 * holding. The SMALLER of the two ranges, because a window containing a
 * transition has a range the size of the step; using it would let a
 * half-transitioned window pass as "still" next to a settled one and report
 * a level a quarter of the way up. A flat signal has a tiny range, so the
 * floor (the caller's: TRK_BAND learning, a fraction of the step when armed)
 * applies, as before.
 *
 * Each plateau carries its ENVELOPE (the two windows' min and max) as well as
 * its mean, so the threshold can be put between the dark level's ripple
 * peaks and the light level's troughs rather than between the means
 * (cmp_track_threshold).
 */
#ifndef CMP_TRACK_H
#define CMP_TRACK_H

#include <stdint.h>

#define CMP_TRK_WIN_US 8000u                /* one window */
#define CMP_TRK_GAP_US (4u * CMP_TRK_WIN_US) /* no sample this long: start over */

typedef struct {
	int32_t  mean, min, max;
	uint64_t t0;          /* when this level began: the first window of the run */
} cmp_plateau_t;

typedef struct {
	/* the open window */
	uint8_t  w_on;
	uint64_t w_t0, w_last;
	int64_t  w_sum;
	int32_t  w_n, w_min, w_max;
	/* the last closed window */
	uint8_t  have_prev;
	uint8_t  prev_still;  /* prev closed a plateau: the run continues */
	int32_t  p_mean, p_min, p_max;
	uint64_t p_t0;
	uint64_t run_t0;      /* start of the current still run */
} cmp_track_t;

static inline void cmp_track_reset(cmp_track_t *t)
{
	t->w_on = 0;
	t->have_prev = 0;
	t->prev_still = 0;
}

static inline int32_t cmp_trk_abs(int32_t x) { return x < 0 ? -x : x; }

/* One sample. Returns 1 and fills *out when a window closes on a plateau. */
static inline int cmp_track_feed(cmp_track_t *t, int32_t x, uint64_t t_us,
				 int32_t band_floor, cmp_plateau_t *out)
{
	if (t->w_on && t_us - t->w_last > CMP_TRK_GAP_US) {
		cmp_track_reset(t);                 /* sampling stopped: stale */
	}
	if (!t->w_on) {
		t->w_on = 1;
		t->w_t0 = t_us;
		t->w_sum = 0;
		t->w_n = 0;
		t->w_min = x;
		t->w_max = x;
	}
	t->w_last = t_us;
	t->w_sum += x;
	t->w_n++;
	if (x < t->w_min) { t->w_min = x; }
	if (x > t->w_max) { t->w_max = x; }
	if (t_us - t->w_t0 < CMP_TRK_WIN_US) {
		return 0;
	}

	/* close the window */
	int32_t mean = (int32_t) (t->w_sum / t->w_n);
	int32_t mn = t->w_min, mx = t->w_max;
	uint64_t t0 = t->w_t0;
	int still = 0;

	t->w_on = 0;
	if (t->have_prev) {
		int32_t ra = t->p_max - t->p_min, rb = mx - mn;
		int32_t band = (ra < rb ? ra : rb) / 2;

		if (band < band_floor) {
			band = band_floor;
		}
		if (cmp_trk_abs(mean - t->p_mean) <= band) {
			still = 1;
			if (!t->prev_still) {
				t->run_t0 = t->p_t0;
			}
			out->mean = (int32_t) (((int64_t) mean + t->p_mean) / 2);
			/* The envelope. A window that caught the tail of the
			 * transition into this level can still pass as still
			 * (only a sliver of it is the old level, so its mean is
			 * close), but its min/max reach the old level: with them
			 * the dark ripple read 2589..4095 in the host test and
			 * the threshold went below it. Its range gives it away,
			 * so when one window's range is well beyond the other's,
			 * the cleaner one alone is the envelope. */
			int32_t rmin = ra < rb ? ra : rb, rmax = ra < rb ? rb : ra;

			if (rmax > rmin + rmin / 2 + band_floor) {
				out->min = ra < rb ? t->p_min : mn;
				out->max = ra < rb ? t->p_max : mx;
			} else {
				out->min = mn < t->p_min ? mn : t->p_min;
				out->max = mx > t->p_max ? mx : t->p_max;
			}
			out->t0 = t->run_t0;
		}
	}
	t->have_prev = 1;
	t->prev_still = (uint8_t) still;
	t->p_mean = mean;
	t->p_min = mn;
	t->p_max = mx;
	t->p_t0 = t0;
	return still;
}

/* Where to put the threshold for a dark level `lo` and a light level `hi`:
 * midway between the dark ripple's top and the light ripple's bottom, which
 * leaves the most room on both sides. When the envelopes overlap no
 * threshold clears both, so the means' midpoint is used and *margin goes
 * negative (the comparator will chatter on the ripple -- say so). *margin is
 * the room left on the tighter side, in counts. */
static inline int32_t cmp_track_threshold(const cmp_plateau_t *lo, const cmp_plateau_t *hi,
					  int32_t *margin)
{
	int32_t thr;

	if (lo->max < hi->min) {
		thr = (int32_t) (((int64_t) lo->max + hi->min) / 2);
	} else {
		thr = (int32_t) (((int64_t) lo->mean + hi->mean) / 2);
	}
	int32_t m1 = thr - lo->max, m2 = hi->min - thr;

	*margin = m1 < m2 ? m1 : m2;
	return thr;
}

#endif /* CMP_TRACK_H */
