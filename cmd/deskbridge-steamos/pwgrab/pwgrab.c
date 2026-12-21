/*
 * deskbridge-pwgrab: reads a screen from PipeWire and writes its frames to
 * standard output, for the Deskbridge server on SteamOS.
 *
 * In Game mode the Steam Deck's screen is drawn by gamescope, which offers
 * it as a PipeWire video source named "gamescope". PipeWire has to be used
 * through its own library, so this small program does that and nothing
 * else; the server, which is written in Go, starts it and reads its output.
 * Keeping it separate also means that if the library is missing or
 * misbehaves, only the picture is lost and the server can say why.
 *
 * Output: for every frame, a 24-byte header
 *     "DBGF", width u32, height u32, sequence u64, parts u32
 * (little-endian). With parts 0, width*height*4 bytes of pixels follow, in
 * rows from the top, each pixel blue, green, red and one unused byte: the
 * whole frame.
 *
 * With parts N (1 to 32), only what changed since the frame before
 * follows: N rectangles (x, y, width, height, each u32), then the pixels
 * of each rectangle in turn, in rows. This is sent when the source says
 * which parts of its picture it redrew (a Wayland desktop does; gamescope
 * does not), and saves copying a whole screen for a blinking cursor. A
 * whole frame is still sent every few seconds, so that nothing the source
 * failed to mention could stay wrong.
 *
 * Anything worth telling the person goes to standard error, one line each.
 *
 * In Desktop mode on Wayland the screen comes from the desktop's
 * screen-sharing portal instead, which hands over a private connection to
 * PipeWire (an open file, passed on by the server) and the number of the
 * video source to read: --fd and --node.
 *
 * Usage: deskbridge-pwgrab [--target NAME | --fd N --node ID] [--fps N]
 */
#define _GNU_SOURCE
#include <errno.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>
#include <unistd.h>
#include <sys/prctl.h>

#include <spa/param/video/format-utils.h>
#include <spa/debug/types.h>
#include <spa/param/video/type-info.h>
#include <pipewire/pipewire.h>

#define MAX_PARTS 32

struct grab {
	struct pw_main_loop *loop;
	struct pw_stream *stream;
	struct spa_hook listener;
	struct spa_video_info_raw info;
	int have_format;
	uint64_t min_gap_ns;
	uint64_t last_ns;
	uint64_t seq;
	uint8_t *out;
	size_t out_cap;
	int failed;

	/* What the source has said changed since the last frame written:
	 * rectangles, or (damage_all) no telling, so everything. */
	struct { uint32_t x, y, w, h; } damage[MAX_PARTS];
	int damage_n;
	int damage_all;
	uint64_t whole_ns; /* when a whole frame was last written */
	uint32_t whole_w, whole_h; /* and its size */
};

/* note_damage adds what a buffer says changed to what is still to be
 * written. Every buffer is asked, including ones that are then skipped,
 * since each speaks only of the change from the one before it. */
static void note_damage(struct grab *g, struct spa_buffer *buf)
{
	struct spa_meta *m;
	struct spa_meta_region *r;
	int any = 0;

	if (g->damage_all)
		return;
	m = spa_buffer_find_meta(buf, SPA_META_VideoDamage);
	if (m == NULL) {
		g->damage_all = 1;
		return;
	}
	spa_meta_for_each(r, m) {
		if (!spa_meta_region_is_valid(r))
			break;
		if (r->region.position.x < 0 || r->region.position.y < 0 || g->damage_n == MAX_PARTS) {
			g->damage_all = 1;
			return;
		}
		g->damage[g->damage_n].x = (uint32_t)r->region.position.x;
		g->damage[g->damage_n].y = (uint32_t)r->region.position.y;
		g->damage[g->damage_n].w = r->region.size.width;
		g->damage[g->damage_n].h = r->region.size.height;
		g->damage_n++;
		any = 1;
	}
	if (!any)
		g->damage_all = 1; /* it did not say: take it that anything may have changed */
}

