#include "net.h"

#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#ifdef _WIN32
#include <iphlpapi.h>
#else
#include <ifaddrs.h>
#include <net/if.h>
#include <netinet/tcp.h>
#include <sys/un.h>
#endif

#include "rd.h"
#include "tunnel.h"

#define MAX_BACKLOG (4 * 1024 * 1024)

struct nsock {
    net_t *n;
    int id;          /* tunnel socket id (1..255) */
    int fd;          /* direct mode: real socket */
    int af, tunnel;
    ev_io io;
    nsock_t *next;
};

struct net {
    struct ev_loop *loop;
    net_cb_t cb;
    void *ud;
    int direct;
    int embed;        /* "embed": signaling by function call, no tunnel (desktop agents) */
    int lfd;          /* listening socket */
    ev_io lio;
    int cfd;          /* the agent's connection */
    ev_io rio, wio;
    rd_buf_t in, out;
    nsock_t *socks;
    uint8_t used[256];
    char iface[64];   /* "" = system default; otherwise pin direct UDP sockets & candidates */
};

/* ---------------- tunnel connection ---------------- */

static void conn_close(net_t *n, const char *why)
{
    if (n->cfd < 0)
        return;
    LOGI("tunnel: agent disconnected (%s)", why);
    ev_io_stop(n->loop, &n->rio);
    ev_io_stop(n->loop, &n->wio);
    rd_sock_close(n->cfd);
    n->cfd = -1;
    rd_buf_reset(&n->in);
    rd_buf_reset(&n->out);
    if (n->cb.on_link)
        n->cb.on_link(n->ud, 0);
}

static void flush(net_t *n)
{
    while (rd_buf_avail(&n->out)) {
        ssize_t w = send(n->cfd, (const char *)rd_buf_data(&n->out), rd_buf_avail(&n->out), MSG_NOSIGNAL);
        if (w < 0) {
            int e = rd_sock_error();
            if (rd_sock_again(e))
                break;
            conn_close(n, rd_sock_strerror(e));
            return;
        }
        rd_buf_consume(&n->out, (size_t)w);
    }
    if (rd_buf_avail(&n->out))
        ev_io_start(n->loop, &n->wio);
    else
        ev_io_stop(n->loop, &n->wio);
}

static int send_frame(net_t *n, uint8_t type, uint8_t id, const struct sockaddr_storage *a, const void *p, size_t len)
{
    if (n->cfd < 0)
        return -1;
    uint8_t af = 0, addr[16] = { 0 };
    uint16_t port = 0;
    if (a && a->ss_family == AF_INET) {
        af = 4;
        memcpy(addr, &((const struct sockaddr_in *)a)->sin_addr, 4);
        port = ntohs(((const struct sockaddr_in *)a)->sin_port);
    } else if (a && a->ss_family == AF_INET6) {
        af = 6;
        memcpy(addr, &((const struct sockaddr_in6 *)a)->sin6_addr, 16);
        port = ntohs(((const struct sockaddr_in6 *)a)->sin6_port);
    }
    if (rd_buf_avail(&n->out) > MAX_BACKLOG && type == TUN_UDP_SEND)
        return -1; /* drop media instead of growing latency */
    if (tun_build(&n->out, type, id, af, addr, port, p, len) < 0)
        return -1;
    flush(n);
    return 0;
}

static nsock_t *find_tunnel_sock(net_t *n, int id)
{
    for (nsock_t *s = n->socks; s; s = s->next)
        if (s->tunnel && s->id == id)
            return s;
    return NULL;
}

static void frame_addr(const tun_frame_t *f, struct sockaddr_storage *a)
{
    memset(a, 0, sizeof *a);
    if (f->af == 4) {
        struct sockaddr_in *s = (struct sockaddr_in *)a;
        s->sin_family = AF_INET;
        memcpy(&s->sin_addr, f->addr, 4);
        s->sin_port = htons(f->port);
    } else {
        struct sockaddr_in6 *s = (struct sockaddr_in6 *)a;
        s->sin6_family = AF_INET6;
        memcpy(&s->sin6_addr, f->addr, 16);
        s->sin6_port = htons(f->port);
    }
}

