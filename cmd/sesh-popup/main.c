#define _POSIX_C_SOURCE 200809L
#define _DARWIN_C_SOURCE 1

#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h>
#include <sys/socket.h>
#include <sys/types.h>
#include <sys/un.h>
#include <time.h>
#include <unistd.h>

extern char **environ;

#ifndef SESH_BUILD_ID
#define SESH_BUILD_ID ""
#endif

enum {
    IPC_MAGIC = 0x53455348U,
    IPC_VERSION = 2U,
    FRAME_HELLO = 1,
    FRAME_RESIZE = 2,
    FRAME_FALLBACK = 3,
    FRAME_READY = 4,
    FRAME_EXIT = 5,
    FRAME_EXEC = 6,
    FRAME_HEADER_SIZE = 5,
    MAX_FRAME_PAYLOAD = 256 * 1024,
    CONNECT_TIMEOUT_MS = 25,
    READY_TIMEOUT_MS = 500,
    MAX_ENV_COUNT = 64,
    MAX_EXEC_STRINGS = 512,
};

static int g_winch_write_fd = -1;
static volatile sig_atomic_t g_terminated = 0;

static void on_winch(int sig) {
    (void)sig;
    if (g_winch_write_fd >= 0) {
        char b = 1;
        ssize_t ignored = write(g_winch_write_fd, &b, 1);
        (void)ignored;
    }
}

static void on_term(int sig) {
    (void)sig;
    g_terminated = 1;
}

static void put_u16(uint8_t *dst, uint16_t v) {
    dst[0] = (uint8_t)(v >> 8);
    dst[1] = (uint8_t)(v & 0xffU);
}

static void put_u32(uint8_t *dst, uint32_t v) {
    dst[0] = (uint8_t)(v >> 24);
    dst[1] = (uint8_t)((v >> 16) & 0xffU);
    dst[2] = (uint8_t)((v >> 8) & 0xffU);
    dst[3] = (uint8_t)(v & 0xffU);
}

static void put_u64(uint8_t *dst, uint64_t v) {
    put_u32(dst, (uint32_t)(v >> 32));
    put_u32(dst + 4, (uint32_t)(v & 0xffffffffU));
}

static uint64_t now_unix_nano(void) {
    struct timespec ts;
    if (clock_gettime(CLOCK_REALTIME, &ts) != 0 || ts.tv_sec < 0 || ts.tv_nsec < 0) {
        return 0;
    }
    return (uint64_t)ts.tv_sec * 1000000000ULL + (uint64_t)ts.tv_nsec;
}

static uint16_t get_u16(const uint8_t *src) {
    return (uint16_t)(((uint16_t)src[0] << 8) | (uint16_t)src[1]);
}

static uint32_t get_u32(const uint8_t *src) {
    return ((uint32_t)src[0] << 24) |
           ((uint32_t)src[1] << 16) |
           ((uint32_t)src[2] << 8) |
           (uint32_t)src[3];
}

static int write_all(int fd, const uint8_t *buf, size_t len) {
    size_t off = 0;
    while (off < len) {
#ifdef MSG_NOSIGNAL
        ssize_t n = send(fd, buf + off, len - off, MSG_NOSIGNAL);
#else
        ssize_t n = write(fd, buf + off, len - off);
#endif
        if (n < 0) {
            if (errno == EINTR) {
                continue;
            }
            return -1;
        }
        if (n == 0) {
            return -1;
        }
        off += (size_t)n;
    }
    return 0;
}

static int read_all(int fd, uint8_t *buf, size_t len, int timeout_ms) {
    size_t off = 0;
    while (off < len) {
        if (timeout_ms >= 0) {
            struct pollfd pfd;
            pfd.fd = fd;
            pfd.events = POLLIN;
            pfd.revents = 0;
            int rc = poll(&pfd, 1, timeout_ms);
            if (rc < 0) {
                if (errno == EINTR) {
                    if (g_terminated) {
                        return -1;
                    }
                    continue;
                }
                return -1;
            }
            if (rc == 0) {
                return -1;
            }
        }
        ssize_t n = read(fd, buf + off, len - off);
        if (n < 0) {
            if (errno == EINTR) {
                if (g_terminated) {
                    return -1;
                }
                continue;
            }
            return -1;
        }
        if (n == 0) {
            return -1;
        }
        off += (size_t)n;
    }
    return 0;
}

