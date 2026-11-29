/* Start RemoDroid at Windows sign-in (autostart.h). */
#ifndef UNICODE
#define UNICODE
#endif
#ifdef _WIN32
#define WIN32_LEAN_AND_MEAN
#include <windows.h>
#endif

#include <stdio.h>
#include <string.h>
#include <wctype.h>

#include "autostart.h"

/* ---------------- pure helpers (also tested on non-Windows hosts) ---------------- */

static void copy_n(wchar_t *out, size_t cap, const wchar_t *src, size_t n)
{
    if (!out || cap == 0)
        return;
    if (n >= cap)
        n = cap - 1;
    wmemcpy(out, src, n);
    out[n] = 0;
}

static const wchar_t *find_exe_ci(const wchar_t *s, size_t len)
{
    if (len < 4)
        return NULL;
    for (size_t i = 0; i + 4 <= len; i++) {
        if (s[i] == L'.' && towlower(s[i + 1]) == L'e' && towlower(s[i + 2]) == L'x' && towlower(s[i + 3]) == L'e')
            return s + i;
    }
    return NULL;
}

void rd_autostart_cmd_exe(const wchar_t *cmd, wchar_t *out, size_t cap)
{
    if (!out || cap == 0)
        return;
    out[0] = 0;
    if (!cmd)
        return;
    while (*cmd && iswspace(*cmd))
        cmd++;
    size_t len = wcslen(cmd);
    while (len > 0 && iswspace(cmd[len - 1]))
        len--;
    if (len == 0)
        return;
    if (cmd[0] == L'"') {
        const wchar_t *p = cmd + 1;
        const wchar_t *end = cmd + len;
        const wchar_t *q = wmemchr(p, L'"', (size_t)(end - p));
        copy_n(out, cap, p, (size_t)((q ? q : end) - p));
        return;
    }
    const wchar_t *exe = find_exe_ci(cmd, len);
    if (exe) {
        copy_n(out, cap, cmd, (size_t)(exe - cmd + 4));
        return;
    }
    for (size_t i = 0; i < len; i++) {
        if (cmd[i] == L' ') {
            copy_n(out, cap, cmd, i);
            return;
        }
    }
    copy_n(out, cap, cmd, len);
}

static size_t norm_path(const wchar_t *in, wchar_t *out, size_t cap)
{
    if (!in || !out || cap == 0)
        return 0;
    while (*in && iswspace(*in))
        in++;
    size_t len = wcslen(in);
    while (len > 0 && iswspace(in[len - 1]))
        len--;
    size_t o = 0;
    size_t i = 0;
    /* Keep the leading \\ of a UNC path. */
    if (len >= 2 && (in[0] == L'\\' || in[0] == L'/') && (in[1] == L'\\' || in[1] == L'/')) {
        if (o + 2 < cap) {
            out[o++] = L'\\';
            out[o++] = L'\\';
        }
        i = 2;
        while (i < len && (in[i] == L'\\' || in[i] == L'/'))
            i++;
    }
    for (; i < len && o + 1 < cap; i++) {
        wchar_t c = (in[i] == L'/') ? L'\\' : in[i];
        if (c == L'\\' && o > 0 && out[o - 1] == L'\\')
            continue;
        out[o++] = (wchar_t)towlower(c);
    }
    while (o > 0 && out[o - 1] == L'\\')
        o--;
    out[o] = 0;
    return o;
}

int rd_autostart_same_path(const wchar_t *a, const wchar_t *b)
{
    wchar_t na[RD_AUTOSTART_PATH_MAX], nb[RD_AUTOSTART_PATH_MAX];
    size_t la = norm_path(a, na, RD_AUTOSTART_PATH_MAX);
    size_t lb = norm_path(b, nb, RD_AUTOSTART_PATH_MAX);
    return la > 0 && la == lb && wmemcmp(na, nb, la) == 0;
}