static void on_frame(net_t *n, const tun_frame_t *f)
{
    struct sockaddr_storage a;
    nsock_t *s;
    switch (f->type) {
    case TUN_UDP_RECV:
        if ((s = find_tunnel_sock(n, f->sock_id)) && f->af && n->cb.on_udp) {
            frame_addr(f, &a);
            n->cb.on_udp(n->ud, s, &a, f->payload, f->plen);
        }
        break;
    case TUN_UDP_BOUND:
        if ((s = find_tunnel_sock(n, f->sock_id)) && f->af && n->cb.on_bound) {
            frame_addr(f, &a);
            n->cb.on_bound(n->ud, s, &a);
        }
        break;
    case TUN_PING:
        send_frame(n, TUN_PONG, 0, NULL, NULL, 0);
        break;
    case TUN_CTRL:
        if (n->cb.on_ctrl)
            n->cb.on_ctrl(n->ud, f->payload, f->plen);
        break;
    default:
        break;
    }
}

static void on_conn_read(struct ev_loop *loop, ev_io *w, int revents)
{
    net_t *n = w->data;
    rd_buf_reserve(&n->in, 65536);
    ssize_t r = recv(n->cfd, (char *)n->in.p + n->in.len, n->in.cap - n->in.len, 0);
    if (r <= 0) {
        int e = rd_sock_error();
        if (r < 0 && rd_sock_again(e))
            return;
        conn_close(n, r == 0 ? "closed" : rd_sock_strerror(e));
        return;
    }
    n->in.len += (size_t)r;
    while (n->cfd >= 0) {
        tun_frame_t f;
        int c = tun_parse(rd_buf_data(&n->in), rd_buf_avail(&n->in), &f);
        if (c == 0)
            break;
        if (c < 0) {
            conn_close(n, "bad frame");
            return;
        }
        on_frame(n, &f);
        if (n->cfd < 0)
            return;
        rd_buf_consume(&n->in, (size_t)c);
    }
}

static void on_conn_write(struct ev_loop *loop, ev_io *w, int revents) { flush(w->data); }

static void reopen_tunnel_socks(net_t *n)
{
    for (nsock_t *s = n->socks; s; s = s->next) {
        if (!s->tunnel)
            continue;
        struct sockaddr_storage any;
        memset(&any, 0, sizeof any);
        any.ss_family = s->af;
        send_frame(n, TUN_UDP_OPEN, (uint8_t)s->id, &any, NULL, 0);
    }
}

static void on_accept(struct ev_loop *loop, ev_io *w, int revents)
{
    net_t *n = w->data;
    int fd = rd_sock_accept(n->lfd, NULL, NULL);
    if (fd < 0)
        return;
    if (n->cfd >= 0)
        conn_close(n, "replaced by a new connection");
    int one = 1;
    setsockopt(fd, IPPROTO_TCP, TCP_NODELAY, (const char *)&one, sizeof one); /* fails harmlessly on unix sockets */
    int sz = 1024 * 1024;
    setsockopt(fd, SOL_SOCKET, SO_SNDBUF, (const char *)&sz, sizeof sz);
    n->cfd = fd;
    ev_io_init(&n->rio, on_conn_read, fd, EV_READ);
    ev_io_init(&n->wio, on_conn_write, fd, EV_WRITE);
    n->rio.data = n->wio.data = n;
    ev_io_start(loop, &n->rio);
    LOGI("tunnel: agent connected");
    reopen_tunnel_socks(n);
    if (n->cb.on_link)
        n->cb.on_link(n->ud, 1);
}