static uint64_t now_ns(void)
{
	struct timespec ts;
	clock_gettime(CLOCK_MONOTONIC, &ts);
	return (uint64_t)ts.tv_sec * 1000000000ull + (uint64_t)ts.tv_nsec;
}

static int write_all(const uint8_t *p, size_t n)
{
	while (n > 0) {
		ssize_t w = write(STDOUT_FILENO, p, n);
		if (w < 0) {
			if (errno == EINTR)
				continue;
			return -1;
		}
		p += w;
		n -= (size_t)w;
	}
	return 0;
}

static void put32(uint8_t *p, uint32_t v)
{
	p[0] = v; p[1] = v >> 8; p[2] = v >> 16; p[3] = v >> 24;
}

static inline uint8_t clamp8(int v)
{
	return v < 0 ? 0 : v > 255 ? 255 : (uint8_t)v;
}

/* NV12 to blue, green, red, unused. Fixed-point, BT.709 or BT.601. */
static void nv12_rows(struct grab *g, const uint8_t *src, uint32_t stride, size_t avail)
{
	uint32_t w = g->info.size.width, h = g->info.size.height;
	int full = g->info.color_range == SPA_VIDEO_COLOR_RANGE_0_255;
	int bt601 = g->info.color_matrix == SPA_VIDEO_COLOR_MATRIX_BT601;
	/* Coefficients scaled by 1024. */
	int yk = full ? 1024 : 1192, yoff = full ? 0 : 16;
	int rv = bt601 ? (full ? 1436 : 1634) : (full ? 1613 : 1836);
	int gu = bt601 ? (full ? 352 : 401) : (full ? 192 : 218);
	int gv = bt601 ? (full ? 731 : 832) : (full ? 479 : 546);
	int bu = bt601 ? (full ? 1815 : 2066) : (full ? 1900 : 2163);
	const uint8_t *uvp = src + (size_t)stride * h;
	if ((size_t)stride * h + (size_t)stride * ((h + 1) / 2) > avail)
		return;
	for (uint32_t y = 0; y < h; y++) {
		const uint8_t *yr = src + (size_t)stride * y;
		const uint8_t *uv = uvp + (size_t)stride * (y / 2);
		uint8_t *o = g->out + (size_t)y * w * 4;
		for (uint32_t x = 0; x < w; x++) {
			int Y = (yr[x] - yoff) * yk;
			int U = uv[(x & ~1u)] - 128, V = uv[(x & ~1u) + 1] - 128;
			o[0] = clamp8((Y + bu * U + 512) >> 10);
			o[1] = clamp8((Y - gu * U - gv * V + 512) >> 10);
			o[2] = clamp8((Y + rv * V + 512) >> 10);
			o[3] = 255;
			o += 4;
		}
	}
}

/* pack_parts fills g->out with a frame holding only the rectangles that
 * changed, and returns its length; 0 if a whole frame should be sent
 * instead (a layout this cannot pick parts out of, or so much changed
 * that the whole is as quick). */