int rd_autostart_approval_disabled(const unsigned char *b, size_t len)
{
    return b != NULL && len > 0 && (b[0] & 1) == 1;
}

int rd_autostart_problem(const rd_autostart_t *st, wchar_t *buf, size_t cap)
{
    if (buf && cap > 0)
        buf[0] = 0;
    if (!st || !st->registered)
        return 0;
    if (st->blocked) {
        if (buf && cap > 0)
            swprintf(buf, cap, L"switched off in Windows Startup apps");
        return 1;
    }
    if (!st->current && st->target_missing) {
        if (buf && cap > 0)
            swprintf(buf, cap, L"points to a program that no longer exists: %ls", st->target);
        return 1;
    }
    if (!st->current && st->target[0]) {
        if (buf && cap > 0)
            swprintf(buf, cap, L"points to another copy: %ls", st->target);
        return 1;
    }
    if (!st->current) {
        if (buf && cap > 0)
            swprintf(buf, cap, L"points to another copy of RemoDroid");
        return 1;
    }
    return 0;
}

/* ---------------- Windows registry implementation ---------------- */
#ifdef _WIN32

static const wchar_t RUN_KEY[] = L"Software\\Microsoft\\Windows\\CurrentVersion\\Run";
static const wchar_t APPROVED_KEY[] = L"Software\\Microsoft\\Windows\\CurrentVersion\\Explorer\\StartupApproved\\Run";
static const wchar_t PREF_KEY[] = L"Software\\RemoDroid";
static const wchar_t VALUE_NAME[] = L"RemoDroid";
static const wchar_t PREF_VALUE[] = L"StartAtLogin";

static void fmt_winerr(DWORD code, wchar_t *buf, size_t cap)
{
    if (!buf || cap == 0)
        return;
    DWORD n = FormatMessageW(FORMAT_MESSAGE_FROM_SYSTEM | FORMAT_MESSAGE_IGNORE_INSERTS, NULL, code, 0, buf,
                             (DWORD)cap, NULL);
    while (n > 0 && (buf[n - 1] == L'\r' || buf[n - 1] == L'\n' || buf[n - 1] == L' ' || buf[n - 1] == L'.'))
        buf[--n] = 0;
    if (n == 0)
        swprintf(buf, cap, L"error %lu", (unsigned long)code);
}

static int this_exe(wchar_t *out, size_t cap)
{
    DWORD n = GetModuleFileNameW(NULL, out, (DWORD)cap);
    if (n == 0 || n >= cap)
        return -1;
    HANDLE h = CreateFileW(out, 0, FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE, NULL, OPEN_EXISTING,
                           FILE_ATTRIBUTE_NORMAL, NULL);
    if (h != INVALID_HANDLE_VALUE) {
        wchar_t resolved[RD_AUTOSTART_PATH_MAX];
        DWORD rn = GetFinalPathNameByHandleW(h, resolved, RD_AUTOSTART_PATH_MAX, FILE_NAME_NORMALIZED);
        CloseHandle(h);
        if (rn > 0 && rn < RD_AUTOSTART_PATH_MAX) {
            if (wcsncmp(resolved, L"\\\\?\\UNC\\", 8) == 0) {
                swprintf(out, cap, L"\\\\%ls", resolved + 8);
            } else if (wcsncmp(resolved, L"\\\\?\\", 4) == 0) {
                copy_n(out, cap, resolved + 4, wcslen(resolved + 4));
            } else {
                copy_n(out, cap, resolved, rn);
            }
        }
    }
    return 0;
}