static int listen_on(const char *spec)
{
    int fd = -1;
#ifdef _WIN32
    if (0) {
#else
    if (!strncmp(spec, "abstract:", 9)) {
        struct sockaddr_un sa = { .sun_family = AF_UNIX };
        size_t nl = strlen(spec + 9);
        if (nl + 1 > sizeof sa.sun_path)
            return -1;
        memcpy(sa.sun_path + 1, spec + 9, nl); /* leading NUL: Linux abstract namespace */
        fd = rd_socket(AF_UNIX, SOCK_STREAM, 0);
        if (fd < 0 || bind(fd, (struct sockaddr *)&sa, (socklen_t)(offsetof(struct sockaddr_un, sun_path) + 1 + nl)) < 0)
            goto fail;
#endif
    } else if (!strncmp(spec, "tcp:", 4)) {
        char host[128], port[16];
        struct addrinfo hints = { .ai_socktype = SOCK_STREAM, .ai_flags = AI_PASSIVE }, *ai;
        if (rd_split_hostport(spec + 4, host, sizeof host, port, sizeof port, "27183") < 0 ||
            getaddrinfo(host, port, &hints, &ai))
            return -1;
        fd = rd_socket(ai->ai_family, SOCK_STREAM, 0);
        int one = 1;
        setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, (const char *)&one, sizeof one);
        int r = fd < 0 ? -1 : bind(fd, ai->ai_addr, ai->ai_addrlen);
        freeaddrinfo(ai);
        if (r < 0)
            goto fail;
    } else {
        return -1;
    }
    if (listen(fd, 4) < 0)
        goto fail;
    return fd;
fail:
    LOGE("tunnel: cannot listen on %s: %s", spec, rd_sock_strerror(rd_sock_error()));
    if (fd >= 0)
        rd_sock_close(fd);
    return -1;
}

net_t *net_new(struct ev_loop *loop, const char *listen_spec, int direct, net_cb_t cb, void *ud)
{
    net_t *n = calloc(1, sizeof *n);
    n->loop = loop;
    n->cb = cb;
    n->ud = ud;
    n->direct = direct;
    n->cfd = -1;
    rd_net_init();
    if (!strcmp(listen_spec, "embed")) {
        n->embed = n->direct = 1; /* the embedder carries signaling; media uses this computer's sockets */
        n->lfd = -1;
        LOGI("tunnel: none (embedded signaling, direct UDP)");
        return n;
    }
    n->lfd = listen_on(listen_spec);
    if (n->lfd < 0) {
        free(n);
        return NULL;
    }
    ev_io_init(&n->lio, on_accept, n->lfd, EV_READ);
    n->lio.data = n;
    ev_io_start(loop, &n->lio);
    LOGI("tunnel: listening on %s", listen_spec);
    return n;
}

void net_set_direct(net_t *n, int direct) { n->direct = n->embed || direct; }
void net_set_iface(net_t *n, const char *iface)
{
    snprintf(n->iface, sizeof n->iface, "%s", iface ? iface : "");
    LOGI("net: interface = %s", n->iface[0] ? n->iface : "(default)");
}
int net_link_up(const net_t *n) { return n->embed || n->cfd >= 0; }
size_t net_backlog(const net_t *n) { return rd_buf_avail(&n->out); }

int net_ctrl_send(net_t *n, const char *json, size_t len)
{
    if (n->embed) {
        if (n->cb.on_ctrl_out)
            n->cb.on_ctrl_out(n->ud, json, len);
        return 0;
    }
    return send_frame(n, TUN_CTRL, 0, NULL, json, len);
}

void net_ctrl_input(net_t *n, const char *json, size_t len)
{
    if (n->cb.on_ctrl)
        n->cb.on_ctrl(n->ud, (const uint8_t *)json, len);
}

/* ---------------- UDP sockets ---------------- */

static void on_udp_read(struct ev_loop *loop, ev_io *w, int revents)
{
    nsock_t *s = w->data;
    uint8_t buf[2048];
    for (int i = 0; i < 64; i++) {
        struct sockaddr_storage from;
        socklen_t fl = sizeof from;
        ssize_t r = recvfrom(s->fd, (char *)buf, sizeof buf, 0, (struct sockaddr *)&from, &fl);
        if (r < 0)
            return;
        if (from.ss_family == AF_INET6 && IN6_IS_ADDR_V4MAPPED(&((struct sockaddr_in6 *)&from)->sin6_addr)) {
            struct sockaddr_in6 v6 = *(struct sockaddr_in6 *)&from;
            struct sockaddr_in *v4 = (struct sockaddr_in *)&from;
            memset(&from, 0, sizeof from);
            v4->sin_family = AF_INET;
            v4->sin_port = v6.sin6_port;
            memcpy(&v4->sin_addr, v6.sin6_addr.s6_addr + 12, 4);
        }
        if (s->n->cb.on_udp)
            s->n->cb.on_udp(s->n->ud, s, &from, buf, (size_t)r);
    }
}

