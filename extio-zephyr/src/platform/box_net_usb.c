/*
 * box_net_usb.c -- RW612/Zephyr implementation of the box_net_usb.h seam.
 * CDC-ACM data pipe over interrupt-driven UART with RX/TX ring buffers.
 */
#include "box_net_usb.h"
#include "box_usbd.h"
#include "box_event.h"
#include "box_gpio.h"                   /* box_gpio_now_us: inbound arrival stamps */

#include <zephyr/kernel.h>
#include <zephyr/drivers/uart.h>
#include <zephyr/sys/ring_buffer.h>

static const struct device *data_dev;      /* cdc_acm_data: the 128-byte frame pipe */
static const struct device *console_dev;   /* cdc_acm_console: human CLI            */

/* 64 frames each way. The original 8*128 was THE USB burst cliff the
 * extio_test campaign measured (2026-08-02): exactly ~8 back-to-back host
 * frames survived a burst -- OTA chunks, then config pushes, then schedule
 * commands, all clipped at this ring while the UDC pool and event slab took
 * the blame (both were bumped first; the cliff moved not one frame). The
 * matching 8-frame TX ring was the 45 ms usb_send_max_us stall under analog
 * streaming: the publisher blocks the service loop whenever a kilobyte of
 * blocks is in flight. 8 KB each way costs 14 KB of RAM on boards sitting
 * at ~58%, and turns a stalled host into bounded, visible drops instead of
 * an invisible per-burst tail loss. The CDC class fifos (DT rx-fifo-size /
 * tx-fifo-size on cdc_acm_data) are widened in the board overlays to match
 * -- both stages must clear a burst or the narrower one clamps it. */
RING_BUF_DECLARE(rx_rb, 64 * 128);
RING_BUF_DECLARE(tx_rb, 64 * 128);

/* ---- arrival stamps for inbound bytes (+126) ----
 *
 * A frame's arrival time used to be when the SERVICE LOOP framed it, which is
 * up to a loop pass (measured to ~3.7 ms) after it landed. On USB the box's
 * whole clock rides on that stamp -- each extio/clock tick is "dserv time T
 * arrived at box time arr" -- and the tick filter, which follows late ticks a
 * quarter of the way, settled the box clock ~1.3-1.8 ms behind dserv. Seen
 * 2026-12-01 on the Teensy 4.1 phototrigger box over USB: comparator edges
 * read that much earlier than the same monitor measured over PTP.
 *
 * So stamp each chunk HERE, as the CDC class hands it over, and keep
 * (cumulative byte count at its end, time) per chunk. The poll then reports,
 * for the bytes it returns, where each chunk ends and when it arrived
 * (box_net_usb_rx_marks), and the loop frames chunk by chunk so a frame
 * carries the arrival of its LAST byte. A chunk whose stamp could not be kept
 * (stamp ring full: a flood the loop has not drained) is attributed to the
 * next stamped chunk, i.e. reads LATER than it arrived -- the safe direction
 * for a filter that trusts early ticks most. */
#define RX_STAMPS 64
static struct {
	uint32_t end;                /* rx_in just after this chunk */
	uint64_t us;                 /* box_gpio_now_us() as it was read */
} rx_st[RX_STAMPS];
static uint32_t rx_in;               /* ISR: bytes into rx_rb, ever (wraps) */
static atomic_t rx_st_w;             /* ISR: stamps written, ever           */
static atomic_t rx_st_r;             /* loop: stamps retired, ever          */
static uint32_t rx_out;              /* loop: bytes handed out, ever        */
#define RX_MARKS 8
static uint16_t mk_end[RX_MARKS];    /* marks for the LAST poll's bytes     */
static uint64_t mk_us[RX_MARKS];
static int      mk_n;

/* CDC-ACM data ISR: pump RX into rx_rb, drain tx_rb into the TX FIFO. */
static void data_isr(const struct device *dev, void *user)
{
	ARG_UNUSED(user);
	while (uart_irq_update(dev), uart_irq_is_pending(dev)) {
		if (uart_irq_rx_ready(dev)) {
			uint8_t tmp[64];
			uint64_t t = box_gpio_now_us();
			int n = uart_fifo_read(dev, tmp, sizeof tmp);
			if (n > 0) {
				uint32_t put = ring_buf_put(&rx_rb, tmp, (uint32_t) n);

				if (put) {
					uint32_t w = (uint32_t) atomic_get(&rx_st_w);

					rx_in += put;
					if (w - (uint32_t) atomic_get(&rx_st_r) < RX_STAMPS) {
						rx_st[w % RX_STAMPS].end = rx_in;
						rx_st[w % RX_STAMPS].us  = t;
						atomic_set(&rx_st_w, (atomic_val_t)(w + 1));
					}
				}
				box_event_signal();   /* inbound frame bytes: wake the loop */
			}
		}
		if (uart_irq_tx_ready(dev)) {
			uint8_t *p;
			uint32_t sz = ring_buf_get_claim(&tx_rb, &p, 64);
			if (sz == 0) {
				uart_irq_tx_disable(dev);       /* nothing queued */
			} else {
				int wrote = uart_fifo_fill(dev, p, sz);
				ring_buf_get_finish(&tx_rb, wrote > 0 ? (uint32_t) wrote : 0);
			}
		}
	}
}

