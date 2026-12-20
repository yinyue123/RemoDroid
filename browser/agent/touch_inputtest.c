/* A real touch screen on Linux: the X server's inputtest driver (xf86-input-inputtest, shipped in
 * xserver-xorg-core), configured as a "Touch" device. It reads events from a Unix socket and gives
 * clients an XI2 direct-touch device, which is what Chromium takes for a touchscreen. Nothing is made
 * in the kernel, so this works in a container whose Xorg is its own (browser/hqnode/rd-xorg-*.conf):
 *
 *   [input]
 *   touch = inputtest:/run/rd-touch.sock
 *   touch_points = 5            the device's TouchCount: navigator.maxTouchPoints
 *
 * The socket is connected when the backend opens (and again after Xorg restarts). Xorg 21.1's inputtest
 * driver has two quirks: it accepts a connection only as the device is switched on (never again after
 * that one closes), and its read callback treats read() == 0 (EOF) as a no-op without removing the
 * client fd from epoll, which pins Xorg at 100% CPU until the device is switched off. So:
 *   - on clean close, the agent switches the device off and on BEFORE closing the socket, so Xorg tears
 *     down its client fd cleanly and re-arms the listening socket without ever seeing EOF;
 *   - on open / reconnect, if the driver doesn't answer (e.g. a previous agent crashed and left Xorg
 *     spinning on the dead fd), the agent switches the device off and on through XInput, stopping the
 *     spin and making the driver accept the new connection.
 * libXi is loaded for that alone (dlopen), so the agent doesn't depend on it otherwise.
 * It switches every direct-touch device: this is for an X server of the remote browser's own, whose
 * only one is the inputtest device (rd-xorg-*.conf).
 *
 * Wire format: the
 * driver's xf86-input-inputtest-protocol.h, version 1.1, repeated here so the agent builds without
 * the X server's headers (browser/test/touch_test.c checks the layout against the real one). */
#include <dlfcn.h>
#include <errno.h>
#include <poll.h>
#include <stdio.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/time.h>
#include <sys/un.h>
#include <time.h>
#include <unistd.h>

#include <X11/Xatom.h>
#if __has_include(<X11/extensions/XInput2.h>)
#include <X11/extensions/XInput2.h>
#define HAVE_XI2 1
#endif

#include "desk.h"
#include "touch_inputtest.h"
#include "x11.h"

#define MAX_FINGERS 10

static struct {
    char path[sizeof(((struct sockaddr_un *)0)->sun_path)];
    int points;
    int fd;
    int root_w, root_h;
    int sw, sh;      /* the screen's size when root_w, root_h were read: they are read again when it changes */
    uint32_t next_id;
    uint32_t tid[MAX_FINGERS]; /* the driver's touch id for each of the viewer's pointer ids */
    uint8_t on[MAX_FINGERS];
    double retry_at; /* after a failed connect: not before this (each try can take a second) */
} T = { .fd = -1 };

static double now_s(void)
{
    struct timespec t;
    clock_gettime(CLOCK_MONOTONIC, &t);
    return t.tv_sec + t.tv_nsec / 1e9;
}

static int answered(int ms)
{
    struct pollfd p = { T.fd, POLLIN, 0 };
    return poll(&p, 1, ms) > 0;
}

