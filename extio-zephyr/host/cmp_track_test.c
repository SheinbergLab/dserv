/*
 * cmp_track_test.c -- the comparator's plateau tracker (cmp_track.h) on the
 * host, against the light signals it has to learn from.
 *
 * The case that made it: hm0's in-cage panel (2026-12-01), whose dark patch
 * reads ~2890 with a ~600-count PWM ripple and whose light patch sits at
 * ~4049. The old tracker (every sample within 32 counts for 3 ms) found no
 * dark plateau there at all, so the box learned forever.
 *
 *   cc -O2 -Wall -I../src/core -o cmp_track_test cmp_track_test.c -lm && ./cmp_track_test
 */
#include "cmp_track.h"
#include <math.h>
#include <stdio.h>
#include <stdlib.h>

static int fails;
#define CHECK(c, msg) do { if (!(c)) { printf("  FAIL %s\n", msg); fails++; } \
                           else       printf("  ok   %s\n", msg); } while (0)

#define RATE_HZ 5000                    /* the box's ain rate on the rigs */
#define HOLD_US 200000                  /* each patch state held this long */

typedef struct {
	double dark, light;                 /* level means, counts */
	double ripple_pp;                   /* peak-to-peak ripple on BOTH levels */
	double ripple_hz;
	double ramp_us;                     /* transition time (0 = a step) */
	double noise;                       /* +/- uniform noise */
} light_sig_t;

static double level_at(const light_sig_t *s, double t_us)
{
	double ph = fmod(t_us, 2.0 * HOLD_US);          /* dark first, then light */
	double frac;

	if (ph < HOLD_US) {
		/* dark, entered from light at ph = 0 */
		frac = s->ramp_us > 0 && ph < s->ramp_us ? 1.0 - ph / s->ramp_us : 0.0;
	} else {
		ph -= HOLD_US;
		frac = s->ramp_us > 0 && ph < s->ramp_us ? ph / s->ramp_us : 1.0;
	}
	if (t_us < HOLD_US && s->ramp_us > 0) {
		frac = t_us < s->ramp_us ? 0.0 : frac;      /* no ramp before the first state */
	}
	double v = s->dark + frac * (s->light - s->dark);

	v += 0.5 * s->ripple_pp * sin(2.0 * M_PI * s->ripple_hz * t_us / 1e6);
	v += s->noise ? ((rand() % 2001) / 1000.0 - 1.0) * s->noise : 0;
	if (v > 4095) { v = 4095; }
	if (v < 0) { v = 0; }
	return v;
}

typedef struct {
	int n, n_dark, n_light, n_between;
	int32_t dark_top, light_bot;           /* worst envelope edge over ALL plateaus */
	cmp_plateau_t dark, light;          /* the last plateau seen at each */
	int32_t thr, margin;
} run_t;

/* Feed `holds` patch states; classify every plateau. Levels within a
 * third of the step of a level count as that level, as box_cmp does. */
static run_t run(const light_sig_t *s, int holds, int32_t floor_)
{
	cmp_track_t t;
	run_t r = { 0 };
	double step = s->light - s->dark;

	r.dark_top = -1;
	r.light_bot = 99999;
	cmp_track_reset(&t);
	for (uint64_t us = 0; us < (uint64_t) holds * HOLD_US; us += 1000000 / RATE_HZ) {
		cmp_plateau_t p;

		if (!cmp_track_feed(&t, (int32_t) level_at(s, (double) us), us, floor_, &p)) {
			continue;
		}
		r.n++;
		if (fabs(p.mean - s->dark) <= step / 3) {
			r.n_dark++;
			r.dark = p;
			if (p.max > r.dark_top) { r.dark_top = p.max; }
		} else if (fabs(p.mean - s->light) <= step / 3) {
			r.n_light++;
			r.light = p;
			if (p.min < r.light_bot) { r.light_bot = p.min; }
		} else {
			r.n_between++;
		}
	}
	if (r.n_dark && r.n_light) {
		r.thr = cmp_track_threshold(&r.dark, &r.light, &r.margin);
	}
	return r;
}

static void show(const char *what, const run_t *r)
{
	printf("     %s: %d plateaus (dark %d, light %d, between %d)", what, r->n, r->n_dark,
	       r->n_light, r->n_between);
	if (r->n_dark && r->n_light) {
		printf("  dark %d (%d..%d)  light %d (%d..%d)  thr %d  margin %d",
		       r->dark.mean, r->dark.min, r->dark.max, r->light.mean, r->light.min,
		       r->light.max, r->thr, r->margin);
	}
	printf("\n");
}