static void exec_fallback(const char *fallback, char **sub_argv, int sub_argc) {
    const char *prog = (fallback != NULL && fallback[0] != '\0') ? fallback : "sesh";
    char **args = calloc((size_t)sub_argc + 2, sizeof(char *));
    if (args == NULL) {
        _exit(127);
    }
    args[0] = (char *)prog;
    for (int i = 0; i < sub_argc; i++) {
        args[i + 1] = sub_argv[i];
    }
    args[sub_argc + 1] = NULL;

    if (strchr(prog, '/') != NULL) {
        execv(prog, args);
    } else {
        execvp(prog, args);
    }
    _exit(127);
}

static int connect_ipc(const char *path) {
    if (path == NULL || path[0] == '\0') {
        return -1;
    }

    struct sockaddr_un addr;
    memset(&addr, 0, sizeof(addr));
    size_t path_len = strlen(path);
    if (path_len >= sizeof(addr.sun_path)) {
        return -1;
    }
    addr.sun_family = AF_UNIX;
    memcpy(addr.sun_path, path, path_len + 1);

    int fd = socket(AF_UNIX, SOCK_STREAM, 0);
    if (fd < 0) {
        return -1;
    }

    int flags = fcntl(fd, F_GETFL, 0);
    if (flags < 0 || fcntl(fd, F_SETFL, flags | O_NONBLOCK) < 0) {
        close(fd);
        return -1;
    }
    (void)fcntl(fd, F_SETFD, FD_CLOEXEC);
#ifdef SO_NOSIGPIPE
    int one = 1;
    (void)setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &one, sizeof(one));
#endif

    int rc = connect(fd, (struct sockaddr *)&addr, sizeof(addr));
    if (rc < 0) {
        if (errno != EINPROGRESS) {
            close(fd);
            return -1;
        }
        struct pollfd pfd;
        pfd.fd = fd;
        pfd.events = POLLOUT;
        pfd.revents = 0;
        do {
            rc = poll(&pfd, 1, CONNECT_TIMEOUT_MS);
        } while (rc < 0 && errno == EINTR);
        if (rc <= 0) {
            close(fd);
            return -1;
        }
        int so_err = 0;
        socklen_t so_len = sizeof(so_err);
        if (getsockopt(fd, SOL_SOCKET, SO_ERROR, &so_err, &so_len) < 0 || so_err != 0) {
            close(fd);
            return -1;
        }
    }

    if (fcntl(fd, F_SETFL, flags) < 0) {
        close(fd);
        return -1;
    }
    return fd;
}

static int env_wanted(const char *entry) {
    static const char *const prefixes[] = {
        "TERM=", "COLORTERM=", "NO_COLOR=", "COLORFGBG=",
        "SESH_TMUX_CLIENT=", "TMUX=", "TMUX_PANE=", "TMUX_POPUP=",
        "SESH_OUTER_SOCKET=", "SESH_OUTER_CLIENT=", "SESH_OUTER_SESSION=",
        "SESH_OUTER_WINDOW=", "SESH_OUTER_PANE=", "SESH_OUTER_DIR=",
        "SESH_OUTER_TERM=", "SESH_OUTER_TASK=",
        "HOME=", "XDG_CONFIG_HOME=", "XDG_STATE_HOME=", "XDG_DATA_HOME=",
        "XDG_CACHE_HOME=", "XDG_RUNTIME_DIR=", "PAGER=", "EDITOR=", "VISUAL=", "SHELL=",
    };
    for (size_t i = 0; i < sizeof(prefixes) / sizeof(prefixes[0]); i++) {
        size_t plen = strlen(prefixes[i]);
        if (strncmp(entry, prefixes[i], plen) == 0) {
            return 1;
        }
    }
    return 0;
}

