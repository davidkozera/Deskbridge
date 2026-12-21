/* A stand-in for gamescope's PipeWire video source, for testing pwgrab
 * where there is no Steam Deck: a "gamescope" node offering BGRx frames of
 * a fixed size, allocated the way gamescope's are. Not shipped.
 *
 * With FAKESCOPE_DAMAGE set it behaves as a Wayland desktop does instead:
 * the picture is a still background with one white block moving across
 * it, and each frame says which parts changed (where the block was and
 * where it is now). */
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <signal.h>
#include <spa/param/video/format-utils.h>
#include <pipewire/pipewire.h>

#define W 1280
#define H 800

struct data {
	struct pw_main_loop *loop;
	struct pw_stream *stream;
	struct spa_hook listener;
	struct spa_source *timer;
	uint32_t n;
	int damage;
};

#define BLOCK_W 120
#define BLOCK_H 80
#define BLOCK_Y 300

static uint32_t block_x(uint32_t n) { return (n * 13) % (W - BLOCK_W); }

static void on_process(void *userdata)
{
	struct data *d = userdata;
	struct pw_buffer *b = pw_stream_dequeue_buffer(d->stream);
	if (!b)
		return;
	struct spa_buffer *buf = b->buffer;
	uint8_t *p = buf->datas[0].data;
	if (p && d->damage) {
		uint32_t bx = block_x(d->n), was = block_x(d->n ? d->n - 1 : 0);
		for (uint32_t y = 0; y < H; y++)
			for (uint32_t x = 0; x < W; x++) {
				uint8_t *o = p + (size_t)(y * W + x) * 4;
				int in = y >= BLOCK_Y && y < BLOCK_Y + BLOCK_H && x >= bx && x < bx + BLOCK_W;
				o[0] = in ? 255 : (uint8_t)x; o[1] = in ? 255 : (uint8_t)y; o[2] = in ? 255 : 7; o[3] = 0;
			}
		buf->datas[0].chunk->offset = 0;
		buf->datas[0].chunk->size = W * H * 4;
		buf->datas[0].chunk->stride = W * 4;
		struct spa_meta *m = spa_buffer_find_meta(buf, SPA_META_VideoDamage);
		if (m) {
			struct spa_meta_region *r = spa_meta_first(m);
			uint32_t room = m->size / sizeof(*r), i = 0;
			if (d->n > 0 && i < room)
				r[i++].region = SPA_REGION(was, BLOCK_Y, BLOCK_W, BLOCK_H);
			if (i < room)
				r[i++].region = SPA_REGION(bx, BLOCK_Y, BLOCK_W, BLOCK_H);
			if (i < room)
				r[i].region = SPA_REGION(0, 0, 0, 0); /* the end of the list */
		}
	} else if (p) {
		/* Every pixel says where it is and which frame this is. */
		for (uint32_t y = 0; y < H; y++)
			for (uint32_t x = 0; x < W; x++) {
				uint8_t *o = p + (size_t)(y * W + x) * 4;
				o[0] = (uint8_t)x; o[1] = (uint8_t)y; o[2] = (uint8_t)d->n; o[3] = 0;
			}
		buf->datas[0].chunk->offset = 0;
		buf->datas[0].chunk->size = W * H * 4;
		buf->datas[0].chunk->stride = W * 4;
	}
	d->n++;
	pw_stream_queue_buffer(d->stream, b);
}

static void on_timeout(void *userdata, uint64_t expirations)
{
	struct data *d = userdata;
	(void)expirations;
	pw_stream_trigger_process(d->stream);
}

static void on_state(void *userdata, enum pw_stream_state old, enum pw_stream_state state, const char *error)
{
	struct data *d = userdata;
	(void)old;
	fprintf(stderr, "fakescope: %s %s\n", pw_stream_state_as_string(state), error ? error : "");
	if (state == PW_STREAM_STATE_STREAMING) {
		struct timespec t = { 0, 1 }, i = { 0, 16 * SPA_NSEC_PER_MSEC };
		pw_loop_update_timer(pw_main_loop_get_loop(d->loop), d->timer, &t, &i, false);
	}
}