/* Path B: host candidates are this device's own interface addresses. */
static void report_addr(nsock_t *s, const struct sockaddr *sa, int port)
{
    struct sockaddr_storage a;
    memset(&a, 0, sizeof a);
    if (sa->sa_family == AF_INET && s->af == AF_INET) {
        memcpy(&a, sa, sizeof(struct sockaddr_in));
        ((struct sockaddr_in *)&a)->sin_port = htons((uint16_t)port);
    } else if (sa->sa_family == AF_INET6 && s->af == AF_INET6) {
        const struct sockaddr_in6 *x = (const struct sockaddr_in6 *)sa;
        if (IN6_IS_ADDR_LINKLOCAL(&x->sin6_addr))
            return;
        memcpy(&a, x, sizeof *x);
        ((struct sockaddr_in6 *)&a)->sin6_port = htons((uint16_t)port);
    } else {
        return;
    }
    if (s->n->cb.on_bound)
        s->n->cb.on_bound(s->n->ud, s, &a);
}

#ifdef _WIN32
static int win_adapter_matches(const IP_ADAPTER_ADDRESSES *a, const char *iface)
{
    if (!iface || !*iface)
        return 1;
    if (a->AdapterName && _stricmp(a->AdapterName, iface) == 0)
        return 1;
    if (a->FriendlyName) {
        char fn[128];
        int n = WideCharToMultiByte(CP_UTF8, 0, a->FriendlyName, -1, fn, (int)sizeof fn, NULL, NULL);
        if (n > 0 && _stricmp(fn, iface) == 0)
            return 1;
    }
    return 0;
}
#endif

static int sa_to_ip(const struct sockaddr *sa, char *buf, size_t cap)
{
    if (sa->sa_family == AF_INET) {
        const struct sockaddr_in *x = (const struct sockaddr_in *)sa;
        return inet_ntop(AF_INET, &x->sin_addr, buf, (socklen_t)cap) != NULL;
    }
    if (sa->sa_family == AF_INET6) {
        const struct sockaddr_in6 *x = (const struct sockaddr_in6 *)sa;
        if (IN6_IS_ADDR_LINKLOCAL(&x->sin6_addr))
            return 0;
        return inet_ntop(AF_INET6, &x->sin6_addr, buf, (socklen_t)cap) != NULL;
    }
    return 0;
}

static void add_listed_if(net_if_t *out, int *cnt, int max, const char *name, const struct sockaddr *sa)
{
    char ip[64];
    if (!name || !*name || !sa || !sa_to_ip(sa, ip, sizeof ip))
        return;
    int is_v4 = sa->sa_family == AF_INET;
    for (int i = 0; i < *cnt; i++) {
        if (strcmp(out[i].name, name) == 0) {
            /* Prefer an IPv4 address for display if we only stored IPv6 so far. */
            if (is_v4 && strchr(out[i].addr, ':') != NULL) {
                snprintf(out[i].addr, sizeof out[i].addr, "%s", ip);
                snprintf(out[i].label, sizeof out[i].label, "%s (%s)", out[i].name, ip);
            }
            return;
        }
    }
    if (*cnt >= max)
        return;
    net_if_t *it = &out[(*cnt)++];
    memset(it, 0, sizeof *it);
    snprintf(it->name, sizeof it->name, "%s", name);
    snprintf(it->addr, sizeof it->addr, "%s", ip);
    snprintf(it->label, sizeof it->label, "%s (%s)", it->name, ip);
}