int box_net_usb_reading(void)
{
	uint32_t dtr = 0;
	if (!data_dev) {
		return 0;
	}
	uart_line_ctrl_get(data_dev, UART_LINE_CTRL_DTR, &dtr);
	return dtr ? 1 : 0;
}

const struct device *box_net_usb_console(void) { return console_dev; }

int box_net_usb_init(int with_data_pipe)
{
	data_dev    = DEVICE_DT_GET(DT_NODELABEL(cdc_acm_data));
	console_dev = DEVICE_DT_GET(DT_NODELABEL(cdc_acm_console));
	if (!device_is_ready(data_dev)) {
		return -1;
	}

	int err = box_usbd_start(NULL, with_data_pipe);
	if (err) {
		return err;
	}

	/* No data pipe -> no RX interrupt to arm. The uart device still exists (it is
	 * a devicetree node and its driver inits regardless), but its class was never
	 * registered with the USB stack, so there are no endpoints behind it. Arming
	 * the ISR anyway would be harmless-but-dishonest; skipping it keeps "no data
	 * pipe" true all the way down. The console is unaffected -- box_console owns
	 * it separately, which is what keeps a declared-Ethernet box diagnosable. */
	if (with_data_pipe) {
		uart_irq_callback_user_data_set(data_dev, data_isr, NULL);
		uart_irq_rx_enable(data_dev);
	}
	return 0;
}

/* DTR as the last poll saw it. A rise is a fresh session (BOX_NET_RESET). */
static int prev_dtr;

void box_net_usb_session_reset(void)
{
	prev_dtr = 0;
}

int box_net_usb_server_poll(uint8_t *buf, int max)
{
	int dtr = box_net_usb_reading();
	mk_n = 0;
	if (dtr && !prev_dtr) {                     /* host just opened the tty */
		prev_dtr = dtr;
		ring_buf_reset(&rx_rb);
		rx_out = rx_in;                     /* the stamps go with the bytes */
		atomic_set(&rx_st_r, atomic_get(&rx_st_w));
		return BOX_NET_RESET;
	}
	prev_dtr = dtr;
	if (max <= 0) {
		return 0;
	}
	int n = (int) ring_buf_get(&rx_rb, buf, (uint32_t) max);

	if (n <= 0) {
		return n;
	}

	/* Mark where each stamped chunk ends within these n bytes. A chunk cut
	 * by `max` marks the rest of this poll and stays for the next one. */
	uint32_t from = rx_out;
	uint32_t r = (uint32_t) atomic_get(&rx_st_r);
	uint32_t w = (uint32_t) atomic_get(&rx_st_w);

	rx_out += (uint32_t) n;
	while (r != w && mk_n < RX_MARKS) {
		uint32_t e = rx_st[r % RX_STAMPS].end;
		uint64_t us = rx_st[r % RX_STAMPS].us;

		if ((int32_t)(e - from) <= 0) {     /* wholly before: stale */
			r++;
			continue;
		}
		if ((int32_t)(e - rx_out) >= 0) {   /* covers the rest of this poll */
			mk_end[mk_n] = (uint16_t) n;
			mk_us[mk_n++] = us;
			if (e == rx_out) {
				r++;
			}
			break;
		}
		mk_end[mk_n] = (uint16_t)(e - from);
		mk_us[mk_n++] = us;
		r++;
	}
	atomic_set(&rx_st_r, (atomic_val_t) r);
	if (mk_n == 0 || mk_end[mk_n - 1] != (uint16_t) n) {
		/* bytes with no stamp left (marks full, or stamps dropped):
		 * unknown arrival -- the caller falls back to processing time */
		if (mk_n == RX_MARKS) {
			mk_n--;
		}
		mk_end[mk_n] = (uint16_t) n;
		mk_us[mk_n++] = 0;
	}
	return n;
}