int rd_autostart_get(rd_autostart_t *out, wchar_t *err, size_t err_cap)
{
    memset(out, 0, sizeof *out);
    if (err && err_cap > 0)
        err[0] = 0;

    wchar_t exe[RD_AUTOSTART_PATH_MAX];
    if (this_exe(exe, RD_AUTOSTART_PATH_MAX) < 0) {
        if (err && err_cap > 0)
            swprintf(err, err_cap, L"could not determine the RemoDroid executable path");
        return -1;
    }

    HKEY k = NULL;
    LONG rc = RegOpenKeyExW(HKEY_CURRENT_USER, RUN_KEY, 0, KEY_QUERY_VALUE, &k);
    if (rc == ERROR_FILE_NOT_FOUND)
        return 0;
    if (rc != ERROR_SUCCESS) {
        wchar_t detail[256];
        fmt_winerr((DWORD)rc, detail, 256);
        if (err && err_cap > 0)
            swprintf(err, err_cap, L"read HKCU\\%ls: %ls", RUN_KEY, detail);
        return -1;
    }

    wchar_t cmd[RD_AUTOSTART_PATH_MAX + 64];
    DWORD type = 0, cb = (DWORD)(sizeof cmd - sizeof(wchar_t));
    rc = RegQueryValueExW(k, VALUE_NAME, NULL, &type, (LPBYTE)cmd, &cb);
    RegCloseKey(k);
    if (rc == ERROR_FILE_NOT_FOUND)
        return 0;
    if (rc != ERROR_SUCCESS) {
        wchar_t detail[256];
        fmt_winerr((DWORD)rc, detail, 256);
        if (err && err_cap > 0)
            swprintf(err, err_cap, L"read HKCU\\%ls\\%ls: %ls", RUN_KEY, VALUE_NAME, detail);
        return -1;
    }
    if (type != REG_SZ && type != REG_EXPAND_SZ) {
        if (err && err_cap > 0)
            swprintf(err, err_cap, L"HKCU\\%ls\\%ls has unexpected type %lu", RUN_KEY, VALUE_NAME,
                     (unsigned long)type);
        return -1;
    }
    cmd[cb / sizeof(wchar_t)] = 0;

    out->registered = 1;
    rd_autostart_cmd_exe(cmd, out->target, RD_AUTOSTART_PATH_MAX);
    out->current = rd_autostart_same_path(out->target, exe);
    if (!out->current && out->target[0]) {
        DWORD attr = GetFileAttributesW(out->target);
        if (attr == INVALID_FILE_ATTRIBUTES) {
            DWORD e = GetLastError();
            if (e == ERROR_FILE_NOT_FOUND || e == ERROR_PATH_NOT_FOUND)
                out->target_missing = 1;
        }
    }

    HKEY a = NULL;
    if (RegOpenKeyExW(HKEY_CURRENT_USER, APPROVED_KEY, 0, KEY_QUERY_VALUE, &a) == ERROR_SUCCESS) {
        unsigned char raw[64];
        DWORD atype = 0, acb = sizeof raw;
        if (RegQueryValueExW(a, VALUE_NAME, NULL, &atype, raw, &acb) == ERROR_SUCCESS && atype == REG_BINARY)
            out->blocked = rd_autostart_approval_disabled(raw, acb);
        RegCloseKey(a);
    }
    return 0;
}

static LONG clear_approval_off(void)
{
    HKEY a = NULL;
    LONG rc = RegOpenKeyExW(HKEY_CURRENT_USER, APPROVED_KEY, 0, KEY_QUERY_VALUE | KEY_SET_VALUE, &a);
    if (rc == ERROR_FILE_NOT_FOUND)
        return ERROR_SUCCESS;
    if (rc != ERROR_SUCCESS)
        return rc;
    unsigned char raw[64];
    DWORD atype = 0, acb = sizeof raw;
    LONG qrc = RegQueryValueExW(a, VALUE_NAME, NULL, &atype, raw, &acb);
    if (qrc == ERROR_SUCCESS && atype == REG_BINARY && rd_autostart_approval_disabled(raw, acb))
        rc = RegDeleteValueW(a, VALUE_NAME);
    else
        rc = ERROR_SUCCESS;
    RegCloseKey(a);
    return rc == ERROR_FILE_NOT_FOUND ? ERROR_SUCCESS : rc;
}