static size_t pack_parts(struct grab *g, struct spa_data *d, const uint8_t *src, size_t avail, uint32_t w, uint32_t h)
{
	int swap, n = 0;
	int32_t stride = d->chunk->stride;
	size_t area = 0, at;
	struct { uint32_t x, y, w, h; } part[MAX_PARTS];

	switch (g->info.format) {
	case SPA_VIDEO_FORMAT_BGRx:
	case SPA_VIDEO_FORMAT_BGRA:
		swap = 0;
		break;
	case SPA_VIDEO_FORMAT_RGBx:
	case SPA_VIDEO_FORMAT_RGBA:
		swap = 1;
		break;
	default:
		return 0;
	}
	if (stride <= 0)
		stride = (int32_t)(w * 4);
	if ((size_t)stride < (size_t)w * 4 || (size_t)stride * (h - 1) + (size_t)w * 4 > avail)
		return 0;
	for (int i = 0; i < g->damage_n; i++) {
		uint32_t x = g->damage[i].x, y = g->damage[i].y, pw = g->damage[i].w, ph = g->damage[i].h;
		if (x >= w || y >= h)
			continue;
		if (pw > w - x)
			pw = w - x;
		if (ph > h - y)
			ph = h - y;
		if (pw == 0 || ph == 0)
			continue;
		part[n].x = x;
		part[n].y = y;
		part[n].w = pw;
		part[n].h = ph;
		n++;
		area += (size_t)pw * ph;
	}
	if (n == 0 || area > (size_t)w * h / 2)
		return 0;
	memcpy(g->out, "DBGF", 4);
	put32(g->out + 4, w);
	put32(g->out + 8, h);
	put32(g->out + 12, (uint32_t)g->seq);
	put32(g->out + 16, (uint32_t)(g->seq >> 32));
	put32(g->out + 20, (uint32_t)n);
	at = 24;
	for (int i = 0; i < n; i++) {
		put32(g->out + at, part[i].x);
		put32(g->out + at + 4, part[i].y);
		put32(g->out + at + 8, part[i].w);
		put32(g->out + at + 12, part[i].h);
		at += 16;
	}
	for (int i = 0; i < n; i++) {
		for (uint32_t y = 0; y < part[i].h; y++) {
			const uint8_t *s = src + (size_t)stride * (part[i].y + y) + (size_t)part[i].x * 4;
			uint8_t *o = g->out + at;
			if (!swap) {
				memcpy(o, s, (size_t)part[i].w * 4);
			} else {
				for (uint32_t x = 0; x < part[i].w; x++) {
					o[x * 4] = s[x * 4 + 2];
					o[x * 4 + 1] = s[x * 4 + 1];
					o[x * 4 + 2] = s[x * 4];
					o[x * 4 + 3] = 255;
				}
			}
			at += (size_t)part[i].w * 4;
		}
	}
	return at;
}