int net_list_ifs(net_if_t *out, int max)
{
    if (!out || max <= 0)
        return 0;
    int cnt = 0;
#ifdef _WIN32
    ULONG len = 16384;
    IP_ADAPTER_ADDRESSES *aa = NULL;
    for (int tries = 0; tries < 3; tries++) {
        aa = malloc(len);
        ULONG r = GetAdaptersAddresses(AF_UNSPEC,
                                       GAA_FLAG_SKIP_ANYCAST | GAA_FLAG_SKIP_MULTICAST | GAA_FLAG_SKIP_DNS_SERVER, NULL,
                                       aa, &len);
        if (r == NO_ERROR)
            break;
        free(aa);
        aa = NULL;
        if (r != ERROR_BUFFER_OVERFLOW)
            return 0;
    }
    for (IP_ADAPTER_ADDRESSES *i = aa; i; i = i->Next) {
        if (i->OperStatus != IfOperStatusUp || i->IfType == IF_TYPE_SOFTWARE_LOOPBACK)
            continue;
        char name[64] = "";
        if (i->FriendlyName)
            WideCharToMultiByte(CP_UTF8, 0, i->FriendlyName, -1, name, (int)sizeof name, NULL, NULL);
        if (!name[0] && i->AdapterName)
            snprintf(name, sizeof name, "%s", i->AdapterName);
        for (IP_ADAPTER_UNICAST_ADDRESS *u = i->FirstUnicastAddress; u; u = u->Next)
            add_listed_if(out, &cnt, max, name, u->Address.lpSockaddr);
    }
    free(aa);
#else
    struct ifaddrs *ifs, *i;
    if (getifaddrs(&ifs) < 0)
        return 0;
    for (i = ifs; i; i = i->ifa_next)
        if (i->ifa_addr && !(i->ifa_flags & IFF_LOOPBACK) && (i->ifa_flags & IFF_UP))
            add_listed_if(out, &cnt, max, i->ifa_name, i->ifa_addr);
    freeifaddrs(ifs);
#endif
    return cnt;
}

/* Pins a direct UDP socket to iface and fills bind_sa with its local address.
 * Returns 1 if bound to iface, 0 if iface was not found / had no address of family af. */
static int bind_udp_iface(int fd, int af, const char *iface, struct sockaddr_storage *bind_sa)
{
    memset(bind_sa, 0, sizeof *bind_sa);
    int found = 0;
#ifdef _WIN32
    ULONG len = 16384;
    IP_ADAPTER_ADDRESSES *aa = NULL;
    for (int tries = 0; tries < 3; tries++) {
        aa = malloc(len);
        ULONG r = GetAdaptersAddresses((ULONG)af,
                                       GAA_FLAG_SKIP_ANYCAST | GAA_FLAG_SKIP_MULTICAST | GAA_FLAG_SKIP_DNS_SERVER, NULL,
                                       aa, &len);
        if (r == NO_ERROR)
            break;
        free(aa);
        aa = NULL;
        if (r != ERROR_BUFFER_OVERFLOW)
            return 0;
    }
    for (IP_ADAPTER_ADDRESSES *i = aa; i && !found; i = i->Next) {
        if (i->OperStatus != IfOperStatusUp || i->IfType == IF_TYPE_SOFTWARE_LOOPBACK)
            continue;
        if (!win_adapter_matches(i, iface))
            continue;
        for (IP_ADAPTER_UNICAST_ADDRESS *u = i->FirstUnicastAddress; u; u = u->Next) {
            struct sockaddr *sa = u->Address.lpSockaddr;
            if (!sa || sa->sa_family != af)
                continue;
            if (af == AF_INET6 && IN6_IS_ADDR_LINKLOCAL(&((struct sockaddr_in6 *)sa)->sin6_addr))
                continue;
            memcpy(bind_sa, sa, af == AF_INET ? sizeof(struct sockaddr_in) : sizeof(struct sockaddr_in6));
            if (af == AF_INET) {
                DWORD idx = htonl(i->IfIndex);
                if (setsockopt(fd, IPPROTO_IP, IP_UNICAST_IF, (const char *)&idx, sizeof idx) < 0)
                    LOGW("net: IP_UNICAST_IF %s: %s", iface, rd_sock_strerror(rd_sock_error()));
            } else {
                DWORD idx = i->Ipv6IfIndex;
                if (setsockopt(fd, IPPROTO_IPV6, IPV6_UNICAST_IF, (const char *)&idx, sizeof idx) < 0)
                    LOGW("net: IPV6_UNICAST_IF %s: %s", iface, rd_sock_strerror(rd_sock_error()));
            }
            found = 1;
            break;
        }
    }
    free(aa);
#else
    struct ifaddrs *ifs, *i;
    if (getifaddrs(&ifs) < 0)
        return 0;
    for (i = ifs; i; i = i->ifa_next) {
        if (!i->ifa_addr || (i->ifa_flags & IFF_LOOPBACK) || !(i->ifa_flags & IFF_UP))
            continue;
        if (strcmp(i->ifa_name, iface) != 0 || i->ifa_addr->sa_family != af)
            continue;
        if (af == AF_INET6 && IN6_IS_ADDR_LINKLOCAL(&((struct sockaddr_in6 *)i->ifa_addr)->sin6_addr))
            continue;
        memcpy(bind_sa, i->ifa_addr, af == AF_INET ? sizeof(struct sockaddr_in) : sizeof(struct sockaddr_in6));
        found = 1;
        break;
    }
    freeifaddrs(ifs);
    if (found) {
#if defined(__APPLE__)
        unsigned int idx = if_nametoindex(iface);
        if (idx > 0) {
            int r = af == AF_INET ? setsockopt(fd, IPPROTO_IP, IP_BOUND_IF, &idx, sizeof idx)
                                  : setsockopt(fd, IPPROTO_IPV6, IPV6_BOUND_IF, &idx, sizeof idx);
            if (r < 0)
                LOGW("net: IP_BOUND_IF %s: %s", iface, strerror(errno));
        }
#elif defined(__linux__) && defined(SO_BINDTODEVICE)
        if (setsockopt(fd, SOL_SOCKET, SO_BINDTODEVICE, iface, (socklen_t)strlen(iface) + 1) < 0)
            LOGW("net: SO_BINDTODEVICE %s: %s (binding source IP only)", iface, strerror(errno));
#endif
    }
#endif
    return found;
}