int main(void)
{
	srand(1);

	printf("OLED (flat, a step, a little noise) -- the .14 rig:\n");
	{
		light_sig_t s = { 2085, 4086, 0, 0, 0, 5 };
		run_t r = run(&s, 6, 32);

		show("6 holds", &r);
		CHECK(r.n_dark >= 3 && r.n_light >= 3, "both levels found every hold");
		CHECK(r.n_between == 0, "no level in between");
		CHECK(abs(r.dark.mean - 2085) < 10 && abs(r.light.mean - 4086) < 10, "levels within 10 counts");
		CHECK(abs(r.thr - (2085 + 4086) / 2) < 20, "threshold at the midpoint (no ripple)");
	}

	printf("PWM backlight, 600 pp ripple on both levels (light clipped at the rail) -- hm0:\n");
	{
		double hz[] = { 240, 160, 120, 60 };

		for (int i = 0; i < 4; i++) {
			light_sig_t s = { 2890, 4049, 600, hz[i], 0, 5 };
			run_t r = run(&s, 6, 32);
			char what[32], msg[96];

			snprintf(what, sizeof what, "%3.0f Hz", hz[i]);
			show(what, &r);
			snprintf(msg, sizeof msg, "%3.0f Hz: both levels found", hz[i]);
			CHECK(r.n_dark >= 3 && r.n_light >= 3, msg);
			snprintf(msg, sizeof msg, "%3.0f Hz: no level in between", hz[i]);
			CHECK(r.n_between == 0, msg);
			snprintf(msg, sizeof msg, "%3.0f Hz: dark mean within 100 of 2890", hz[i]);
			CHECK(abs(r.dark.mean - 2890) < 100, msg);
			snprintf(msg, sizeof msg, "%3.0f Hz: threshold clears the dark ripple by 250+", hz[i]);
			CHECK(r.margin >= 250 && r.thr > 3190, msg);
			printf("     every dark plateau tops out <= %d, every light one bottoms >= %d\n", r.dark_top, r.light_bot);
			snprintf(msg, sizeof msg, "%3.0f Hz: no plateau envelope reaches the other level", hz[i]);
			CHECK(r.dark_top < 3300 && r.light_bot > 3650, msg);
		}
	}

	printf("a slow transition (60 ms ramps) is not a level:\n");
	{
		light_sig_t s = { 2000, 4000, 0, 0, 60000, 5 };
		run_t r = run(&s, 6, 32);

		show("6 holds", &r);
		CHECK(r.n_between == 0, "nothing reported mid-ramp");
		CHECK(r.n_dark >= 3 && r.n_light >= 3, "both levels still found");
	}

	printf("a transition inside a window next to a rippling level:\n");
	{
		/* 240 Hz ripple, steps (no ramp): the half-transitioned window must
		 * not pass as still against its rippling neighbour */
		light_sig_t s = { 2890, 4049, 600, 240, 0, 0 };
		int bad = 0;

		for (int off = 0; off < 8000; off += 500) {
			cmp_track_t t;

			cmp_track_reset(&t);
			for (uint64_t us = 0; us < 6u * HOLD_US; us += 200) {
				cmp_plateau_t p;
				uint64_t ts = us + (uint64_t) off;   /* shift windows against the steps */

				if (cmp_track_feed(&t, (int32_t) level_at(&s, (double) us), ts, 32, &p) &&
				    abs(p.mean - 2890) > 386 && abs(p.mean - 4049) > 386) {
					bad++;
				}
			}
		}
		printf("     16 window phases: %d in-between plateaus\n", bad);
		CHECK(bad == 0, "no in-between plateau at any window phase");
	}

	printf("ripples that overlap have no clean threshold, and say so:\n");
	{
		light_sig_t s = { 3300, 3900, 900, 240, 0, 0 };
		run_t r = run(&s, 6, 32);

		show("overlap", &r);
		CHECK(r.n_dark && r.n_light, "levels still found");
		CHECK(r.margin < 0, "margin negative");
		CHECK(abs(r.thr - 3600) < 30, "threshold falls back to the means' midpoint");
	}

	printf("sampling stops and resumes:\n");
	{
		cmp_track_t t;
		cmp_plateau_t p;
		int got = 0;

		cmp_track_reset(&t);
		for (uint64_t us = 0; us < 20000; us += 200) {
			got += cmp_track_feed(&t, 2000, us, 32, &p);
		}
		int before = got;

		/* 1 s later, a different level: the old window must not pair with it */
		for (uint64_t us = 1020000; us < 1020000 + 8200; us += 200) {
			got += cmp_track_feed(&t, 3000, us, 32, &p);
		}
		CHECK(before >= 1 && got == before, "no plateau paired across the gap");
	}

	printf(fails ? "\n%d FAILED\n" : "\nall passed\n", fails);
	return fails ? 1 : 0;
}