static void get_term_size(uint16_t *w, uint16_t *h) {
    struct winsize ws;
    memset(&ws, 0, sizeof(ws));
    if (ioctl(STDOUT_FILENO, TIOCGWINSZ, &ws) == 0 && ws.ws_col > 0 && ws.ws_row > 0) {
        *w = ws.ws_col;
        *h = ws.ws_row;
        return;
    }
    if (ioctl(STDIN_FILENO, TIOCGWINSZ, &ws) == 0 && ws.ws_col > 0 && ws.ws_row > 0) {
        *w = ws.ws_col;
        *h = ws.ws_row;
        return;
    }
    *w = 0;
    *h = 0;
}

static int send_hello(int sock, char **sub_argv, int sub_argc, uint64_t launched_at) {
    const char *envs[MAX_ENV_COUNT];
    int envc = 0;
    char cwd_buf[4096];
    char cwd_env[4096 + 16];
    if (getcwd(cwd_buf, sizeof(cwd_buf)) != NULL) {
        int n = snprintf(cwd_env, sizeof(cwd_env), "SESH_POPUP_CWD=%s", cwd_buf);
        if (n > 0 && (size_t)n < sizeof(cwd_env) && envc < MAX_ENV_COUNT) {
            envs[envc++] = cwd_env;
        }
    }
    char tty_buf[256];
    char tty_env[256 + 16];
    int needs_tty = sub_argc >= 2 &&
                    strcmp(sub_argv[0], "task") == 0 &&
                    strcmp(sub_argv[1], "popup-exec") == 0;
    if (needs_tty &&
        (ttyname_r(STDIN_FILENO, tty_buf, sizeof(tty_buf)) == 0 ||
         ttyname_r(STDOUT_FILENO, tty_buf, sizeof(tty_buf)) == 0)) {
        int n = snprintf(tty_env, sizeof(tty_env), "SESH_POPUP_TTY=%s", tty_buf);
        if (n > 0 && (size_t)n < sizeof(tty_env) && envc < MAX_ENV_COUNT) {
            envs[envc++] = tty_env;
        }
    }
    if (environ != NULL) {
        for (char **e = environ; *e != NULL && envc < MAX_ENV_COUNT; e++) {
            if (env_wanted(*e)) {
                envs[envc++] = *e;
            }
        }
    }

    const char *build_id = SESH_BUILD_ID;
    size_t build_len = strlen(build_id);

    size_t payload_len = 20 + 2 + 4 + build_len;
    for (int i = 0; i < sub_argc; i++) {
        payload_len += 4 + strlen(sub_argv[i]);
    }
    for (int i = 0; i < envc; i++) {
        payload_len += 4 + strlen(envs[i]);
    }
    if (payload_len > MAX_FRAME_PAYLOAD) {
        return -1;
    }

    size_t frame_len = FRAME_HEADER_SIZE + payload_len;
    uint8_t *frame = malloc(frame_len);
    if (frame == NULL) {
        return -1;
    }

    uint16_t width = 0;
    uint16_t height = 0;
    get_term_size(&width, &height);

    uint8_t *p = frame;
    *p++ = FRAME_HELLO;
    put_u32(p, (uint32_t)payload_len);
    p += 4;
    put_u32(p, IPC_MAGIC);
    p += 4;
    put_u16(p, IPC_VERSION);
    p += 2;
    put_u16(p, width);
    p += 2;
    put_u16(p, height);
    p += 2;
    put_u64(p, launched_at);
    p += 8;
    put_u16(p, (uint16_t)sub_argc);
    p += 2;

    for (int i = 0; i < sub_argc; i++) {
        size_t slen = strlen(sub_argv[i]);
        put_u32(p, (uint32_t)slen);
        p += 4;
        memcpy(p, sub_argv[i], slen);
        p += slen;
    }

    put_u16(p, (uint16_t)envc);
    p += 2;
    for (int i = 0; i < envc; i++) {
        size_t slen = strlen(envs[i]);
        put_u32(p, (uint32_t)slen);
        p += 4;
        memcpy(p, envs[i], slen);
        p += slen;
    }

    put_u32(p, (uint32_t)build_len);
    p += 4;
    if (build_len > 0) {
        memcpy(p, build_id, build_len);
    }

    struct iovec iov;
    iov.iov_base = frame;
    iov.iov_len = frame_len;

    union {
        char buf[CMSG_SPACE(sizeof(int) * 2)];
        struct cmsghdr align;
    } cmsg_u;
    memset(&cmsg_u, 0, sizeof(cmsg_u));

    struct msghdr msg;
    memset(&msg, 0, sizeof(msg));
    msg.msg_iov = &iov;
    msg.msg_iovlen = 1;
    msg.msg_control = cmsg_u.buf;
    msg.msg_controllen = sizeof(cmsg_u.buf);

    struct cmsghdr *cmsg = CMSG_FIRSTHDR(&msg);
    cmsg->cmsg_level = SOL_SOCKET;
    cmsg->cmsg_type = SCM_RIGHTS;
    cmsg->cmsg_len = CMSG_LEN(sizeof(int) * 2);

    int fds[2] = { STDIN_FILENO, STDOUT_FILENO };
    memcpy(CMSG_DATA(cmsg), fds, sizeof(fds));

    ssize_t sent = -1;
    do {
#ifdef MSG_NOSIGNAL
        sent = sendmsg(sock, &msg, MSG_NOSIGNAL);
#else
        sent = sendmsg(sock, &msg, 0);
#endif
    } while (sent < 0 && errno == EINTR);

    int rc = 0;
    if (sent <= 0) {
        rc = -1;
    } else if ((size_t)sent < frame_len) {
        rc = write_all(sock, frame + sent, frame_len - (size_t)sent);
    }

    free(frame);
    return rc;
}