static void report_local_addrs(nsock_t *s)
{
    struct sockaddr_storage me;
    socklen_t ml = sizeof me;
    if (getsockname(s->fd, (struct sockaddr *)&me, &ml) < 0)
        return;
    int port = me.ss_family == AF_INET ? ntohs(((struct sockaddr_in *)&me)->sin_port)
                                       : ntohs(((struct sockaddr_in6 *)&me)->sin6_port);
    const char *want = s->n->iface[0] ? s->n->iface : NULL;
    int reported = 0;
#ifdef _WIN32
    ULONG len = 16384;
    IP_ADAPTER_ADDRESSES *aa = NULL;
    for (int tries = 0; tries < 3; tries++) {
        aa = malloc(len);
        ULONG r = GetAdaptersAddresses((ULONG)s->af, GAA_FLAG_SKIP_ANYCAST | GAA_FLAG_SKIP_MULTICAST |
                                       GAA_FLAG_SKIP_DNS_SERVER, NULL, aa, &len);
        if (r == NO_ERROR)
            break;
        free(aa);
        aa = NULL;
        if (r != ERROR_BUFFER_OVERFLOW)
            return;
    }
    for (int pass = 0; pass < (want ? 2 : 1) && !reported; pass++) {
        for (IP_ADAPTER_ADDRESSES *i = aa; i; i = i->Next) {
            if (i->OperStatus != IfOperStatusUp || i->IfType == IF_TYPE_SOFTWARE_LOOPBACK)
                continue;
            if (pass == 0 && want && !win_adapter_matches(i, want))
                continue;
            for (IP_ADAPTER_UNICAST_ADDRESS *u = i->FirstUnicastAddress; u; u = u->Next) {
                report_addr(s, u->Address.lpSockaddr, port);
                reported = 1;
            }
        }
    }
    free(aa);
#else
    struct ifaddrs *ifs, *i;
    if (getifaddrs(&ifs) < 0)
        return;
    for (int pass = 0; pass < (want ? 2 : 1) && !reported; pass++) {
        for (i = ifs; i; i = i->ifa_next) {
            if (!i->ifa_addr || (i->ifa_flags & IFF_LOOPBACK) || !(i->ifa_flags & IFF_UP))
                continue;
            if (pass == 0 && want && strcmp(i->ifa_name, want) != 0)
                continue;
            if (i->ifa_addr->sa_family != s->af)
                continue;
            report_addr(s, i->ifa_addr, port);
            reported = 1;
        }
    }
    freeifaddrs(ifs);
#endif
}