static LONG record_preference(int on)
{
    HKEY k = NULL;
    LONG rc = RegCreateKeyExW(HKEY_CURRENT_USER, PREF_KEY, 0, NULL, 0, KEY_SET_VALUE, NULL, &k, NULL);
    if (rc != ERROR_SUCCESS)
        return rc;
    DWORD v = on ? 1u : 0u;
    rc = RegSetValueExW(k, PREF_VALUE, 0, REG_DWORD, (const BYTE *)&v, sizeof v);
    RegCloseKey(k);
    return rc;
}

int rd_autostart_set(int on, wchar_t *err, size_t err_cap)
{
    if (err && err_cap > 0)
        err[0] = 0;

    wchar_t exe[RD_AUTOSTART_PATH_MAX];
    if (this_exe(exe, RD_AUTOSTART_PATH_MAX) < 0) {
        if (err && err_cap > 0)
            swprintf(err, err_cap, L"could not determine the RemoDroid executable path");
        return -1;
    }

    HKEY k = NULL;
    LONG rc = RegCreateKeyExW(HKEY_CURRENT_USER, RUN_KEY, 0, NULL, 0, KEY_SET_VALUE, NULL, &k, NULL);
    if (rc != ERROR_SUCCESS) {
        wchar_t detail[256];
        fmt_winerr((DWORD)rc, detail, 256);
        if (err && err_cap > 0)
            swprintf(err, err_cap, L"open HKCU\\%ls for writing: %ls", RUN_KEY, detail);
        return -1;
    }

    if (on) {
        wchar_t cmd[RD_AUTOSTART_PATH_MAX + 32];
        swprintf(cmd, RD_AUTOSTART_PATH_MAX + 32, L"\"%ls\" --background", exe);
        rc = RegSetValueExW(k, VALUE_NAME, 0, REG_SZ, (const BYTE *)cmd,
                            (DWORD)((wcslen(cmd) + 1) * sizeof(wchar_t)));
    } else {
        rc = RegDeleteValueW(k, VALUE_NAME);
        if (rc == ERROR_FILE_NOT_FOUND)
            rc = ERROR_SUCCESS;
    }
    RegCloseKey(k);
    if (rc != ERROR_SUCCESS) {
        wchar_t detail[256];
        fmt_winerr((DWORD)rc, detail, 256);
        if (err && err_cap > 0)
            swprintf(err, err_cap, L"write HKCU\\%ls\\%ls: %ls", RUN_KEY, VALUE_NAME, detail);
        return -1;
    }

    if (on) {
        rc = clear_approval_off();
        if (rc != ERROR_SUCCESS) {
            wchar_t detail[256];
            fmt_winerr((DWORD)rc, detail, 256);
            if (err && err_cap > 0)
                swprintf(err, err_cap, L"re-enable RemoDroid in Windows Startup apps: %ls", detail);
            return -1;
        }
    }

    LONG pref_rc = record_preference(on);

    rd_autostart_t st;
    if (rd_autostart_get(&st, err, err_cap) < 0)
        return -1;
    if (rd_autostart_on(&st) != (on != 0)) {
        wchar_t why[RD_AUTOSTART_PATH_MAX + 128];
        if (!rd_autostart_problem(&st, why, RD_AUTOSTART_PATH_MAX + 128))
            swprintf(why, RD_AUTOSTART_PATH_MAX + 128, L"Windows still reports it %ls",
                     rd_autostart_on(&st) ? L"on" : L"off");
        if (err && err_cap > 0)
            swprintf(err, err_cap, L"the change did not take effect: %ls", why);
        return -1;
    }
    if (pref_rc != ERROR_SUCCESS) {
        wchar_t detail[256];
        fmt_winerr((DWORD)pref_rc, detail, 256);
        if (err && err_cap > 0)
            swprintf(err, err_cap, L"Start at login is %ls, but the choice could not be saved for future updates: %ls",
                     on ? L"on" : L"off", detail);
        return -1;
    }
    return 0;
}

#endif
