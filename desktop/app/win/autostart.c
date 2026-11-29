/* Start RemoDroid at Windows sign-in (autostart.h).
 *
 * RemoDroid.exe requests administrator privileges (app.manifest: requireAdministrator) so
 * SendInput reaches elevated windows. Windows skips HKCU\...\Run entries that require elevation,
 * so Start at login uses an elevated Task Scheduler logon task (\RemoDroid, RunLevel=HighestAvailable),
 * which launches RemoDroid automatically at sign-in with admin rights and no UAC prompt. */
#ifndef UNICODE
#define UNICODE
#endif
#ifdef _WIN32
#define WIN32_LEAN_AND_MEAN
#include <windows.h>
#include <sddl.h>
#endif

#include <stdio.h>
#include <stdlib.h>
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
            swprintf(buf, cap, L"disabled in Windows Task Scheduler");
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

/* ---------------- Windows Task Scheduler implementation ---------------- */
#ifdef _WIN32

static const wchar_t TASK_NAME[] = L"RemoDroid";
static const wchar_t RUN_KEY[] = L"Software\\Microsoft\\Windows\\CurrentVersion\\Run";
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

static int current_user_sid(wchar_t *out, size_t cap)
{
    HANDLE tok = NULL;
    if (!OpenProcessToken(GetCurrentProcess(), TOKEN_QUERY, &tok))
        return -1;
    DWORD need = 0;
    GetTokenInformation(tok, TokenUser, NULL, 0, &need);
    if (!need) {
        CloseHandle(tok);
        return -1;
    }
    TOKEN_USER *tu = malloc(need);
    int ok = 0;
    if (tu && GetTokenInformation(tok, TokenUser, tu, need, &need)) {
        LPWSTR sid = NULL;
        if (ConvertSidToStringSidW(tu->User.Sid, &sid) && sid) {
            copy_n(out, cap, sid, wcslen(sid));
            LocalFree(sid);
            ok = 1;
        }
    }
    free(tu);
    CloseHandle(tok);
    return ok ? 0 : -1;
}

/* Runs schtasks.exe hidden; captures stdout (optional) and returns exit code (or -1 on launch failure). */
static int run_schtasks(const wchar_t *args, unsigned char **out_buf, size_t *out_len)
{
    if (out_buf)
        *out_buf = NULL;
    if (out_len)
        *out_len = 0;

    HANDLE rd = NULL, wr = NULL;
    SECURITY_ATTRIBUTES sa = { sizeof sa, NULL, TRUE };
    if (out_buf && !CreatePipe(&rd, &wr, &sa, 0))
        return -1;
    if (rd)
        SetHandleInformation(rd, HANDLE_FLAG_INHERIT, 0);

    wchar_t cmd[RD_AUTOSTART_PATH_MAX + 256];
    swprintf(cmd, RD_AUTOSTART_PATH_MAX + 256, L"schtasks.exe %ls", args);

    STARTUPINFOW si = { .cb = sizeof si, .dwFlags = STARTF_USESHOWWINDOW, .wShowWindow = SW_HIDE };
    if (wr) {
        si.dwFlags |= STARTF_USESTDHANDLES;
        si.hStdOutput = wr;
        si.hStdError = wr;
    }
    PROCESS_INFORMATION pi = { 0 };
    BOOL ok = CreateProcessW(NULL, cmd, NULL, NULL, wr != NULL, CREATE_NO_WINDOW, NULL, NULL, &si, &pi);
    if (wr)
        CloseHandle(wr);
    if (!ok) {
        if (rd)
            CloseHandle(rd);
        return -1;
    }

    if (rd) {
        size_t cap = 4096, len = 0;
        unsigned char *buf = malloc(cap);
        for (;;) {
            if (len + 1024 > cap) {
                cap *= 2;
                unsigned char *nb = realloc(buf, cap);
                if (!nb)
                    break;
                buf = nb;
            }
            DWORD got = 0;
            if (!ReadFile(rd, buf + len, (DWORD)(cap - len - 2), &got, NULL) || got == 0)
                break;
            len += got;
        }
        CloseHandle(rd);
        if (buf) {
            buf[len] = 0;
            buf[len + 1] = 0;
        }
        *out_buf = buf;
        if (out_len)
            *out_len = len;
    }

    WaitForSingleObject(pi.hProcess, 15000);
    DWORD code = 1;
    GetExitCodeProcess(pi.hProcess, &code);
    CloseHandle(pi.hThread);
    CloseHandle(pi.hProcess);
    return (int)code;
}