nsock_t *net_udp_open(net_t *n, int af)
{
    nsock_t *s = calloc(1, sizeof *s);
    s->n = n;
    s->af = af;
    s->fd = -1;
    if (!n->direct) {
        int id = 0;
        for (int i = 1; i < 256 && !id; i++)
            if (!n->used[i])
                id = i;
        if (!id) {
            free(s);
            return NULL;
        }
        n->used[id] = 1;
        s->id = id;
        s->tunnel = 1;
        s->next = n->socks;
        n->socks = s;
        struct sockaddr_storage any;
        memset(&any, 0, sizeof any);
        any.ss_family = af;
        send_frame(n, TUN_UDP_OPEN, (uint8_t)id, &any, NULL, 0);
        return s;
    }
    s->fd = rd_socket(af, SOCK_DGRAM, 0);
    if (s->fd < 0) {
        free(s);
        return NULL;
    }
    int sz = 1024 * 1024;
    setsockopt(s->fd, SOL_SOCKET, SO_SNDBUF, (const char *)&sz, sizeof sz);
    setsockopt(s->fd, SOL_SOCKET, SO_RCVBUF, (const char *)&sz, sizeof sz);
    ev_io_init(&s->io, on_udp_read, s->fd, EV_READ);
    s->io.data = s;
    ev_io_start(n->loop, &s->io);
    struct sockaddr_storage any;
    memset(&any, 0, sizeof any);
    any.ss_family = af;
    socklen_t al = af == AF_INET ? sizeof(struct sockaddr_in) : sizeof(struct sockaddr_in6);
    if (n->iface[0]) {
        struct sockaddr_storage bound;
        if (bind_udp_iface(s->fd, af, n->iface, &bound)) {
            if (bind(s->fd, (struct sockaddr *)&bound, al) == 0) {
                char ip[64] = "";
                sa_to_ip((struct sockaddr *)&bound, ip, sizeof ip);
                LOGI("net: UDP bound to %s (%s)", n->iface, ip);
            } else {
                LOGW("net: bind(%s): %s; falling back to default", n->iface, rd_sock_strerror(rd_sock_error()));
                bind(s->fd, (struct sockaddr *)&any, al);
            }
        } else {
            LOGW("net: interface %s not available; falling back to default", n->iface);
            bind(s->fd, (struct sockaddr *)&any, al);
        }
    } else {
        bind(s->fd, (struct sockaddr *)&any, al);
    }
    s->next = n->socks;
    n->socks = s;
    return s;
}

void net_udp_report(nsock_t *s)
{
    if (!s->tunnel)
        report_local_addrs(s); /* tunnel sockets get UDP_BOUND frames from the agent instead */
}

int net_udp_send(nsock_t *s, const struct sockaddr_storage *to, const void *d, size_t len)
{
    if (s->tunnel)
        return send_frame(s->n, TUN_UDP_SEND, (uint8_t)s->id, to, d, len);
    socklen_t tl = to->ss_family == AF_INET ? sizeof(struct sockaddr_in) : sizeof(struct sockaddr_in6);
    return sendto(s->fd, (const char *)d, len, MSG_DONTWAIT, (const struct sockaddr *)to, tl) < 0 ? -1 : 0;
}

void net_udp_close(nsock_t *s)
{
    if (!s)
        return;
    net_t *n = s->n;
    for (nsock_t **pp = &n->socks; *pp; pp = &(*pp)->next) {
        if (*pp == s) {
            *pp = s->next;
            break;
        }
    }
    if (s->tunnel) {
        send_frame(n, TUN_UDP_CLOSE, (uint8_t)s->id, NULL, NULL, 0);
        n->used[s->id] = 0;
    } else {
        ev_io_stop(n->loop, &s->io);
        rd_sock_close(s->fd);
    }
    free(s);
}

int net_udp_is_tunnel(const nsock_t *s) { return s->tunnel; }
