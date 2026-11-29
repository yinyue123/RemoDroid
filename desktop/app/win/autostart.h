/* Start RemoDroid when the user signs in on Windows:
 *   - HKCU\Software\Microsoft\Windows\CurrentVersion\Run\RemoDroid  (no admin needed)
 *   - HKCU\Software\Microsoft\Windows\CurrentVersion\Explorer\StartupApproved\Run\RemoDroid
 *     (Windows "Startup apps" / Task Manager -> Startup switch: low bit of byte 0 = disabled)
 *   - HKCU\Software\RemoDroid\StartAtLogin  (DWORD 1/0: explicit choice kept across updates) */
#pragma once
#include <stddef.h>
#include <wchar.h>

#define RD_AUTOSTART_PATH_MAX 1024

typedef struct {
    int registered;     /* Run value exists */
    int current;        /* Run value launches this running executable */
    int target_missing; /* !current && target is non-empty and not on disk */
    int blocked;        /* switched off in Windows Startup apps */
    wchar_t target[RD_AUTOSTART_PATH_MAX];
} rd_autostart_t;

static inline int rd_autostart_on(const rd_autostart_t *st)
{
    return st && st->registered && st->current && !st->blocked;
}

/* Pure helpers (exposed for unit tests). */
void rd_autostart_cmd_exe(const wchar_t *cmd, wchar_t *out, size_t cap);
int rd_autostart_same_path(const wchar_t *a, const wchar_t *b);
int rd_autostart_approval_disabled(const unsigned char *b, size_t len);

/* Explains why a registered entry will not start this RemoDroid; returns 1 when there is a problem,
 * 0 when it is either working or plainly off (writing L"" to buf). */
int rd_autostart_problem(const rd_autostart_t *st, wchar_t *buf, size_t cap);

#ifdef _WIN32
/* Reads the Run value and Explorer's Startup apps switch. Returns 0 on success, -1 on registry error. */
int rd_autostart_get(rd_autostart_t *out, wchar_t *err, size_t err_cap);

/* Turns start at login on (pointing at this executable and clearing a Startup-apps "off" switch)
 * or off (removing the Run value), records the preference for updates, and verifies by reading back.
 * Returns 0 on success, -1 on error (with a user-facing reason in err). */
int rd_autostart_set(int on, wchar_t *err, size_t err_cap);
#endif