/* Switches the X server's direct-touch devices off and on (XI's "Device Enabled"). 0 when one was. */
static int rearm(void)
{
#ifdef HAVE_XI2
    static void *xi;
    static __typeof__(&XIQueryVersion) p_version;
    static __typeof__(&XIQueryDevice) p_query;
    static __typeof__(&XIFreeDeviceInfo) p_free;
    static __typeof__(&XIChangeProperty) p_change;
    if (!xi && (xi = dlopen("libXi.so.6", RTLD_NOW | RTLD_LOCAL))) {
        p_version = (__typeof__(p_version))dlsym(xi, "XIQueryVersion");
        p_query = (__typeof__(p_query))dlsym(xi, "XIQueryDevice");
        p_free = (__typeof__(p_free))dlsym(xi, "XIFreeDeviceInfo");
        p_change = (__typeof__(p_change))dlsym(xi, "XIChangeProperty");
    }
    if (!p_version || !p_query || !p_free || !p_change) {
        LOGW("touch: no libXi.so.6 to switch the touch device back on with");
        return -1;
    }
    Display *d = x11_open();
    if (!d)
        return -1;
    int maj = 2, min = 2, n = 0, done = 0;
    XIDeviceInfo *info = p_version(d, &maj, &min) == Success ? p_query(d, XIAllDevices, &n) : NULL;
    Atom enabled = XInternAtom(d, "Device Enabled", False);
    for (int i = 0; i < n; i++)
        for (int c = 0; c < info[i].num_classes; c++)
            if (info[i].use == XISlavePointer && info[i].classes[c]->type == XITouchClass &&
                ((XITouchClassInfo *)info[i].classes[c])->mode == XIDirectTouch) {
                unsigned char off = 0, on = 1;
                p_change(d, info[i].deviceid, enabled, XA_INTEGER, 8, PropModeReplace, &off, 1);
                XSync(d, False);
                p_change(d, info[i].deviceid, enabled, XA_INTEGER, 8, PropModeReplace, &on, 1);
                XSync(d, False);
                done++;
                break;
            }
    if (info)
        p_free(info);
    XCloseDisplay(d);
    return done ? 0 : -1;
#else
    return -1;
#endif
}

static void forget(void)
{
    if (T.fd >= 0)
        close(T.fd);
    T.fd = -1;
    memset(T.on, 0, sizeof T.on); /* a new X server has no touches in progress */
}

/* Tell inputtest to tear down our client fd before we close our end, avoiding Xorg's EOF spin bug. */
static void release(void)
{
    if (T.fd < 0)
        return;
    rearm();
    forget();
}

static int put(const void *m, size_t n)
{
    const uint8_t *p = m;
    while (n) {
        ssize_t w = send(T.fd, p, n, MSG_NOSIGNAL);
        if (w < 0 && errno == EINTR)
            continue;
        if (w <= 0) {
            LOGW("touch: %s: %s", T.path, w < 0 ? strerror(errno) : "closed");
            forget();
            return -1;
        }
        p += w;
        n -= (size_t)w;
    }
    return 0;
}

/* the device's 0..65535 spans the whole root window, whose size RandR can change (the remote browser's
 * desktop mode) */
static void root_size(void)
{
    Display *d = x11_open();
    if (d) {
        T.root_w = DisplayWidth(d, DefaultScreen(d));
        T.root_h = DisplayHeight(d, DefaultScreen(d));
        XCloseDisplay(d);
    }
}

static int connect_x(void)
{
    if (now_s() < T.retry_at)
        return -1;
    T.retry_at = now_s() + 2;
    struct sockaddr_un a = { .sun_family = AF_UNIX };
    snprintf(a.sun_path, sizeof a.sun_path, "%s", T.path);
    T.fd = socket(AF_UNIX, SOCK_STREAM | SOCK_CLOEXEC, 0);
    if (T.fd < 0 || connect(T.fd, (struct sockaddr *)&a, sizeof a) < 0) {
        LOGW("touch: connect %s: %s", T.path, strerror(errno));
        forget();
        return -1;
    }
    /* the agent thread must not hang on a stuck X server: a finger lost is better */
    struct timeval tv = { 0, 200000 };
    setsockopt(T.fd, SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof tv);
    setsockopt(T.fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof tv);
    it_client_version_t v = { { sizeof v, IT_EVENT_CLIENT_VERSION }, IT_VERSION_MAJOR, IT_VERSION_MINOR };
    it_server_version_t r;
    if (put(&v, sizeof v) < 0)
        return -1;
    if (!answered(200)) { /* waiting unaccepted (see the top): the device switched off and on takes it */
        LOGI("touch: %s didn't accept the connection; switching the touch device off and on", T.path);
        if (rearm() < 0 || !answered(1000)) {
            LOGW("touch: %s didn't answer as an inputtest device", T.path);
            forget();
            return -1;
        }
    }
    if (recv(T.fd, &r, sizeof r, MSG_WAITALL) != (ssize_t)sizeof r || r.header.type != IT_RESPONSE_SERVER_VERSION) {
        LOGW("touch: %s didn't answer as an inputtest device", T.path);
        forget();
        return -1;
    }
    root_size();
    LOGI("touch: inputtest %u.%u at %s, %d fingers, root %dx%d", r.major, r.minor, T.path, T.points, T.root_w,
         T.root_h);
    T.retry_at = 0;
    return 0;
}