static int read_exec_strings(
    const uint8_t *payload,
    size_t plen,
    size_t *off,
    size_t count,
    char **out
) {
    for (size_t i = 0; i < count; i++) {
        if (*off + 4 > plen) {
            return -1;
        }
        uint32_t slen = get_u32(payload + *off);
        *off += 4;
        if (slen > plen - *off) {
            return -1;
        }
        char *copy = malloc((size_t)slen + 1);
        if (copy == NULL) {
            return -1;
        }
        if (slen > 0) {
            memcpy(copy, payload + *off, slen);
        }
        copy[slen] = '\0';
        *off += slen;
        out[i] = copy;
    }
    return 0;
}

static void free_string_array(char **items, size_t count) {
    if (items == NULL) {
        return;
    }
    for (size_t i = 0; i < count; i++) {
        free(items[i]);
    }
    free(items);
}

static int handle_exec_frame(int sock, uint32_t plen) {
    if (plen < 4 || plen > MAX_FRAME_PAYLOAD) {
        return -1;
    }
    uint8_t *payload = malloc(plen);
    if (payload == NULL) {
        return -1;
    }
    if (read_all(sock, payload, plen, READY_TIMEOUT_MS) < 0) {
        free(payload);
        return -1;
    }

    size_t off = 0;
    size_t argc = get_u16(payload + off);
    off += 2;
    if (argc == 0 || argc > MAX_EXEC_STRINGS) {
        free(payload);
        return -1;
    }

    char **exec_argv = calloc(argc + 1, sizeof(char *));
    if (exec_argv == NULL) {
        free(payload);
        return -1;
    }
    if (read_exec_strings(payload, plen, &off, argc, exec_argv) < 0 || exec_argv[0][0] == '\0') {
        free_string_array(exec_argv, argc);
        free(payload);
        return -1;
    }
    exec_argv[argc] = NULL;

    if (off + 2 > plen) {
        free_string_array(exec_argv, argc);
        free(payload);
        return -1;
    }
    size_t envc = get_u16(payload + off);
    off += 2;
    if (envc > MAX_EXEC_STRINGS) {
        free_string_array(exec_argv, argc);
        free(payload);
        return -1;
    }

    char **exec_env = envc > 0 ? calloc(envc, sizeof(char *)) : NULL;
    if (envc > 0 && exec_env == NULL) {
        free_string_array(exec_argv, argc);
        free(payload);
        return -1;
    }
    if (read_exec_strings(payload, plen, &off, envc, exec_env) < 0 || off != plen) {
        free_string_array(exec_env, envc);
        free_string_array(exec_argv, argc);
        free(payload);
        return -1;
    }

    free(payload);
    close(sock);

    for (size_t i = 0; i < envc; i++) {
        char *eq = strchr(exec_env[i], '=');
        if (eq == NULL) {
            if (exec_env[i][0] != '\0') {
                (void)unsetenv(exec_env[i]);
            }
        } else {
            *eq = '\0';
            if (exec_env[i][0] != '\0') {
                (void)setenv(exec_env[i], eq + 1, 1);
            }
        }
    }
    free_string_array(exec_env, envc);

    if (strchr(exec_argv[0], '/') != NULL) {
        execv(exec_argv[0], exec_argv);
    } else {
        execvp(exec_argv[0], exec_argv);
    }
    free_string_array(exec_argv, argc);
    return -1;
}