static void on_process(void *userdata)
{
	struct grab *g = userdata;
	struct pw_buffer *b = NULL, *next;

	/* Take the newest frame and hand any older ones straight back. */
	while ((next = pw_stream_dequeue_buffer(g->stream)) != NULL) {
		if (b)
			pw_stream_queue_buffer(g->stream, b);
		b = next;
		note_damage(g, b->buffer);
	}
	if (!b)
		return;

	struct spa_buffer *buf = b->buffer;
	uint64_t t = now_ns();
	if (!g->have_format || buf->n_datas < 1 || buf->datas[0].data == NULL || buf->datas[0].chunk == NULL)
		goto done;
	if (g->last_ns && t - g->last_ns < g->min_gap_ns)
		goto done; /* sooner than asked for: skip it */

	{
		struct spa_data *d = &buf->datas[0];
		uint32_t w = g->info.size.width, h = g->info.size.height;
		size_t need = (size_t)w * h * 4;
		uint32_t off = d->chunk->offset;
		if (d->maxsize == 0 || off >= d->maxsize)
			off = 0;
		size_t avail = d->maxsize - off;
		if (d->chunk->size > 0 && d->chunk->size < avail)
			avail = d->chunk->size;
		const uint8_t *src = (const uint8_t *)d->data + off;
		if (w == 0 || h == 0 || w > 16384 || h > 16384)
			goto done;
		if (g->out_cap < need + 24 + MAX_PARTS * 16) {
			free(g->out);
			g->out = malloc(need + 24 + MAX_PARTS * 16);
			g->out_cap = g->out ? need + 24 + MAX_PARTS * 16 : 0;
			if (!g->out)
				goto done;
		}
		/* Only what changed, if the source said what that was, a whole
		 * frame of this size has gone before, and not too long ago. */
		if (!g->damage_all && g->damage_n > 0 && g->whole_w == w && g->whole_h == h &&
		    t - g->whole_ns < 3000000000ull) {
			size_t n = pack_parts(g, d, src, avail, w, h);
			if (n > 0) {
				g->seq++;
				g->last_ns = t;
				g->damage_n = 0;
				if (write_all(g->out, n) < 0)
					pw_main_loop_quit(g->loop);
				goto done;
			}
		}
		uint8_t *px = g->out + 24;
		/* nv12_rows writes through g->out as the pixel area. */
		uint8_t *whole = g->out;
		g->out = px;
		int ok = 1;
		switch (g->info.format) {
		case SPA_VIDEO_FORMAT_BGRx:
		case SPA_VIDEO_FORMAT_BGRA:
		case SPA_VIDEO_FORMAT_RGBx:
		case SPA_VIDEO_FORMAT_RGBA: {
			int32_t stride = d->chunk->stride;
			if (stride <= 0)
				stride = (int32_t)(w * 4);
			if ((size_t)stride < (size_t)w * 4 || (size_t)stride * (h - 1) + (size_t)w * 4 > avail) {
				ok = 0;
				break;
			}
			int swap = g->info.format == SPA_VIDEO_FORMAT_RGBx || g->info.format == SPA_VIDEO_FORMAT_RGBA;
			for (uint32_t y = 0; y < h; y++) {
				const uint8_t *s = src + (size_t)stride * y;
				uint8_t *o = px + (size_t)y * w * 4;
				if (!swap) {
					memcpy(o, s, (size_t)w * 4);
				} else {
					for (uint32_t x = 0; x < w; x++) {
						o[x * 4] = s[x * 4 + 2];
						o[x * 4 + 1] = s[x * 4 + 1];
						o[x * 4 + 2] = s[x * 4];
						o[x * 4 + 3] = 255;
					}
				}
			}
			break;
		}
		case SPA_VIDEO_FORMAT_NV12: {
			int32_t stride = d->chunk->stride;
			if (stride <= 0)
				stride = (int32_t)w;
			if ((uint32_t)stride < w) {
				ok = 0;
				break;
			}
			nv12_rows(g, src, (uint32_t)stride, avail);
			break;
		}
		default:
			ok = 0;
		}
		g->out = whole;
		if (ok) {
			memcpy(whole, "DBGF", 4);
			put32(whole + 4, w);
			put32(whole + 8, h);
			put32(whole + 12, (uint32_t)g->seq);
			put32(whole + 16, (uint32_t)(g->seq >> 32));
			put32(whole + 20, 0);
			g->seq++;
			g->last_ns = t;
			g->damage_n = 0;
			g->damage_all = 0;
			g->whole_ns = t;
			g->whole_w = w;
			g->whole_h = h;
			if (write_all(whole, need + 24) < 0) {
				/* The server has gone. */
				pw_main_loop_quit(g->loop);
			}
		}
	}
done:
	pw_stream_queue_buffer(g->stream, b);
}

static void on_param_changed(void *userdata, uint32_t id, const struct spa_pod *param)
{
	struct grab *g = userdata;
	uint32_t media_type, media_subtype;

	if (param == NULL || id != SPA_PARAM_Format)
		return;
	if (spa_format_parse(param, &media_type, &media_subtype) < 0)
		return;
	if (media_type != SPA_MEDIA_TYPE_video || media_subtype != SPA_MEDIA_SUBTYPE_raw)
		return;
	if (spa_format_video_raw_parse(param, &g->info) < 0) {
		fprintf(stderr, "error: the screen's video format could not be read\n");
		return;
	}
	g->have_format = 1;
	fprintf(stderr, "format: %s %ux%u\n", spa_debug_type_find_name(spa_type_video_format, g->info.format),
		g->info.size.width, g->info.size.height);

	/* Ask for buffers this program can read directly: ordinary shared
	 * memory, not ones that live on the graphics chip. */
	uint8_t buffer[512];
	struct spa_pod_builder b = SPA_POD_BUILDER_INIT(buffer, sizeof(buffer));
	const struct spa_pod *params[2];
	params[0] = spa_pod_builder_add_object(&b,
		SPA_TYPE_OBJECT_ParamBuffers, SPA_PARAM_Buffers,
		SPA_PARAM_BUFFERS_dataType, SPA_POD_CHOICE_FLAGS_Int((1 << SPA_DATA_MemPtr) | (1 << SPA_DATA_MemFd)));
	/* And, with each, a note of which parts of the picture changed, from
	 * a source that keeps one. */
	params[1] = spa_pod_builder_add_object(&b,
		SPA_TYPE_OBJECT_ParamMeta, SPA_PARAM_Meta,
		SPA_PARAM_META_type, SPA_POD_Id(SPA_META_VideoDamage),
		SPA_PARAM_META_size, SPA_POD_CHOICE_RANGE_Int(
			sizeof(struct spa_meta_region) * 16,
			sizeof(struct spa_meta_region) * 1,
			sizeof(struct spa_meta_region) * 16));
	pw_stream_update_params(g->stream, params, 2);
	/* A new format: whatever went before no longer counts. */
	g->damage_all = 1;
	g->whole_w = g->whole_h = 0;
}