static wchar_t *decode_xml_output(const unsigned char *raw, size_t len)
{
    if (!raw || len == 0)
        return NULL;
    if ((len >= 2 && raw[0] == 0xFF && raw[1] == 0xFE) || (len >= 4 && raw[1] == 0 && raw[3] == 0)) {
        size_t off = (raw[0] == 0xFF && raw[1] == 0xFE) ? 2 : 0;
        size_t wn = (len - off) / 2;
        wchar_t *w = malloc((wn + 1) * sizeof(wchar_t));
        if (!w)
            return NULL;
        memcpy(w, raw + off, wn * sizeof(wchar_t));
        w[wn] = 0;
        return w;
    }
    int n = MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, (const char *)raw, (int)len, NULL, 0);
    UINT cp = CP_UTF8;
    if (n <= 0) {
        cp = CP_ACP;
        n = MultiByteToWideChar(cp, 0, (const char *)raw, (int)len, NULL, 0);
    }
    if (n <= 0)
        return NULL;
    wchar_t *w = malloc(((size_t)n + 1) * sizeof(wchar_t));
    if (!w)
        return NULL;
    MultiByteToWideChar(cp, 0, (const char *)raw, (int)len, w, n);
    w[n] = 0;
    return w;
}

static void xml_unescape(const wchar_t *in, size_t len, wchar_t *out, size_t cap)
{
    size_t o = 0;
    for (size_t i = 0; i < len && o + 1 < cap;) {
        if (in[i] == L'&') {
            if (i + 5 <= len && wcsncmp(in + i, L"&amp;", 5) == 0) {
                out[o++] = L'&';
                i += 5;
                continue;
            }
            if (i + 4 <= len && wcsncmp(in + i, L"&lt;", 4) == 0) {
                out[o++] = L'<';
                i += 4;
                continue;
            }
            if (i + 4 <= len && wcsncmp(in + i, L"&gt;", 4) == 0) {
                out[o++] = L'>';
                i += 4;
                continue;
            }
            if (i + 6 <= len && wcsncmp(in + i, L"&quot;", 6) == 0) {
                out[o++] = L'"';
                i += 6;
                continue;
            }
            if (i + 6 <= len && wcsncmp(in + i, L"&apos;", 6) == 0) {
                out[o++] = L'\'';
                i += 6;
                continue;
            }
        }
        out[o++] = in[i++];
    }
    out[o] = 0;
}

static void xml_escape(const wchar_t *in, wchar_t *out, size_t cap)
{
    size_t o = 0;
    for (; *in && o + 8 < cap; in++) {
        switch (*in) {
        case L'&': wcscpy(out + o, L"&amp;"); o += 5; break;
        case L'<': wcscpy(out + o, L"&lt;"); o += 4; break;
        case L'>': wcscpy(out + o, L"&gt;"); o += 4; break;
        case L'"': wcscpy(out + o, L"&quot;"); o += 6; break;
        default: out[o++] = *in; break;
        }
    }
    out[o] = 0;
}

static int tag_has_false(const wchar_t *xml, const wchar_t *open_tag, const wchar_t *close_tag)
{
    const wchar_t *s = wcsstr(xml, open_tag);
    if (!s)
        return 0;
    const wchar_t *e = wcsstr(s, close_tag);
    if (!e)
        return 0;
    const wchar_t *f = wcsstr(s, L"<Enabled>false</Enabled>");
    return f != NULL && f < e;
}