static int send_resize(int sock) {
    uint16_t width = 0;
    uint16_t height = 0;
    get_term_size(&width, &height);
    if (width == 0 || height == 0) {
        return 0;
    }

    uint8_t frame[FRAME_HEADER_SIZE + 4];
    frame[0] = FRAME_RESIZE;
    put_u32(frame + 1, 4);
    put_u16(frame + FRAME_HEADER_SIZE, width);
    put_u16(frame + FRAME_HEADER_SIZE + 2, height);
    return write_all(sock, frame, sizeof(frame));
}

int main(int argc, char **argv) {
    uint64_t launched_at = now_unix_nano();
    const char *ipc_socket = NULL;
    const char *fallback = NULL;
    int sep = -1;

    for (int i = 1; i < argc; i++) {
        if (strcmp(argv[i], "--") == 0) {
            sep = i + 1;
            break;
        }
        if (strcmp(argv[i], "--ipc-socket") == 0 && i + 1 < argc) {
            ipc_socket = argv[++i];
            continue;
        }
        if (strcmp(argv[i], "--fallback") == 0 && i + 1 < argc) {
            fallback = argv[++i];
            continue;
        }
    }

    if (sep < 0 || sep >= argc) {
        return 2;
    }

    char **sub_argv = &argv[sep];
    int sub_argc = argc - sep;

    int sock = connect_ipc(ipc_socket);
    if (sock < 0) {
        exec_fallback(fallback, sub_argv, sub_argc);
    }

    if (send_hello(sock, sub_argv, sub_argc, launched_at) < 0) {
        close(sock);
        exec_fallback(fallback, sub_argv, sub_argc);
    }

    uint8_t hdr[FRAME_HEADER_SIZE];
    if (read_all(sock, hdr, sizeof(hdr), READY_TIMEOUT_MS) < 0) {
        close(sock);
        exec_fallback(fallback, sub_argv, sub_argc);
    }

    uint8_t kind = hdr[0];
    uint32_t plen = get_u32(hdr + 1);
    if (kind == FRAME_FALLBACK) {
        close(sock);
        exec_fallback(fallback, sub_argv, sub_argc);
    }
    if (kind == FRAME_EXEC) {
        (void)handle_exec_frame(sock, plen);
        exec_fallback(fallback, sub_argv, sub_argc);
    }
    if (kind == FRAME_EXIT && plen == 1) {
        uint8_t code = 0;
        (void)read_all(sock, &code, 1, READY_TIMEOUT_MS);
        close(sock);
        return (int)code;
    }
    if (kind != FRAME_READY || plen != 0) {
        close(sock);
        exec_fallback(fallback, sub_argv, sub_argc);
    }

    int winch_pipe[2] = { -1, -1 };
    if (pipe(winch_pipe) == 0) {
        int rflags = fcntl(winch_pipe[0], F_GETFL, 0);
        int wflags = fcntl(winch_pipe[1], F_GETFL, 0);
        if (rflags >= 0) {
            (void)fcntl(winch_pipe[0], F_SETFL, rflags | O_NONBLOCK);
        }
        if (wflags >= 0) {
            (void)fcntl(winch_pipe[1], F_SETFL, wflags | O_NONBLOCK);
        }
        (void)fcntl(winch_pipe[0], F_SETFD, FD_CLOEXEC);
        (void)fcntl(winch_pipe[1], F_SETFD, FD_CLOEXEC);
        g_winch_write_fd = winch_pipe[1];
    }

    struct sigaction sa_winch;
    memset(&sa_winch, 0, sizeof(sa_winch));
    sa_winch.sa_handler = on_winch;
    (void)sigaction(SIGWINCH, &sa_winch, NULL);

    struct sigaction sa_term;
    memset(&sa_term, 0, sizeof(sa_term));
    sa_term.sa_handler = on_term;
    (void)sigaction(SIGHUP, &sa_term, NULL);
    (void)sigaction(SIGTERM, &sa_term, NULL);
    (void)sigaction(SIGPIPE, &(struct sigaction){ .sa_handler = SIG_IGN }, NULL);

    int exit_code = 0;
    while (!g_terminated) {
        struct pollfd pfds[2];
        pfds[0].fd = sock;
        pfds[0].events = POLLIN;
        pfds[0].revents = 0;
        nfds_t nfds = 1;

        if (winch_pipe[0] >= 0) {
            pfds[1].fd = winch_pipe[0];
            pfds[1].events = POLLIN;
            pfds[1].revents = 0;
            nfds = 2;
        }

        int rc = poll(pfds, nfds, -1);
        if (rc < 0) {
            if (errno == EINTR) {
                continue;
            }
            break;
        }

        if (nfds == 2 && (pfds[1].revents & POLLIN) != 0) {
            char drain[64];
            while (read(winch_pipe[0], drain, sizeof(drain)) > 0) {
            }
            if (send_resize(sock) < 0) {
                break;
            }
        }

        if ((pfds[0].revents & (POLLIN | POLLHUP | POLLERR)) != 0) {
            if (read_all(sock, hdr, sizeof(hdr), -1) < 0) {
                break;
            }
            kind = hdr[0];
            plen = get_u32(hdr + 1);
            if (kind == FRAME_EXEC) {
        (void)handle_exec_frame(sock, plen);
        exec_fallback(fallback, sub_argv, sub_argc);
    }
    if (kind == FRAME_EXIT && plen == 1) {
                uint8_t code = 0;
                if (read_all(sock, &code, 1, -1) == 0) {
                    exit_code = (int)code;
                }
                break;
            }
            if (plen > MAX_FRAME_PAYLOAD) {
                break;
            }
            uint8_t skip[256];
            uint32_t left = plen;
            while (left > 0) {
                size_t chunk = left < sizeof(skip) ? (size_t)left : sizeof(skip);
                if (read_all(sock, skip, chunk, -1) < 0) {
                    left = 1;
                    break;
                }
                left -= (uint32_t)chunk;
            }
            if (left > 0) {
                break;
            }
        }
    }

    if (winch_pipe[0] >= 0) {
        close(winch_pipe[0]);
    }
    if (winch_pipe[1] >= 0) {
        close(winch_pipe[1]);
    }
    close(sock);
    return exit_code;
}