static void on_param(void *userdata, uint32_t id, const struct spa_pod *param)
{
	struct data *d = userdata;
	if (!param || id != SPA_PARAM_Format)
		return;
	uint8_t buffer[512];
	struct spa_pod_builder b = SPA_POD_BUILDER_INIT(buffer, sizeof(buffer));
	const struct spa_pod *params[2];
	params[0] = spa_pod_builder_add_object(&b,
		SPA_TYPE_OBJECT_ParamBuffers, SPA_PARAM_Buffers,
		SPA_PARAM_BUFFERS_buffers, SPA_POD_CHOICE_RANGE_Int(4, 1, 8),
		SPA_PARAM_BUFFERS_blocks, SPA_POD_Int(1),
		SPA_PARAM_BUFFERS_size, SPA_POD_Int(W * H * 4),
		SPA_PARAM_BUFFERS_stride, SPA_POD_Int(W * 4),
		SPA_PARAM_BUFFERS_dataType, SPA_POD_CHOICE_FLAGS_Int(1 << SPA_DATA_MemFd));
	params[1] = spa_pod_builder_add_object(&b,
		SPA_TYPE_OBJECT_ParamMeta, SPA_PARAM_Meta,
		SPA_PARAM_META_type, SPA_POD_Id(SPA_META_VideoDamage),
		SPA_PARAM_META_size, SPA_POD_CHOICE_RANGE_Int(
			sizeof(struct spa_meta_region) * 16,
			sizeof(struct spa_meta_region) * 1,
			sizeof(struct spa_meta_region) * 16));
	pw_stream_update_params(d->stream, params, d->damage ? 2 : 1);
}

static const struct pw_stream_events events = {
	PW_VERSION_STREAM_EVENTS,
	.state_changed = on_state,
	.param_changed = on_param,
	.process = on_process,
};

int main(int argc, char *argv[])
{
	struct data d = { 0 };
	d.damage = getenv("FAKESCOPE_DAMAGE") != NULL;
	pw_init(&argc, &argv);
	d.loop = pw_main_loop_new(NULL);
	d.timer = pw_loop_add_timer(pw_main_loop_get_loop(d.loop), on_timeout, &d);
	d.stream = pw_stream_new_simple(pw_main_loop_get_loop(d.loop), "gamescope",
		pw_properties_new(PW_KEY_MEDIA_CLASS, "Video/Source", NULL), &events, &d);
	uint8_t buffer[1024];
	struct spa_pod_builder b = SPA_POD_BUILDER_INIT(buffer, sizeof(buffer));
	const struct spa_pod *params[1];
	params[0] = spa_pod_builder_add_object(&b,
		SPA_TYPE_OBJECT_Format, SPA_PARAM_EnumFormat,
		SPA_FORMAT_mediaType, SPA_POD_Id(SPA_MEDIA_TYPE_video),
		SPA_FORMAT_mediaSubtype, SPA_POD_Id(SPA_MEDIA_SUBTYPE_raw),
		SPA_FORMAT_VIDEO_format, SPA_POD_Id(SPA_VIDEO_FORMAT_BGRx),
		SPA_FORMAT_VIDEO_size, SPA_POD_Rectangle(&SPA_RECTANGLE(W, H)),
		SPA_FORMAT_VIDEO_framerate, SPA_POD_Fraction(&SPA_FRACTION(0, 1)));
	pw_stream_connect(d.stream, PW_DIRECTION_OUTPUT, PW_ID_ANY, PW_STREAM_FLAG_DRIVER | PW_STREAM_FLAG_MAP_BUFFERS, params, 1);
	pw_main_loop_run(d.loop);
	return 0;
}