static void delete_legacy_run(void)
{
    HKEY k = NULL;
    if (RegOpenKeyExW(HKEY_CURRENT_USER, RUN_KEY, 0, KEY_SET_VALUE, &k) == ERROR_SUCCESS) {
        RegDeleteValueW(k, VALUE_NAME);
        RegCloseKey(k);
    }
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

    unsigned char *raw = NULL;
    size_t raw_len = 0;
    int rc = run_schtasks(L"/Query /TN \"RemoDroid\" /XML", &raw, &raw_len);
    if (rc != 0) {
        free(raw);
        return 0; /* not registered */
    }
    wchar_t *xml = decode_xml_output(raw, raw_len);
    free(raw);
    if (!xml) {
        if (err && err_cap > 0)
            swprintf(err, err_cap, L"could not read the RemoDroid scheduled task");
        return -1;
    }

    out->registered = 1;
    const wchar_t *cs = wcsstr(xml, L"<Command>");
    const wchar_t *ce = cs ? wcsstr(cs, L"</Command>") : NULL;
    if (cs && ce) {
        wchar_t cmd[RD_AUTOSTART_PATH_MAX];
        xml_unescape(cs + 9, (size_t)(ce - (cs + 9)), cmd, RD_AUTOSTART_PATH_MAX);
        rd_autostart_cmd_exe(cmd, out->target, RD_AUTOSTART_PATH_MAX);
    }
    out->current = rd_autostart_same_path(out->target, exe);
    if (!out->current && out->target[0]) {
        DWORD attr = GetFileAttributesW(out->target);
        if (attr == INVALID_FILE_ATTRIBUTES) {
            DWORD e = GetLastError();
            if (e == ERROR_FILE_NOT_FOUND || e == ERROR_PATH_NOT_FOUND)
                out->target_missing = 1;
        }
    }
    if (tag_has_false(xml, L"<Settings>", L"</Settings>") ||
        tag_has_false(xml, L"<LogonTrigger>", L"</LogonTrigger>")) {
        out->blocked = 1;
    }
    free(xml);
    return 0;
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

    delete_legacy_run();

    if (on) {
        wchar_t sid[128];
        if (current_user_sid(sid, 128) < 0) {
            if (err && err_cap > 0)
                swprintf(err, err_cap, L"could not determine the current Windows user");
            return -1;
        }
        wchar_t dir[RD_AUTOSTART_PATH_MAX];
        copy_n(dir, RD_AUTOSTART_PATH_MAX, exe, wcslen(exe));
        wchar_t *slash = wcsrchr(dir, L'\\');
        if (slash)
            *slash = 0;

        wchar_t exe_x[RD_AUTOSTART_PATH_MAX * 2], dir_x[RD_AUTOSTART_PATH_MAX * 2];
        xml_escape(exe, exe_x, RD_AUTOSTART_PATH_MAX * 2);
        xml_escape(dir, dir_x, RD_AUTOSTART_PATH_MAX * 2);

        wchar_t tdir[MAX_PATH], tfile[MAX_PATH];
        if (!GetTempPathW(MAX_PATH, tdir) || !GetTempFileNameW(tdir, L"rdt", 0, tfile)) {
            wchar_t detail[256];
            fmt_winerr(GetLastError(), detail, 256);
            if (err && err_cap > 0)
                swprintf(err, err_cap, L"create temporary task file: %ls", detail);
            return -1;
        }

        wchar_t *xml = malloc(8192 * sizeof(wchar_t));
        if (!xml) {
            DeleteFileW(tfile);
            return -1;
        }
        swprintf(xml, 8192,
                 L"<?xml version=\"1.0\" encoding=\"UTF-16\"?>\r\n"
                 L"<Task version=\"1.2\" xmlns=\"http://schemas.microsoft.com/windows/2004/02/mit/task\">\r\n"
                 L"  <Triggers>\r\n"
                 L"    <LogonTrigger>\r\n"
                 L"      <Enabled>true</Enabled>\r\n"
                 L"      <UserId>%ls</UserId>\r\n"
                 L"    </LogonTrigger>\r\n"
                 L"  </Triggers>\r\n"
                 L"  <Principals>\r\n"
                 L"    <Principal id=\"Author\">\r\n"
                 L"      <UserId>%ls</UserId>\r\n"
                 L"      <LogonType>InteractiveToken</LogonType>\r\n"
                 L"      <RunLevel>HighestAvailable</RunLevel>\r\n"
                 L"    </Principal>\r\n"
                 L"  </Principals>\r\n"
                 L"  <Settings>\r\n"
                 L"    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>\r\n"
                 L"    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>\r\n"
                 L"    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>\r\n"
                 L"    <AllowHardTerminate>false</AllowHardTerminate>\r\n"
                 L"    <StartWhenAvailable>true</StartWhenAvailable>\r\n"
                 L"    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>\r\n"
                 L"    <AllowStartOnDemand>true</AllowStartOnDemand>\r\n"
                 L"    <Enabled>true</Enabled>\r\n"
                 L"    <Hidden>false</Hidden>\r\n"
                 L"    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>\r\n"
                 L"  </Settings>\r\n"
                 L"  <Actions Context=\"Author\">\r\n"
                 L"    <Exec>\r\n"
                 L"      <Command>%ls</Command>\r\n"
                 L"      <Arguments>--background</Arguments>\r\n"
                 L"      <WorkingDirectory>%ls</WorkingDirectory>\r\n"
                 L"    </Exec>\r\n"
                 L"  </Actions>\r\n"
                 L"</Task>\r\n",
                 sid, sid, exe_x, dir_x);

        HANDLE f = CreateFileW(tfile, GENERIC_WRITE, 0, NULL, CREATE_ALWAYS, FILE_ATTRIBUTE_NORMAL, NULL);
        if (f == INVALID_HANDLE_VALUE) {
            wchar_t detail[256];
            fmt_winerr(GetLastError(), detail, 256);
            free(xml);
            DeleteFileW(tfile);
            if (err && err_cap > 0)
                swprintf(err, err_cap, L"write task XML: %ls", detail);
            return -1;
        }
        const wchar_t bom = 0xFEFF;
        DWORD w = 0;
        WriteFile(f, &bom, sizeof bom, &w, NULL);
        WriteFile(f, xml, (DWORD)(wcslen(xml) * sizeof(wchar_t)), &w, NULL);
        CloseHandle(f);
        free(xml);

        wchar_t args[MAX_PATH + 64];
        swprintf(args, MAX_PATH + 64, L"/Create /TN \"%ls\" /XML \"%ls\" /F", TASK_NAME, tfile);
        int rc = run_schtasks(args, NULL, NULL);
        DeleteFileW(tfile);
        if (rc != 0) {
            if (err && err_cap > 0)
                swprintf(err, err_cap, L"schtasks /Create failed (exit code %d)", rc);
            return -1;
        }
    } else {
        wchar_t args[128];
        swprintf(args, 128, L"/Delete /TN \"%ls\" /F", TASK_NAME);
        run_schtasks(args, NULL, NULL);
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