static void on_state_changed(void *userdata, enum pw_stream_state old, enum pw_stream_state state, const char *error)
{
	struct grab *g = userdata;
	(void)old;
	fprintf(stderr, "state: %s%s%s\n", pw_stream_state_as_string(state), error ? ": " : "", error ? error : "");
	if (state == PW_STREAM_STATE_ERROR) {
		g->failed = 1;
		pw_main_loop_quit(g->loop);
	}
}

static const struct pw_stream_events stream_events = {
	PW_VERSION_STREAM_EVENTS,
	.state_changed = on_state_changed,
	.param_changed = on_param_changed,
	.process = on_process,
};

static void do_quit(void *userdata, int signal_number)
{
	struct grab *g = userdata;
	(void)signal_number;
	pw_main_loop_quit(g->loop);
}

int main(int argc, char *argv[])
{
	struct grab g = { 0 };
	const char *target = "gamescope";
	int fps = 30;
	int remote_fd = -1;
	long node = -1;

	for (int i = 1; i < argc; i++) {
		if (!strcmp(argv[i], "--target") && i + 1 < argc)
			target = argv[++i];
		else if (!strcmp(argv[i], "--fps") && i + 1 < argc)
			{ fps = 0; for (const char *c = argv[++i]; *c >= '0' && *c <= '9'; c++) fps = fps * 10 + (*c - '0'); }
		else if (!strcmp(argv[i], "--fd") && i + 1 < argc) {
			remote_fd = 0;
			for (const char *c = argv[++i]; *c >= '0' && *c <= '9'; c++)
				remote_fd = remote_fd * 10 + (*c - '0');
		} else if (!strcmp(argv[i], "--node") && i + 1 < argc) {
			node = 0;
			for (const char *c = argv[++i]; *c >= '0' && *c <= '9'; c++)
				node = node * 10 + (*c - '0');
		} else if (!strcmp(argv[i], "--version")) {
			pw_init(&argc, &argv);
			fprintf(stderr, "pipewire library %s (built for %s)\n", pw_get_library_version(), pw_get_headers_version());
			return 0;
		}
	}
	if (fps < 1 || fps > 120)
		fps = 30;
	/* A little under the gap, so a source running at exactly this rate
	 * is not halved by small differences in timing. */
	g.min_gap_ns = 1000000000ull / (uint64_t)fps * 8 / 10;

	prctl(PR_SET_PDEATHSIG, SIGTERM); /* go when the server goes */
	signal(SIGPIPE, SIG_IGN);

	pw_init(&argc, &argv);
	g.loop = pw_main_loop_new(NULL);
	if (!g.loop) {
		fprintf(stderr, "error: PipeWire could not be started in this program\n");
		return 2;
	}
	pw_loop_add_signal(pw_main_loop_get_loop(g.loop), SIGINT, do_quit, &g);
	pw_loop_add_signal(pw_main_loop_get_loop(g.loop), SIGTERM, do_quit, &g);

	struct pw_properties *props = pw_properties_new(
		PW_KEY_MEDIA_TYPE, "Video",
		PW_KEY_MEDIA_CATEGORY, "Capture",
		PW_KEY_MEDIA_ROLE, "Screen",
		PW_KEY_NODE_NAME, "deskbridge",
		PW_KEY_NODE_DESCRIPTION, "Deskbridge screen sharing",
		NULL);
	char node_name[32];
	if (node >= 0) {
		snprintf(node_name, sizeof(node_name), "%ld", node);
		target = node_name;
	}
	if (target && *target)
		pw_properties_set(props, PW_KEY_TARGET_OBJECT, target);

	if (remote_fd >= 0) {
		/* The connection the portal handed over, not the usual one. */
		struct pw_context *context = pw_context_new(pw_main_loop_get_loop(g.loop), NULL, 0);
		struct pw_core *core = context ? pw_context_connect_fd(context, remote_fd, NULL, 0) : NULL;
		if (!core) {
			fprintf(stderr, "error: could not use the PipeWire connection the desktop handed over (%s)\n", strerror(errno));
			return 3;
		}
		g.stream = pw_stream_new(core, "deskbridge", props);
		if (g.stream)
			pw_stream_add_listener(g.stream, &g.listener, &stream_events, &g);
	} else {
		g.stream = pw_stream_new_simple(pw_main_loop_get_loop(g.loop), "deskbridge", props, &stream_events, &g);
	}
	if (!g.stream) {
		fprintf(stderr, "error: could not reach PipeWire (%s)\n", strerror(errno));
		return 3;
	}

	uint8_t buffer[1024];
	struct spa_pod_builder b = SPA_POD_BUILDER_INIT(buffer, sizeof(buffer));
	const struct spa_pod *params[1];
	params[0] = spa_pod_builder_add_object(&b,
		SPA_TYPE_OBJECT_Format, SPA_PARAM_EnumFormat,
		SPA_FORMAT_mediaType, SPA_POD_Id(SPA_MEDIA_TYPE_video),
		SPA_FORMAT_mediaSubtype, SPA_POD_Id(SPA_MEDIA_SUBTYPE_raw),
		SPA_FORMAT_VIDEO_format, SPA_POD_CHOICE_ENUM_Id(6,
			SPA_VIDEO_FORMAT_BGRx,
			SPA_VIDEO_FORMAT_BGRx,
			SPA_VIDEO_FORMAT_BGRA,
			SPA_VIDEO_FORMAT_RGBx,
			SPA_VIDEO_FORMAT_RGBA,
			SPA_VIDEO_FORMAT_NV12),
		SPA_FORMAT_VIDEO_size, SPA_POD_CHOICE_RANGE_Rectangle(
			&SPA_RECTANGLE(1280, 800),
			&SPA_RECTANGLE(1, 1),
			&SPA_RECTANGLE(16384, 16384)),
		SPA_FORMAT_VIDEO_framerate, SPA_POD_CHOICE_RANGE_Fraction(
			&SPA_FRACTION(0, 1),
			&SPA_FRACTION(0, 1),
			&SPA_FRACTION(1000, 1)));

	if (pw_stream_connect(g.stream, PW_DIRECTION_INPUT, node >= 0 ? (uint32_t)node : PW_ID_ANY,
			      PW_STREAM_FLAG_AUTOCONNECT | PW_STREAM_FLAG_MAP_BUFFERS, params, 1) < 0) {
		fprintf(stderr, "error: could not ask PipeWire for the screen (%s)\n", strerror(errno));
		return 4;
	}
	fprintf(stderr, "waiting: for the video source \"%s\"\n", target);

	pw_main_loop_run(g.loop);

	pw_stream_destroy(g.stream);
	pw_main_loop_destroy(g.loop);
	pw_deinit();
	free(g.out);
	return g.failed ? 5 : 0;
}