static int send_touch(int i, uint32_t type, double rx, double ry)
{
    it_touch_t e;
    memset(&e, 0, sizeof e);
    e.header.length = sizeof e;
    e.header.type = IT_EVENT_TOUCH;
    e.touchid = T.tid[i];
    e.touch_type = type;
    e.valuators.mask[0] = 3; /* x and y */
    e.valuators.valuators[0] = rx * 65535.0;
    e.valuators.valuators[1] = ry * 65535.0;
    return put(&e, sizeof e);
}

int dsk_touch_open(const char *spec, int points, char *err, size_t cap)
{
    dsk_touch_reset();
    release();
    T.points = 0;
    if (!spec || !*spec)
        return 0;
    if (strncmp(spec, "inputtest:", 10) || !spec[10]) {
        snprintf(err, cap, "unknown touch backend (want inputtest:/path/to/socket)");
        return -1;
    }
    if (strlen(spec + 10) >= sizeof T.path) {
        snprintf(err, cap, "socket path too long");
        return -1;
    }
    snprintf(T.path, sizeof T.path, "%s", spec + 10);
    T.retry_at = 0;
    T.points = points < 1 ? 1 : points > MAX_FINGERS ? MAX_FINGERS : points;
    /* Connect eagerly so a restart after an unclean exit immediately rearms a spinning Xorg. */
    connect_x();
    T.retry_at = 0;
    return 0;
}

int dsk_touch_points(void) { return T.points; }

void dsk_touch(const dsk_screen_t *s, int id, int action, double nx, double ny)
{
    if (!T.points || id < 0 || id >= MAX_FINGERS)
        return;
    if (action != 0 && !T.on[id])
        return; /* a finger we never put down (or lost with the X server) */
    if (T.fd >= 0) {
        struct pollfd p = { T.fd, 0, 0 };
        if (poll(&p, 1, 0) > 0 && (p.revents & (POLLHUP | POLLERR)))
            forget();
    }
    if (T.fd < 0 && connect_x() < 0)
        return;
    if (s->w != T.sw || s->h != T.sh) {
        T.sw = s->w;
        T.sh = s->h;
        root_size();
    }
    int rw = T.root_w > 1 ? T.root_w : s->x + s->w, rh = T.root_h > 1 ? T.root_h : s->y + s->h;
    double rx = (s->x + nx * (s->w - 1)) / (rw - 1), ry = (s->y + ny * (s->h - 1)) / (rh - 1);
    if (action == 0) {
        if (T.on[id]) /* down again without an up: end the old touch first */
            send_touch(id, IT_TOUCH_END, rx, ry);
        if (T.fd < 0 && connect_x() < 0)
            return;
        T.tid[id] = ++T.next_id;
        if (send_touch(id, IT_TOUCH_BEGIN, rx, ry) == 0)
            T.on[id] = 1;
    } else if (action == 2) {
        send_touch(id, IT_TOUCH_UPDATE, rx, ry);
    } else { /* up, cancel */
        T.on[id] = 0;
        send_touch(id, IT_TOUCH_END, rx, ry);
    }
}

void dsk_touch_reset(void)
{
    for (int i = 0; i < MAX_FINGERS; i++)
        if (T.on[i] && T.fd >= 0) {
            T.on[i] = 0;
            it_touch_t e;
            memset(&e, 0, sizeof e); /* no valuators: the touch ends where it was */
            e.header.length = sizeof e;
            e.header.type = IT_EVENT_TOUCH;
            e.touchid = T.tid[i];
            e.touch_type = IT_TOUCH_END;
            put(&e, sizeof e);
        }
    memset(T.on, 0, sizeof T.on);
}