int box_net_usb_rx_marks(uint16_t *end, uint64_t *us, int max)
{
	int k = mk_n < max ? mk_n : max;

	for (int i = 0; i < k; i++) {
		end[i] = mk_end[i];
		us[i]  = mk_us[i];
	}
	return k;
}

/* ---- send-cost instrumentation (mirrors box_net_eth.c) ----
 * USB is ASYNCHRONOUS BY CONSTRUCTION: this copies into a ring and enables the
 * TX interrupt, so the caller pays a memcpy and the wire time happens in the ISR.
 * Ethernet's send was a full stack traversal INLINE in the caller -- 275 us
 * before the ITCM fix, 61 us after. Publishing both lets a datapoint budget be
 * derived rather than guessed.
 *
 * For USB the binding limit is NOT loop time, it is the ring filling faster than
 * the host drains it: drops are whole frames (never partial), counted here. A
 * rising drop count is the real "too many datapoints" signal on this transport. */
static uint32_t usend_last_us, usend_max_us, usend_drops;

/* ---- how FULL the ring gets, and how often it refuses ----
 *
 * ADDED 2026-09-01 after a box went silent for eleven minutes with dserv's
 * reader open and healthy (rx_bin frozen, rx_bad 0, alive 1) and revived on the
 * first inbound byte. Everything above this layer looked fine; the counters
 * that existed could not distinguish "nothing to send" from "the ring is full
 * and nothing is draining it", because a refusal here is a plain `return 0`
 * that the caller retries. usend_drops only counts the SINGLE-frame path
 * (box_net_usb_client_send), so the gathered path -- which is how essentially
 * every frame leaves this box -- was contributing to no counter at all.
 *
 * hwm is bytes, not frames, and is never reset: the question it answers is
 * "has this ring EVER been close to full", which a live reading cannot answer
 * on a box that has already recovered. */
static uint32_t utx_hwm, utx_full;

void box_net_usb_send_stats(uint32_t *last_us, uint32_t *max_us, uint32_t *drops)
{
	if (last_us) *last_us = usend_last_us;
	if (max_us)  *max_us  = usend_max_us;
	if (drops)   *drops   = usend_drops;
}

void box_net_usb_tx_stats(uint32_t *hwm, uint32_t *full, uint32_t *size)
{
	if (hwm)  *hwm  = utx_hwm;
	if (full) *full = utx_full;
	if (size) *size = ring_buf_capacity_get(&tx_rb);
}

/* Called after every successful put: record the deepest the ring has been. */
static inline void note_tx_depth(void)
{
	uint32_t used = ring_buf_capacity_get(&tx_rb) - ring_buf_space_get(&tx_rb);

	if (used > utx_hwm) {
		utx_hwm = used;
	}
}

int box_net_usb_client_send(const uint8_t *buf, int len)
{
	if (!box_net_usb_reading()) {
		return -1;                          /* host not draining */
	}
	if (ring_buf_space_get(&tx_rb) < (uint32_t) len) {
		usend_drops++;
		return -2;                          /* no room -> drop whole frame, never partial */
	}
	uint32_t t0 = k_cycle_get_32();
	(void) ring_buf_put(&tx_rb, buf, (uint32_t) len);
	note_tx_depth();
	uart_irq_tx_enable(data_dev);
	uint32_t dt = k_cyc_to_us_floor32(k_cycle_get_32() - t0);

	usend_last_us = dt;
	if (dt > usend_max_us) {
		usend_max_us = dt;
	}
	return 0;
}

int box_net_usb_client_send_stream(const uint8_t *buf, int len)
{
	if (!box_net_usb_reading()) {
		return -1;
	}
	/* Whole frames only: the ring is drained by the CDC ISR with no notion of
	 * record boundaries, so a partial frame here would be a partial frame on
	 * the wire. Truncating to frame granularity is what makes the caller's
	 * resume-at-offset arithmetic stay record-aligned. */
	uint32_t space = ring_buf_space_get(&tx_rb);
	int take = (int) MIN((uint32_t) len, space);

	take -= take % 128;                     /* the ring is declared in 128s too */
	if (take == 0) {
		/* NOT room for even one whole frame. The caller (box_pub's
		 * send_gather) retries, so this is the one place that knows the
		 * transport is refusing -- count it or the refusal is invisible. */
		utx_full++;
		return 0;
	}
	uint32_t t0 = k_cycle_get_32();

	(void) ring_buf_put(&tx_rb, buf, (uint32_t) take);
	note_tx_depth();
	uart_irq_tx_enable(data_dev);
	uint32_t dt = k_cyc_to_us_floor32(k_cycle_get_32() - t0);

	usend_last_us = dt;
	if (dt > usend_max_us) {
		usend_max_us = dt;
	}
	return take;
}
