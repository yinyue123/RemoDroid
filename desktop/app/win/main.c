/* RemoDroid for Windows: the notification-area icon, its menu and the pairing /
 * status window, in plain Win32. Everything else is in remodroid.dll
 * (desktop/core/rd_agent.h); its callbacks arrive on the agent's thread and are
 * posted to this one.
 *
 *   RemoDroid.exe [--background] [--conf path\desktop.ini] */
#ifndef UNICODE
#define UNICODE
#endif
#define WIN32_LEAN_AND_MEAN
#include <windows.h>
#include <commctrl.h>
#include <commdlg.h>
#include <shellapi.h>
#include <shlobj.h>
#include <shobjidl.h>
#include <windowsx.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include "autostart.h"
#include "icon.h"
#include "rd_agent.h"
#include "web.h"
#include "xfer.h"

#define WM_TRAY (WM_APP + 1)
#define WM_STATUS (WM_APP + 2)
#define WM_PAIRED (WM_APP + 3)
#define WM_CONFIRM (WM_APP + 4)
#define WM_TOAST (WM_APP + 5)
#define WM_SHOWWIN (WM_APP + 6)
#define WM_FTDRAGGED (WM_APP + 7)

enum {
    ID_STATUS = 100, ID_VIEWER, ID_DISCONNECT, ID_VIEWONLY, ID_OPEN, ID_WINDOW, ID_FILES, ID_LOG, ID_LOGIN, ID_ADMIN, ID_QUIT,
    IDC_TITLE = 200, IDC_STATE, IDC_L_LINE, IDC_LINE, IDC_HINT, IDC_L_NAME, IDC_NAME,
    IDC_INFO, IDC_UNPAIR, IDC_SHOWLOG, IDC_VIEWONLY, IDC_LOGIN, IDC_DISC, IDC_OPENPANEL, IDC_DROP, IDC_FILES,
    IDC_LOGTEXT = 300, IDC_LOGPATH, IDC_LOGCOPY, IDC_LOGFOLDER,
    IDC_FTLIST = 400, IDC_FTHINT, IDC_FTSEND, IDC_FTCLEAR, ID_FTOPEN, ID_FTFOLDER,
    ID_IFACE_BASE = 500,
};
#define IDC_PAIR IDOK /* Enter in the window presses it */

static const wchar_t TRAY_CLASS[] = L"RemoDroidTray", WIN_CLASS[] = L"RemoDroidWindow", LOG_CLASS[] = L"RemoDroidLog",
                     FT_CLASS[] = L"RemoDroidFiles", FTLIST_CLASS[] = L"RemoDroidFilesList";
static HINSTANCE g_inst;
static HWND g_tray, g_win;
static rd_status_t g_st;
static HICON g_icons[4];
static UINT WM_TASKBARCREATED;
static NOTIFYICONDATAW g_nid;
static HFONT g_font, g_bold;
static int g_pairing;
static wchar_t g_pair_msg[300];
static HWND g_log;
static HFONT g_log_font, g_log_mono;
static unsigned g_log_seq;

static void show_log(void);
static void show_files(void);

/* ---------------- helpers ---------------- */

static wchar_t *wide(const char *s)
{
    int n = MultiByteToWideChar(CP_UTF8, 0, s, -1, NULL, 0);
    wchar_t *w = malloc(sizeof(wchar_t) * (size_t)(n > 0 ? n : 1));
    if (n <= 0 || !MultiByteToWideChar(CP_UTF8, 0, s, -1, w, n))
        w[0] = 0;
    return w;
}

static char *utf8(const wchar_t *w)
{
    int n = WideCharToMultiByte(CP_UTF8, 0, w, -1, NULL, 0, NULL, NULL);
    char *s = malloc(n > 0 ? (size_t)n : 1);
    if (n <= 0 || !WideCharToMultiByte(CP_UTF8, 0, w, -1, s, n, NULL, NULL))
        s[0] = 0;
    return s;
}

static char *text_of(int id)
{
    wchar_t w[512];
    GetDlgItemTextW(g_win, id, w, 512);
    return utf8(w);
}

static UINT dpi_of(HWND h)
{
    typedef UINT(WINAPI * f_t)(HWND);
    static f_t f;
    if (!f)
        f = (f_t)(void *)GetProcAddress(GetModuleHandleW(L"user32.dll"), "GetDpiForWindow");
    UINT d = f && h ? f(h) : 0;
    if (!d) {
        HDC dc = GetDC(NULL);
        d = (UINT)GetDeviceCaps(dc, LOGPIXELSX);
        ReleaseDC(NULL, dc);
    }
    return d ? d : 96;
}

static HICON make_icon(int size, int style)
{
    uint32_t *px = malloc(sizeof *px * (size_t)size * size);
    rd_icon_render(px, size, style);
    BITMAPV5HEADER bh = { .bV5Size = sizeof bh, .bV5Width = size, .bV5Height = -size, .bV5Planes = 1, .bV5BitCount = 32,
                          .bV5Compression = BI_BITFIELDS, .bV5RedMask = 0x00FF0000, .bV5GreenMask = 0x0000FF00,
                          .bV5BlueMask = 0x000000FF, .bV5AlphaMask = 0xFF000000 };
    void *bits;
    HDC dc = GetDC(NULL);
    HBITMAP color = CreateDIBSection(dc, (BITMAPINFO *)&bh, DIB_RGB_COLORS, &bits, NULL, 0);
    ReleaseDC(NULL, dc);
    memcpy(bits, px, sizeof *px * (size_t)size * size);
    HBITMAP mask = CreateBitmap(size, size, 1, 1, NULL);
    ICONINFO ii = { .fIcon = TRUE, .hbmMask = mask, .hbmColor = color };
    HICON ic = CreateIconIndirect(&ii);
    DeleteObject(color);
    DeleteObject(mask);
    free(px);
    return ic;
}

static const wchar_t *state_text(void)
{
    switch (g_st.state) {
    case RD_UNPAIRED: return L"Not paired";
    case RD_CONNECTING: return L"Connecting…";
    case RD_ONLINE: return L"Online";
    case RD_IN_SESSION: return L"Someone is viewing";
    default: return L"Stopped";
    }
}

/* ---------------- start at login (autostart.c) ---------------- */

static void layout(void);

static void set_login_ui(int on)
{
    wchar_t err[512];
    if (rd_autostart_set(on, err, 512) < 0) {
        rd_autostart_t after;
        wchar_t prob[RD_AUTOSTART_PATH_MAX + 128] = L"";
        int has_prob = rd_autostart_get(&after, NULL, 0) == 0 && rd_autostart_problem(&after, prob, RD_AUTOSTART_PATH_MAX + 128);
        wchar_t msg[RD_AUTOSTART_PATH_MAX + 768];
        if (has_prob)
            swprintf(msg, RD_AUTOSTART_PATH_MAX + 768,
                     L"Could not turn Start at login %ls.\n\n%ls\n\nCurrent state: %ls.",
                     on ? L"on" : L"off", err, prob);
        else
            swprintf(msg, RD_AUTOSTART_PATH_MAX + 768, L"Could not turn Start at login %ls.\n\n%ls",
                     on ? L"on" : L"off", err);
        MessageBoxW(g_win, msg, L"RemoDroid — Start at login", MB_OK | MB_ICONWARNING);
    }
    if (g_win)
        layout();
}

static void toggle_login(void)
{
    rd_autostart_t before;
    int rc = rd_autostart_get(&before, NULL, 0);
    set_login_ui(rc < 0 || !rd_autostart_on(&before));
}

/* ---------------- windows of elevated programs (remodroid-input.exe) ---------------- */

/* The RemoDroidInput service: SendInput from this user doesn't reach windows of programs run as
 * administrator (UIPI); the service injects for us (desktop/win/inputpipe.h). */
static int admin_enabled(void)
{
    SC_HANDLE scm = OpenSCManagerW(NULL, NULL, SC_MANAGER_CONNECT);
    SC_HANDLE s = scm ? OpenServiceW(scm, L"RemoDroidInput", SERVICE_QUERY_STATUS) : NULL;
    SERVICE_STATUS st = { 0 };
    int on = s && QueryServiceStatus(s, &st) && st.dwCurrentState == SERVICE_RUNNING;
    if (s)
        CloseServiceHandle(s);
    if (scm)
        CloseServiceHandle(scm);
    return on;
}

static void toast(const wchar_t *text);

/* remodroid-input.exe install / uninstall, after Windows asks for an administrator */
static void set_admin(int on)
{
    wchar_t exe[MAX_PATH], *slash;
    GetModuleFileNameW(NULL, exe, MAX_PATH);
    if ((slash = wcsrchr(exe, L'\\')))
        wcscpy(slash + 1, L"remodroid-input.exe");
    SHELLEXECUTEINFOW sei = { .cbSize = sizeof sei, .fMask = SEE_MASK_NOCLOSEPROCESS, .hwnd = g_tray,
                              .lpVerb = L"runas", .lpFile = exe, .lpParameters = on ? L"install" : L"uninstall",
                              .nShow = SW_HIDE };
    if (!ShellExecuteExW(&sei) || !sei.hProcess)
        return; /* declined, or the program is missing */
    WaitForSingleObject(sei.hProcess, 30000);
    CloseHandle(sei.hProcess);
    toast(admin_enabled() ? L"RemoDroid can now control windows of programs that run as administrator, and the lock screen."
                          : L"RemoDroid no longer controls windows of programs that run as administrator, or the lock screen.");
}

/* ---------------- tray ---------------- */

static void tray_update(int add)
{
    int style = g_st.state == RD_IN_SESSION ? 2 : g_st.state == RD_ONLINE ? 1 : 0;
    g_nid.cbSize = sizeof g_nid;
    g_nid.hWnd = g_tray;
    g_nid.uID = 1;
    g_nid.uFlags = NIF_MESSAGE | NIF_ICON | NIF_TIP | NIF_SHOWTIP;
    g_nid.uCallbackMessage = WM_TRAY;
    g_nid.hIcon = g_icons[style];
    if (g_st.state == RD_IN_SESSION && g_st.viewer[0]) {
        wchar_t *v = wide(g_st.viewer);
        swprintf(g_nid.szTip, 128, L"RemoDroid — %ls is viewing", v);
        free(v);
    } else {
        swprintf(g_nid.szTip, 128, L"RemoDroid — %ls", state_text());
    }
    if (add) {
        Shell_NotifyIconW(NIM_ADD, &g_nid);
        g_nid.uVersion = NOTIFYICON_VERSION_4;
        Shell_NotifyIconW(NIM_SETVERSION, &g_nid);
    } else {
        Shell_NotifyIconW(NIM_MODIFY, &g_nid);
    }
}

static void toast(const wchar_t *text)
{
    NOTIFYICONDATAW n = g_nid;
    n.uFlags = NIF_INFO;
    wcsncpy(n.szInfoTitle, L"RemoDroid", 63);
    wcsncpy(n.szInfo, text, 255);
    n.dwInfoFlags = NIIF_INFO | NIIF_RESPECT_QUIET_TIME;
    Shell_NotifyIconW(NIM_MODIFY, &n);
}

/* the panel in a window of its own (web.c, WebView2); the default browser where WebView2 is missing */
static void open_panel(void)
{
    if (!g_st.panel[0] || rd_web_show(g_inst, LoadIconW(g_inst, L"APP"), g_st.panel) == 0)
        return;
    wchar_t *u = wide(g_st.panel);
    ShellExecuteW(NULL, L"open", u, NULL, NULL, SW_SHOWNORMAL);
    free(u);
}

static void show_window(void);

static void tray_menu(int x, int y)
{
    HMENU m = CreatePopupMenu();
    wchar_t line[200];
    swprintf(line, 200, L"RemoDroid — %ls", state_text());
    AppendMenuW(m, MF_STRING | MF_GRAYED, ID_STATUS, line);
    if (g_st.state == RD_IN_SESSION) {
        wchar_t *v = wide(g_st.viewer[0] ? g_st.viewer : "a viewer");
        swprintf(line, 200, L"Viewer: %ls", v);
        free(v);
        AppendMenuW(m, MF_STRING | MF_GRAYED, ID_VIEWER, line);
    }
    AppendMenuW(m, MF_SEPARATOR, 0, NULL);
    if (g_st.state == RD_IN_SESSION)
        AppendMenuW(m, MF_STRING, ID_DISCONNECT, L"Disconnect viewer");
    AppendMenuW(m, MF_STRING | (g_st.view_only ? MF_CHECKED : 0), ID_VIEWONLY, L"View only (ignore mouse and keyboard)");
    if (g_st.panel[0])
        AppendMenuW(m, MF_STRING, ID_OPEN, L"Open window");
    AppendMenuW(m, MF_STRING, ID_WINDOW, g_st.state == RD_UNPAIRED ? L"Pair with a panel…" : L"Pairing && status…");
    AppendMenuW(m, MF_STRING, ID_FILES, L"File Transfer");
    AppendMenuW(m, MF_STRING, ID_LOG, L"Show log");
    AppendMenuW(m, MF_SEPARATOR, 0, NULL);
    HMENU nm = CreatePopupMenu();
    rd_netif_t ifs[32];
    int nif = rd_agent_netifs(ifs, 32);
    int checked_id = ID_IFACE_BASE;
    int last_id = ID_IFACE_BASE;
    AppendMenuW(nm, MF_STRING, ID_IFACE_BASE, L"Default");
    int found_cur = !g_st.iface[0];
    for (int i = 0; i < nif; i++) {
        int id = ID_IFACE_BASE + 1 + i;
        wchar_t *lbl = wide(ifs[i].label);
        AppendMenuW(nm, MF_STRING, (UINT_PTR)id, lbl);
        free(lbl);
        last_id = id;
        if (g_st.iface[0] && _stricmp(g_st.iface, ifs[i].name) == 0) {
            checked_id = id;
            found_cur = 1;
        }
    }
    if (!found_cur) {
        int id = ++last_id;
        wchar_t *cur = wide(g_st.iface), off[160];
        swprintf(off, 160, L"%ls (offline)", cur);
        free(cur);
        AppendMenuW(nm, MF_STRING, (UINT_PTR)id, off);
        checked_id = id;
    }
    CheckMenuRadioItem(nm, ID_IFACE_BASE, (UINT)last_id, (UINT)checked_id, MF_BYCOMMAND);
    AppendMenuW(m, MF_POPUP, (UINT_PTR)nm, L"Network interface");
    rd_autostart_t as;
    int as_rc = rd_autostart_get(&as, NULL, 0);
    const wchar_t *login_label = as_rc < 0 ? L"Start at login (unknown)"
                                 : rd_autostart_problem(&as, NULL, 0) ? L"Start at login (needs repair)"
                                                                      : L"Start at login";
    AppendMenuW(m, MF_STRING | (as_rc == 0 && rd_autostart_on(&as) ? MF_CHECKED : 0), ID_LOGIN, login_label);
    AppendMenuW(m, MF_STRING | (admin_enabled() ? MF_CHECKED : 0), ID_ADMIN, L"Control administrator windows and the lock screen…");
    AppendMenuW(m, MF_STRING, ID_QUIT, L"Quit RemoDroid");
    SetForegroundWindow(g_tray); /* so the menu closes when clicking elsewhere */
    int cmd = TrackPopupMenuEx(m, TPM_RETURNCMD | TPM_RIGHTBUTTON | TPM_BOTTOMALIGN, x, y, g_tray, NULL);
    DestroyMenu(m);
    if (cmd == ID_IFACE_BASE) {
        rd_agent_set("desktop.interface", "");
        return;
    }
    if (cmd > ID_IFACE_BASE && cmd <= ID_IFACE_BASE + nif) {
        rd_agent_set("desktop.interface", ifs[cmd - ID_IFACE_BASE - 1].name);
        return;
    }
    switch (cmd) {
    case ID_DISCONNECT: rd_agent_end_session(); break;
    case ID_VIEWONLY: rd_agent_set("desktop.view_only", g_st.view_only ? "false" : "true"); break;
    case ID_OPEN: open_panel(); break;
    case ID_WINDOW: show_window(); break;
    case ID_FILES: show_files(); break;
    case ID_LOG: show_log(); break;
    case ID_LOGIN: toggle_login(); break;
    case ID_ADMIN: set_admin(!admin_enabled()); break;
    case ID_QUIT: PostMessageW(g_tray, WM_CLOSE, 0, 0); break;
    }
}

/* ---------------- the pairing / status window ---------------- */

typedef struct {
    int id;
    const wchar_t *cls, *text;
    DWORD style;
} ctl_t;

static const ctl_t CTLS[] = {
    { IDC_TITLE, L"STATIC", L"", SS_LEFT },
    { IDC_STATE, L"STATIC", L"", SS_LEFT },
    { IDC_L_LINE, L"STATIC", L"Pairing command", SS_LEFT },
    { IDC_LINE, L"EDIT", L"", WS_TABSTOP | WS_BORDER | ES_AUTOHSCROLL },
    { IDC_HINT, L"STATIC", L"Paste the whole line from the panel: Agents → Add → Computer.", SS_LEFT },
    { IDC_L_NAME, L"STATIC", L"Name", SS_LEFT },
    { IDC_NAME, L"EDIT", L"", WS_TABSTOP | WS_BORDER | ES_AUTOHSCROLL },
    { IDC_PAIR, L"BUTTON", L"Pair", WS_TABSTOP | BS_DEFPUSHBUTTON },
    { IDC_INFO, L"STATIC", L"", SS_LEFT },
    { IDC_OPENPANEL, L"BUTTON", L"Open panel", WS_TABSTOP | BS_PUSHBUTTON },
    { IDC_DROP, L"STATIC", L"", SS_LEFT },
    { IDC_DISC, L"BUTTON", L"Disconnect viewer", WS_TABSTOP | BS_PUSHBUTTON },
    { IDC_UNPAIR, L"BUTTON", L"Unpair", WS_TABSTOP | BS_PUSHBUTTON },
    { IDC_VIEWONLY, L"BUTTON", L"View only: ignore the viewer's mouse and keyboard", WS_TABSTOP | BS_AUTOCHECKBOX },
    { IDC_LOGIN, L"BUTTON", L"Start RemoDroid when I log in", WS_TABSTOP | BS_AUTOCHECKBOX },
    { IDC_SHOWLOG, L"BUTTON", L"Show log", WS_TABSTOP | BS_PUSHBUTTON },
    { IDC_FILES, L"BUTTON", L"File Transfer", WS_TABSTOP | BS_PUSHBUTTON },
};

static void place(int id, int x, int y, int w, int h, int show)
{
    HWND c = GetDlgItem(g_win, id);
    UINT d = dpi_of(g_win);
    SetWindowPos(c, NULL, MulDiv(x, (int)d, 96), MulDiv(y, (int)d, 96), MulDiv(w, (int)d, 96), MulDiv(h, (int)d, 96),
                 SWP_NOZORDER | (show ? SWP_SHOWWINDOW : SWP_HIDEWINDOW));
}

static void set_fonts(void)
{
    UINT d = dpi_of(g_win);
    NONCLIENTMETRICSW nm = { .cbSize = sizeof nm };
    SystemParametersInfoW(SPI_GETNONCLIENTMETRICS, sizeof nm, &nm, 0);
    LOGFONTW lf = nm.lfMessageFont;
    lf.lfHeight = -MulDiv(10, (int)d, 72);
    if (g_font)
        DeleteObject(g_font);
    if (g_bold)
        DeleteObject(g_bold);
    g_font = CreateFontIndirectW(&lf);
    lf.lfHeight = -MulDiv(13, (int)d, 72);
    lf.lfWeight = FW_SEMIBOLD;
    g_bold = CreateFontIndirectW(&lf);
    for (size_t i = 0; i < sizeof CTLS / sizeof CTLS[0]; i++)
        SendDlgItemMessageW(g_win, CTLS[i].id, WM_SETFONT, (WPARAM)(CTLS[i].id == IDC_TITLE ? g_bold : g_font), TRUE);
}

static void layout(void)
{
    if (!g_win)
        return;
    int paired = g_st.state != RD_UNPAIRED && g_st.state != RD_STOPPED;
    const int W = 420, X = 20, FW = W - 40;
    wchar_t buf[600];
    SetDlgItemTextW(g_win, IDC_TITLE, paired ? L"This computer is paired" : L"Pair this computer with your panel");
    if (g_pairing)
        swprintf(buf, 600, L"Pairing…");
    else if (g_pair_msg[0])
        swprintf(buf, 600, L"%ls", g_pair_msg);
    else if (g_st.problem[0]) {
        wchar_t *p = wide(g_st.problem);
        swprintf(buf, 600, L"%ls — %ls", state_text(), p);
        free(p);
    } else
        swprintf(buf, 600, L"%ls", state_text());
    SetDlgItemTextW(g_win, IDC_STATE, buf);
    int y = 16;
    place(IDC_TITLE, X, y, FW, 26, 1);
    y += 32;
    place(IDC_STATE, X, y, FW, 40, 1);
    y += 46;
    for (int id = IDC_L_LINE; id <= IDC_NAME; id++)
        place(id, 0, 0, 0, 0, 0);
    place(IDC_PAIR, 0, 0, 0, 0, 0);
    place(IDC_INFO, 0, 0, 0, 0, 0);
    place(IDC_OPENPANEL, 0, 0, 0, 0, 0);
    place(IDC_DISC, 0, 0, 0, 0, 0);
    place(IDC_UNPAIR, 0, 0, 0, 0, 0);
    place(IDC_DROP, 0, 0, 0, 0, 0);
    if (!paired) {
        place(IDC_L_LINE, X, y, FW, 22, 1);
        y += 24;
        place(IDC_LINE, X, y, FW, 26, 1);
        y += 30;
        place(IDC_HINT, X, y, FW, 22, 1);
        y += 34;
        place(IDC_L_NAME, X, y + 4, 60, 22, 1);
        place(IDC_NAME, X + 66, y, FW - 66, 26, 1);
        y += 38;
        place(IDC_PAIR, W - 20 - 100, y, 100, 30, 1);
        EnableWindow(GetDlgItem(g_win, IDC_PAIR), !g_pairing);
        y += 44;
    } else {
        wchar_t *id = wide(g_st.device_id), *pn = wide(g_st.panel);
        swprintf(buf, 600, L"Panel:  %ls\nDevice: %ls", pn, id);
        free(id);
        free(pn);
        SetDlgItemTextW(g_win, IDC_INFO, buf);
        place(IDC_INFO, X, y, FW, 42, 1);
        y += 52;
        int bx = X;
        place(IDC_OPENPANEL, bx, y, 110, 30, 1);
        bx += 118;
        if (g_st.state == RD_IN_SESSION) {
            place(IDC_DISC, bx, y, 140, 30, 1);
            bx += 148;
        }
        place(IDC_UNPAIR, W - 20 - 90, y, 90, 30, 1);
        y += 42;
        SetDlgItemTextW(g_win, IDC_DROP, g_st.state == RD_IN_SESSION
                                             ? L"Drop files on this window to send them to the viewer's "
                                               L"File Transfer."
                                             : L"While someone is viewing, drop files on this window to send them.");
        place(IDC_DROP, X, y, FW, 40, 1);
        y += 46;
    }
    CheckDlgButton(g_win, IDC_VIEWONLY, g_st.view_only ? BST_CHECKED : BST_UNCHECKED);
    rd_autostart_t as;
    int as_rc = rd_autostart_get(&as, NULL, 0);
    CheckDlgButton(g_win, IDC_LOGIN, as_rc == 0 && rd_autostart_on(&as) ? BST_CHECKED : BST_UNCHECKED);
    SetDlgItemTextW(g_win, IDC_LOGIN,
                    as_rc == 0 && rd_autostart_problem(&as, NULL, 0) ? L"Start RemoDroid when I log in (needs repair)"
                                                                     : L"Start RemoDroid when I log in");
    place(IDC_VIEWONLY, X, y, FW, 24, 1);
    y += 28;
    place(IDC_LOGIN, X, y, FW, 24, 1);
    y += 36;
    place(IDC_FILES, X, y, 110, 28, 1);
    place(IDC_SHOWLOG, X + 118, y, 90, 28, 1);
    y += 44;
    UINT d = dpi_of(g_win);
    RECT r = { 0, 0, MulDiv(W, (int)d, 96), MulDiv(y, (int)d, 96) };
    AdjustWindowRectEx(&r, WS_OVERLAPPED | WS_CAPTION | WS_SYSMENU | WS_MINIMIZEBOX, FALSE, 0);
    SetWindowPos(g_win, NULL, 0, 0, r.right - r.left, r.bottom - r.top, SWP_NOMOVE | SWP_NOZORDER | SWP_NOACTIVATE);
}

/* ---------------- the log window ---------------- */

static void copy_log(void)
{
    char *log = rd_agent_log(1000);
    wchar_t *w = wide(log);
    rd_agent_free(log);
    size_t n = (wcslen(w) + 1) * sizeof(wchar_t);
    HGLOBAL g = GlobalAlloc(GMEM_MOVEABLE, n);
    memcpy(GlobalLock(g), w, n);
    GlobalUnlock(g);
    free(w);
    if (OpenClipboard(g_log)) {
        EmptyClipboard();
        SetClipboardData(CF_UNICODETEXT, g);
        CloseClipboard();
        toast(L"The log is on the clipboard.");
    } else {
        GlobalFree(g);
    }
}

static void log_fonts(HWND h)
{
    UINT d = dpi_of(h);
    NONCLIENTMETRICSW nm = { .cbSize = sizeof nm };
    SystemParametersInfoW(SPI_GETNONCLIENTMETRICS, sizeof nm, &nm, 0);
    LOGFONTW lf = nm.lfMessageFont;
    lf.lfHeight = -MulDiv(10, (int)d, 72);
    if (g_log_font)
        DeleteObject(g_log_font);
    if (g_log_mono)
        DeleteObject(g_log_mono);
    g_log_font = CreateFontIndirectW(&lf);
    LOGFONTW mf = { .lfHeight = -MulDiv(9, (int)d, 72), .lfWeight = FW_NORMAL, .lfCharSet = DEFAULT_CHARSET,
                    .lfPitchAndFamily = FIXED_PITCH | FF_MODERN };
    wcscpy(mf.lfFaceName, L"Consolas");
    g_log_mono = CreateFontIndirectW(&mf);
    SendDlgItemMessageW(h, IDC_LOGTEXT, WM_SETFONT, (WPARAM)g_log_mono, TRUE);
    for (int id = IDC_LOGPATH; id <= IDC_LOGFOLDER; id++)
        SendDlgItemMessageW(h, id, WM_SETFONT, (WPARAM)g_log_font, TRUE);
}

static void log_layout(HWND h)
{
    RECT r;
    GetClientRect(h, &r);
    int d = (int)dpi_of(h), m = MulDiv(10, d, 96), bh = MulDiv(28, d, 96), bw = MulDiv(104, d, 96);
    int W = r.right, H = r.bottom, y = H - m - bh;
    MoveWindow(GetDlgItem(h, IDC_LOGTEXT), m, m, W - 2 * m, y - 2 * m, TRUE);
    MoveWindow(GetDlgItem(h, IDC_LOGPATH), m, y + MulDiv(6, d, 96), W - 4 * m - 2 * bw, bh, TRUE);
    MoveWindow(GetDlgItem(h, IDC_LOGCOPY), W - 2 * m - 2 * bw, y, bw, bh, TRUE);
    MoveWindow(GetDlgItem(h, IDC_LOGFOLDER), W - m - bw, y, bw, bh, TRUE);
}

/* New lines appear as they are logged; the view follows the end unless scrolled up. */
static void log_refresh(int force)
{
    unsigned seq = rd_agent_log_seq();
    if (!g_log || (!force && seq == g_log_seq))
        return;
    g_log_seq = seq;
    HWND e = GetDlgItem(g_log, IDC_LOGTEXT);
    SCROLLINFO si = { .cbSize = sizeof si, .fMask = SIF_ALL };
    int at_end = force || !GetScrollInfo(e, SB_VERT, &si) || si.nPos + (int)si.nPage > si.nMax;
    int first = (int)SendMessageW(e, EM_GETFIRSTVISIBLELINE, 0, 0);
    char *log = rd_agent_log(1000);
    size_t n = strlen(log), lf = 0;
    for (size_t i = 0; i < n; i++)
        lf += log[i] == '\n';
    char *crlf = malloc(n + lf + 1); /* an edit control breaks lines at \r\n */
    size_t o = 0;
    for (size_t i = 0; i < n; i++) {
        if (log[i] == '\n')
            crlf[o++] = '\r';
        crlf[o++] = log[i];
    }
    crlf[o] = 0;
    rd_agent_free(log);
    wchar_t *w = wide(crlf);
    free(crlf);
    SendMessageW(e, WM_SETREDRAW, FALSE, 0);
    SetWindowTextW(e, w);
    free(w);
    if (at_end) {
        int len = GetWindowTextLengthW(e);
        SendMessageW(e, EM_SETSEL, len, len);
        SendMessageW(e, EM_SCROLLCARET, 0, 0);
    } else {
        SendMessageW(e, EM_LINESCROLL, 0, first);
    }
    SendMessageW(e, WM_SETREDRAW, TRUE, 0);
    InvalidateRect(e, NULL, TRUE);
}

static void open_log_folder(void)
{
    wchar_t *p = wide(rd_agent_log_path()), args[700];
    swprintf(args, 700, L"/select,\"%ls\"", p); /* Explorer, with desktop.log selected */
    free(p);
    ShellExecuteW(NULL, L"open", L"explorer.exe", args, NULL, SW_SHOWNORMAL);
}

static LRESULT CALLBACK log_proc(HWND h, UINT msg, WPARAM wp, LPARAM lp)
{
    switch (msg) {
    case WM_CREATE: {
        CreateWindowExW(0, L"EDIT", L"",
                        WS_CHILD | WS_VISIBLE | WS_BORDER | WS_VSCROLL | WS_HSCROLL | ES_MULTILINE | ES_READONLY |
                            ES_AUTOVSCROLL | ES_AUTOHSCROLL,
                        0, 0, 10, 10, h, (HMENU)(INT_PTR)IDC_LOGTEXT, g_inst, NULL);
        SendDlgItemMessageW(h, IDC_LOGTEXT, EM_SETLIMITTEXT, 0, 0); /* no 32K cap */
        wchar_t *p = wide(rd_agent_log_path());
        CreateWindowExW(0, L"STATIC", p, WS_CHILD | WS_VISIBLE | SS_PATHELLIPSIS | SS_NOPREFIX, 0, 0, 10, 10, h,
                        (HMENU)(INT_PTR)IDC_LOGPATH, g_inst, NULL);
        free(p);
        CreateWindowExW(0, L"BUTTON", L"Copy", WS_CHILD | WS_VISIBLE | WS_TABSTOP | BS_PUSHBUTTON, 0, 0, 10, 10, h,
                        (HMENU)(INT_PTR)IDC_LOGCOPY, g_inst, NULL);
        CreateWindowExW(0, L"BUTTON", L"Open folder", WS_CHILD | WS_VISIBLE | WS_TABSTOP | BS_PUSHBUTTON, 0, 0, 10, 10,
                        h, (HMENU)(INT_PTR)IDC_LOGFOLDER, g_inst, NULL);
        g_log = h;
        log_fonts(h);
        return 0;
    }
    case WM_SIZE: log_layout(h); return 0;
    case WM_DPICHANGED: {
        RECT *r = (RECT *)lp;
        SetWindowPos(h, NULL, r->left, r->top, r->right - r->left, r->bottom - r->top, SWP_NOZORDER);
        log_fonts(h);
        log_layout(h);
        return 0;
    }
    case WM_TIMER: log_refresh(0); return 0;
    case WM_CTLCOLORSTATIC: /* the read-only edit and the path: on the window colour, not grey */
        SetBkColor((HDC)wp, GetSysColor(COLOR_WINDOW));
        if ((HWND)lp == GetDlgItem(h, IDC_LOGPATH))
            SetTextColor((HDC)wp, GetSysColor(COLOR_GRAYTEXT));
        return (LRESULT)GetSysColorBrush(COLOR_WINDOW);
    case WM_COMMAND:
        if (LOWORD(wp) == IDC_LOGCOPY)
            copy_log();
        else if (LOWORD(wp) == IDC_LOGFOLDER)
            open_log_folder();
        return 0;
    case WM_CLOSE:
        KillTimer(h, 1);
        ShowWindow(h, SW_HIDE);
        return 0;
    case WM_DESTROY:
        g_log = NULL;
        return 0;
    }
    return DefWindowProcW(h, msg, wp, lp);
}

static void show_log(void)
{
    if (!g_log) {
        UINT d = dpi_of(NULL);
        CreateWindowExW(0, LOG_CLASS, L"RemoDroid log", WS_OVERLAPPEDWINDOW, CW_USEDEFAULT, CW_USEDEFAULT,
                        MulDiv(840, (int)d, 96), MulDiv(500, (int)d, 96), NULL, NULL, g_inst, NULL);
        if (!g_log)
            return;
    }
    log_refresh(1);
    SetTimer(g_log, 1, 500, NULL);
    ShowWindow(g_log, SW_SHOWNORMAL);
    SetForegroundWindow(g_log);
}

/* files dropped on a window: to the viewer, whose File Transfer keeps them */
static void send_paths(char **paths, int k)
{
    wchar_t t[120];
    if (rd_agent_send_files((const char *const *)paths, k) < 0)
        swprintf(t, 120, L"Nobody is viewing this computer, so nothing was sent.");
    else
        swprintf(t, 120, k == 1 ? L"Sending 1 file to the viewer…" : L"Sending %d files to the viewer…", k);
    toast(t);
}

static void send_drop(HDROP drop)
{
    UINT n = DragQueryFileW(drop, 0xFFFFFFFF, NULL, 0);
    char **paths = calloc(n ? n : 1, sizeof *paths);
    int k = 0;
    for (UINT i = 0; i < n; i++) {
        wchar_t f[MAX_PATH * 4];
        if (DragQueryFileW(drop, i, f, MAX_PATH * 4))
            paths[k++] = utf8(f);
    }
    DragFinish(drop);
    send_paths(paths, k);
    for (int i = 0; i < k; i++)
        free(paths[i]);
    free(paths);
}

/* ---------------- the File Transfer window ----------------
 * What the viewer's browser sent here (left, white) and what was sent to it (right, green), like a
 * chat, drawn by hand: a list box can't hold rows as tall as a picture. A file drags out to Explorer
 * or the desktop, double-click opens it, right-click shows it in its folder; files dropped on the
 * window go to the viewer. */

typedef struct {
    rd_xfer_t x;
    wchar_t *path;
    int gone, stamp_y;
    RECT b;           /* the bubble, in list coordinates */
    HBITMAP thumb;    /* pictures: the shell's thumbnail */
    int tw, th;
} ft_item_t;

static HWND g_ft, g_ft_list;
static char *g_ft_text;
static ft_item_t *g_fti;
static int g_ftn, g_ft_pos, g_ft_total, g_ft_dragging;
static unsigned g_ft_seq;
static unsigned g_rx_seq; /* rd_agent_received_seq() last seen: a new file from the browser opens File Transfer */
static HFONT g_ft_name, g_ft_small, g_ft_badge;
/* files under way, drawn under the list: rd_agent_transfers_active() as shown, and parsed */
static char *g_live_text, *g_live_buf;
static rd_xfer_live_t g_live[16];
static int g_liven;

/* {bcc18b79-ba16-442f-80c4-8a59c30c463b} */
static const IID IID_ImageFactory = { 0xbcc18b79, 0xba16, 0x442f, { 0x80, 0xc4, 0x8a, 0x59, 0xc3, 0x0c, 0x46, 0x3b } };

static int ft_px(int v) { return MulDiv(v, (int)dpi_of(g_ft), 96); }

static void ft_fonts(void)
{
    NONCLIENTMETRICSW nm = { .cbSize = sizeof nm };
    SystemParametersInfoW(SPI_GETNONCLIENTMETRICS, sizeof nm, &nm, 0);
    LOGFONTW lf = nm.lfMessageFont;
    int d = (int)dpi_of(g_ft);
    HFONT *f[] = { &g_ft_name, &g_ft_small, &g_ft_badge };
    for (int i = 0; i < 3; i++)
        if (*f[i])
            DeleteObject(*f[i]);
    lf.lfHeight = -MulDiv(11, d, 72);
    g_ft_name = CreateFontIndirectW(&lf);
    lf.lfHeight = -MulDiv(9, d, 72);
    g_ft_small = CreateFontIndirectW(&lf);
    lf.lfHeight = -MulDiv(8, d, 72);
    lf.lfWeight = FW_BOLD;
    g_ft_badge = CreateFontIndirectW(&lf);
    for (int id = IDC_FTHINT; id <= IDC_FTCLEAR; id++)
        SendDlgItemMessageW(g_ft, id, WM_SETFONT, (WPARAM)g_ft_small, TRUE);
}

/* The shell's thumbnail, on the bubble's white where the picture is see-through. */
static HBITMAP ft_thumb(const wchar_t *path, int *w, int *h)
{
    IShellItem *si = NULL;
    IShellItemImageFactory *f = NULL;
    HBITMAP bm = NULL;
    if (FAILED(SHCreateItemFromParsingName(path, NULL, &IID_IShellItem, (void **)&si)))
        return NULL;
    if (SUCCEEDED(si->lpVtbl->QueryInterface(si, &IID_ImageFactory, (void **)&f))) {
        SIZE sz = { ft_px(220), ft_px(160) };
        if (FAILED(f->lpVtbl->GetImage(f, sz, SIIGBF_RESIZETOFIT | SIIGBF_THUMBNAILONLY, &bm)))
            bm = NULL;
        f->lpVtbl->Release(f);
    }
    si->lpVtbl->Release(si);
    DIBSECTION ds;
    if (!bm || (size_t)GetObjectW(bm, sizeof ds, &ds) != sizeof ds || ds.dsBm.bmBitsPixel != 32 || !ds.dsBm.bmBits) {
        if (bm)
            DeleteObject(bm);
        return NULL;
    }
    *w = ds.dsBm.bmWidth;
    *h = abs(ds.dsBm.bmHeight);
    uint8_t *p = ds.dsBm.bmBits;
    size_t n = (size_t)*w * (size_t)*h;
    int alpha = 0;
    for (size_t i = 0; i < n && !alpha; i++)
        alpha = p[i * 4 + 3] != 0;
    for (size_t i = 0; alpha && i < n; i++) /* premultiplied, over white */
        for (int c = 0; c < 3; c++)
            p[i * 4 + c] = (uint8_t)(p[i * 4 + c] + (255 - p[i * 4 + 3]));
    return bm;
}

static void ft_free(void)
{
    for (int i = 0; i < g_ftn; i++) {
        free(g_fti[i].path);
        if (g_fti[i].thumb)
            DeleteObject(g_fti[i].thumb);
    }
    free(g_fti);
    rd_agent_free(g_ft_text);
    g_fti = NULL;
    g_ft_text = NULL;
    g_ftn = 0;
}

/* Bubble places for the list's width; the scroll bar follows. */
static void ft_layout(int to_end)
{
    RECT r;
    GetClientRect(g_ft_list, &r);
    int W = r.right, y = ft_px(8), m = ft_px(16);
    for (int i = 0; i < g_ftn; i++) {
        ft_item_t *it = &g_fti[i];
        it->stamp_y = -1;
        if (it->x.stamp) {
            it->stamp_y = y + ft_px(6);
            y += ft_px(36);
        }
        int bw, bh;
        if (it->thumb) {
            bw = it->tw + ft_px(8);
            bh = it->th + ft_px(8);
        } else {
            bw = W - 2 * m - ft_px(60);
            if (bw > ft_px(310))
                bw = ft_px(310);
            bh = ft_px(80);
        }
        int x = it->x.in ? m : W - m - bw;
        SetRect(&it->b, x, y, x + bw, y + bh);
        y += bh + ft_px(12);
    }
    g_ft_total = y;
    if (to_end)
        g_ft_pos = g_ft_total;
    int max = g_ft_total - r.bottom;
    g_ft_pos = g_ft_pos > max ? max : g_ft_pos;
    g_ft_pos = g_ft_pos < 0 ? 0 : g_ft_pos;
    SCROLLINFO si = { .cbSize = sizeof si, .fMask = SIF_ALL, .nMin = 0, .nMax = g_ft_total - 1,
                      .nPage = (UINT)r.bottom, .nPos = g_ft_pos };
    SetScrollInfo(g_ft_list, SB_VERT, &si, TRUE);
    InvalidateRect(g_ft_list, NULL, FALSE);
}

static void ft_refresh(int force)
{
    unsigned seq = rd_agent_transfers_seq();
    if (!g_ft || (!force && seq == g_ft_seq))
        return;
    g_ft_seq = seq;
    ft_free();
    g_ft_text = rd_agent_transfers();
    rd_xfer_t *v;
    g_ftn = rd_xfers_parse(g_ft_text, &v);
    g_fti = calloc((size_t)(g_ftn ? g_ftn : 1), sizeof *g_fti);
    for (int i = 0; i < g_ftn; i++) {
        ft_item_t *it = &g_fti[i];
        it->x = v[i];
        it->path = wide(v[i].path);
        DWORD a = GetFileAttributesW(it->path);
        it->gone = a == INVALID_FILE_ATTRIBUTES || (a & FILE_ATTRIBUTE_DIRECTORY);
        if (!it->gone && rd_xfer_is_image(v[i].name) && i >= g_ftn - 60) /* the newest pictures as pictures */
            it->thumb = ft_thumb(it->path, &it->tw, &it->th);
    }
    free(v);
    ft_layout(1);
}

static void ft_paint(HWND h)
{
    PAINTSTRUCT ps;
    HDC wdc = BeginPaint(h, &ps);
    RECT r;
    GetClientRect(h, &r);
    HDC dc = CreateCompatibleDC(wdc);
    HBITMAP buf = CreateCompatibleBitmap(wdc, r.right, r.bottom), old = SelectObject(dc, buf);
    HBRUSH bg = CreateSolidBrush(RGB(0xED, 0xED, 0xED));
    FillRect(dc, &r, bg);
    DeleteObject(bg);
    SetBkMode(dc, TRANSPARENT);
    if (!g_ftn) {
        RECT t = { ft_px(30), ft_px(70), r.right - ft_px(30), r.bottom };
        SelectObject(dc, g_ft_name);
        SetTextColor(dc, RGB(0x88, 0x88, 0x88));
        DrawTextW(dc, L"Nothing yet.\n\nFiles the viewer sends land here, and files you drop on this window go to "
                      L"the viewer's browser.",
                  -1, &t, DT_CENTER | DT_WORDBREAK);
    }
    HDC tdc = CreateCompatibleDC(wdc);
    HGDIOBJ none = GetStockObject(NULL_PEN);
    for (int i = 0; i < g_ftn; i++) {
        ft_item_t *it = &g_fti[i];
        RECT b = it->b;
        OffsetRect(&b, 0, -g_ft_pos);
        if (b.bottom < -ft_px(40) || b.top > r.bottom + ft_px(40))
            continue;
        if (it->stamp_y >= 0) {
            char when[40];
            rd_xfer_when(it->x.ms, when, sizeof when);
            wchar_t *w = wide(when);
            RECT t = { 0, it->stamp_y - g_ft_pos, r.right, it->stamp_y - g_ft_pos + ft_px(20) };
            SelectObject(dc, g_ft_small);
            SetTextColor(dc, RGB(0x99, 0x99, 0x99));
            DrawTextW(dc, w, -1, &t, DT_CENTER | DT_SINGLELINE | DT_VCENTER);
            free(w);
        }
        COLORREF fill = it->x.in ? RGB(0xFF, 0xFF, 0xFF) : RGB(0x95, 0xEC, 0x69);
        HBRUSH br = CreateSolidBrush(fill);
        HGDIOBJ ob = SelectObject(dc, br), op = SelectObject(dc, none);
        RoundRect(dc, b.left, b.top, b.right + 1, b.bottom + 1, ft_px(8), ft_px(8));
        int ty = b.top + ft_px(16), tx = it->x.in ? b.left : b.right, s = it->x.in ? -1 : 1;
        POINT tail[3] = { { tx, ty }, { tx + s * ft_px(6), ty + ft_px(6) }, { tx, ty + ft_px(12) } };
        Polygon(dc, tail, 3);
        SelectObject(dc, op);
        SelectObject(dc, ob);
        DeleteObject(br);
        if (it->thumb) {
            HGDIOBJ ot = SelectObject(tdc, it->thumb);
            BitBlt(dc, b.left + ft_px(4), b.top + ft_px(4), it->tw, it->th, tdc, 0, 0, SRCCOPY);
            SelectObject(tdc, ot);
            continue;
        }
        int bw = ft_px(40), bh = ft_px(50), pad = ft_px(14);
        RECT badge = { b.right - pad - bw, b.top + (b.bottom - b.top - bh) / 2, b.right - pad, 0 };
        badge.bottom = badge.top + bh;
        wchar_t *nm = wide(it->x.name);
        RECT t = { b.left + pad, b.top + ft_px(12), badge.left - ft_px(12), b.top + ft_px(12) };
        SelectObject(dc, g_ft_name);
        TEXTMETRICW tm;
        GetTextMetricsW(dc, &tm);
        t.bottom = t.top + 2 * tm.tmHeight;
        SetTextColor(dc, it->gone ? RGB(0x99, 0x99, 0x99) : RGB(0x19, 0x19, 0x19));
        DrawTextW(dc, nm, -1, &t, DT_WORDBREAK | DT_EDITCONTROL | DT_END_ELLIPSIS | DT_NOPREFIX);
        free(nm);
        char sz[64], line[120];
        rd_xfer_size(it->x.size, sz, sizeof sz);
        snprintf(line, sizeof line, "%s%s", sz, it->gone ? " · moved or deleted" : "");
        wchar_t *w = wide(line);
        RECT m = { t.left, t.bottom + ft_px(4), t.right + ft_px(12), b.bottom - ft_px(6) };
        SelectObject(dc, g_ft_small);
        SetTextColor(dc, it->x.in ? RGB(0x99, 0x99, 0x99) : RGB(0x4E, 0x8A, 0x35));
        DrawTextW(dc, w, -1, &m, DT_SINGLELINE | DT_END_ELLIPSIS | DT_NOPREFIX);
        free(w);
        char ext[8];
        unsigned rgb;
        rd_xfer_badge(it->x.name, ext, sizeof ext, &rgb);
        br = CreateSolidBrush(it->gone ? RGB(0xBB, 0xBB, 0xBB) : RGB(rgb >> 16, (rgb >> 8) & 0xFF, rgb & 0xFF));
        ob = SelectObject(dc, br);
        op = SelectObject(dc, none);
        RoundRect(dc, badge.left, badge.top, badge.right + 1, badge.bottom + 1, ft_px(6), ft_px(6));
        SelectObject(dc, op);
        SelectObject(dc, ob);
        DeleteObject(br);
        w = wide(ext);
        badge.top += bh / 3;
        SelectObject(dc, g_ft_badge);
        SetTextColor(dc, RGB(0xFF, 0xFF, 0xFF));
        DrawTextW(dc, w, -1, &badge, DT_CENTER | DT_SINGLELINE | DT_VCENTER | DT_NOPREFIX);
        free(w);
    }
    DeleteDC(tdc);
    BitBlt(wdc, 0, 0, r.right, r.bottom, dc, 0, 0, SRCCOPY);
    SelectObject(dc, old);
    DeleteObject(buf);
    DeleteDC(dc);
    EndPaint(h, &ps);
}

static int ft_hit(int x, int y)
{
    POINT p = { x, y + g_ft_pos };
    for (int i = 0; i < g_ftn; i++)
        if (PtInRect(&g_fti[i].b, p))
            return i;
    return -1;
}

static void ft_open(int i, int folder)
{
    if (i < 0 || i >= g_ftn)
        return;
    if (g_fti[i].gone) {
        toast(L"That file is no longer there.");
        return;
    }
    if (folder) {
        wchar_t args[MAX_PATH * 4 + 16];
        swprintf(args, MAX_PATH * 4 + 16, L"/select,\"%ls\"", g_fti[i].path);
        ShellExecuteW(NULL, L"open", L"explorer.exe", args, NULL, SW_SHOWNORMAL);
    } else {
        ShellExecuteW(NULL, L"open", g_fti[i].path, NULL, NULL, SW_SHOWNORMAL);
    }
}

/* The file itself, as Explorer would drag it: copied wherever it's dropped. */
static void ft_drag(int i)
{
    IShellItem *si = NULL;
    IDataObject *data = NULL;
    if (FAILED(SHCreateItemFromParsingName(g_fti[i].path, NULL, &IID_IShellItem, (void **)&si)))
        return;
    if (SUCCEEDED(si->lpVtbl->BindToHandler(si, NULL, &BHID_DataObject, &IID_IDataObject, (void **)&data))) {
        DWORD effect = 0;
        g_ft_dragging = 1;
        SHDoDragDrop(g_ft, data, NULL, DROPEFFECT_COPY, &effect);
        PostMessageW(g_ft, WM_FTDRAGGED, 0, 0); /* after a drop on this window, which isn't a send */
        data->lpVtbl->Release(data);
    }
    si->lpVtbl->Release(si);
}

static void ft_scroll_to(int pos)
{
    RECT r;
    GetClientRect(g_ft_list, &r);
    int max = g_ft_total - r.bottom;
    pos = pos > max ? max : pos;
    pos = pos < 0 ? 0 : pos;
    if (pos == g_ft_pos)
        return;
    g_ft_pos = pos;
    SetScrollPos(g_ft_list, SB_VERT, pos, TRUE);
    InvalidateRect(g_ft_list, NULL, FALSE);
}

static LRESULT CALLBACK ft_list_proc(HWND h, UINT msg, WPARAM wp, LPARAM lp)
{
    switch (msg) {
    case WM_PAINT: ft_paint(h); return 0;
    case WM_ERASEBKGND: return 1;
    case WM_SIZE: ft_layout(0); return 0;
    case WM_MOUSEWHEEL: ft_scroll_to(g_ft_pos - GET_WHEEL_DELTA_WPARAM(wp) * ft_px(60) / WHEEL_DELTA); return 0;
    case WM_VSCROLL: {
        SCROLLINFO si = { .cbSize = sizeof si, .fMask = SIF_ALL };
        GetScrollInfo(h, SB_VERT, &si);
        int p = g_ft_pos;
        switch (LOWORD(wp)) {
        case SB_LINEUP: p -= ft_px(40); break;
        case SB_LINEDOWN: p += ft_px(40); break;
        case SB_PAGEUP: p -= (int)si.nPage; break;
        case SB_PAGEDOWN: p += (int)si.nPage; break;
        case SB_THUMBTRACK:
        case SB_THUMBPOSITION: p = si.nTrackPos; break;
        case SB_TOP: p = 0; break;
        case SB_BOTTOM: p = g_ft_total; break;
        }
        ft_scroll_to(p);
        return 0;
    }
    case WM_LBUTTONDOWN: {
        SetFocus(h);
        int i = ft_hit(GET_X_LPARAM(lp), GET_Y_LPARAM(lp));
        POINT pt = { GET_X_LPARAM(lp), GET_Y_LPARAM(lp) };
        ClientToScreen(h, &pt);
        if (i >= 0 && !g_fti[i].gone && DragDetect(h, pt))
            ft_drag(i);
        return 0;
    }
    case WM_LBUTTONDBLCLK: ft_open(ft_hit(GET_X_LPARAM(lp), GET_Y_LPARAM(lp)), 0); return 0;
    case WM_CONTEXTMENU: {
        POINT pt = { GET_X_LPARAM(lp), GET_Y_LPARAM(lp) }, c = pt;
        ScreenToClient(h, &c);
        int i = ft_hit(c.x, c.y);
        if (i < 0 || g_fti[i].gone)
            return 0;
        HMENU m = CreatePopupMenu();
        AppendMenuW(m, MF_STRING, ID_FTOPEN, L"Open");
        AppendMenuW(m, MF_STRING, ID_FTFOLDER, L"Show in folder");
        int cmd = TrackPopupMenu(m, TPM_RETURNCMD | TPM_RIGHTBUTTON, pt.x, pt.y, 0, h, NULL);
        DestroyMenu(m);
        if (cmd)
            ft_open(i, cmd == ID_FTFOLDER);
        return 0;
    }
    case WM_SETCURSOR:
        if (LOWORD(lp) == HTCLIENT) {
            POINT p;
            GetCursorPos(&p);
            ScreenToClient(h, &p);
            int i = ft_hit(p.x, p.y);
            SetCursor(LoadCursorW(NULL, (LPCWSTR)(i >= 0 && !g_fti[i].gone ? IDC_HAND : IDC_ARROW)));
            return TRUE;
        }
        break;
    case WM_DROPFILES: return SendMessageW(GetParent(h), msg, wp, lp);
    }
    return DefWindowProcW(h, msg, wp, lp);
}

static int ft_live_h(void) { return g_liven ? g_liven * ft_px(46) + ft_px(10) : 0; }

static void ft_bar_layout(HWND h)
{
    RECT r;
    GetClientRect(h, &r);
    int m = ft_px(10), bh = ft_px(30), bar = bh + 2 * m, y = r.bottom - bar + m;
    MoveWindow(g_ft_list, 0, 0, r.right, r.bottom - bar - ft_live_h(), TRUE);
    InvalidateRect(h, NULL, TRUE);
    MoveWindow(GetDlgItem(h, IDC_FTCLEAR), r.right - m - ft_px(70), y, ft_px(70), bh, TRUE);
    MoveWindow(GetDlgItem(h, IDC_FTSEND), r.right - 2 * m - ft_px(170), y, ft_px(100), bh, TRUE);
    MoveWindow(GetDlgItem(h, IDC_FTHINT), m, y + ft_px(7), r.right - 4 * m - ft_px(170), bh - ft_px(7), TRUE);
}

static void ft_choose(HWND h)
{
    enum { CAP = 32768 };
    wchar_t *buf = calloc(CAP, sizeof *buf);
    OPENFILENAMEW of = { .lStructSize = sizeof of, .hwndOwner = h, .lpstrFile = buf, .nMaxFile = CAP,
                         .lpstrTitle = L"Send to the viewer",
                         .Flags = OFN_ALLOWMULTISELECT | OFN_EXPLORER | OFN_FILEMUSTEXIST | OFN_HIDEREADONLY };
    if (GetOpenFileNameW(&of)) {
        /* one file: its path; several: the folder, then each name */
        char *paths[256];
        int k = 0;
        const wchar_t *dir = buf, *name = buf + wcslen(buf) + 1;
        if (!*name)
            paths[k++] = utf8(buf);
        for (; *name && k < 256; name += wcslen(name) + 1) {
            wchar_t full[MAX_PATH * 4];
            swprintf(full, MAX_PATH * 4, L"%ls\\%ls", dir, name);
            paths[k++] = utf8(full);
        }
        send_paths(paths, k);
        for (int i = 0; i < k; i++)
            free(paths[i]);
    }
    free(buf);
}

/* Files under way: when the list of them changes, the rows under the list are drawn again. */
static void ft_live_refresh(void)
{
    char *t = rd_agent_transfers_active();
    if (!g_ft || !t || (g_live_text && !strcmp(t, g_live_text))) {
        free(t);
        return;
    }
    int was = g_liven;
    free(g_live_text);
    free(g_live_buf);
    g_live_text = t;
    size_t n = strlen(t) + 1;
    g_live_buf = malloc(n);
    memcpy(g_live_buf, t, n);
    g_liven = rd_xfers_live_parse(g_live_buf, g_live, 16);
    if (g_liven != was)
        ft_bar_layout(g_ft);
    else
        InvalidateRect(g_ft, NULL, TRUE);
}

/* each: ↓ or ↑ and the name, how much of how much and how fast on the right, a bar under them */
static void ft_live_paint(HWND h)
{
    PAINTSTRUCT ps;
    HDC dc = BeginPaint(h, &ps);
    RECT r;
    GetClientRect(h, &r);
    int m = ft_px(10), bar = ft_px(30) + 2 * m, y = r.bottom - bar - ft_live_h() + ft_px(8);
    SetBkMode(dc, TRANSPARENT);
    HFONT of = SelectObject(dc, g_ft_small);
    for (int i = 0; i < g_liven; i++, y += ft_px(46)) {
        rd_xfer_live_t *x = &g_live[i];
        char how[120], *label = malloc(strlen(x->name) + 8);
        rd_xfer_live_text(x, how, sizeof how);
        sprintf(label, "%s %s", x->in ? "\xE2\x86\x93" : "\xE2\x86\x91", x->name); /* ↓ coming, ↑ going */
        wchar_t *wl = wide(label), *wh = wide(how);
        SIZE hs = { 0 };
        GetTextExtentPoint32W(dc, wh, (int)wcslen(wh), &hs);
        RECT tr = { m, y, r.right - m, y + ft_px(20) };
        SetTextColor(dc, GetSysColor(COLOR_GRAYTEXT));
        DrawTextW(dc, wh, -1, &tr, DT_SINGLELINE | DT_RIGHT | DT_NOPREFIX);
        tr.right -= hs.cx + m;
        SetTextColor(dc, GetSysColor(COLOR_WINDOWTEXT));
        DrawTextW(dc, wl, -1, &tr, DT_SINGLELINE | DT_LEFT | DT_END_ELLIPSIS | DT_NOPREFIX);
        RECT pb = { m, y + ft_px(24), r.right - m, y + ft_px(30) };
        HBRUSH back = CreateSolidBrush(RGB(0xDD, 0xDD, 0xDD)), fill = CreateSolidBrush(RGB(0x07, 0xC1, 0x60));
        FillRect(dc, &pb, back);
        pb.right = pb.left + (LONG)((pb.right - pb.left) * rd_xfer_live_frac(x));
        FillRect(dc, &pb, fill);
        DeleteObject(back);
        DeleteObject(fill);
        free(label);
        free(wl);
        free(wh);
    }
    SelectObject(dc, of);
    EndPaint(h, &ps);
}

static LRESULT CALLBACK ft_proc(HWND h, UINT msg, WPARAM wp, LPARAM lp)
{
    switch (msg) {
    case WM_CREATE:
        g_ft = h;
        g_ft_list = CreateWindowExW(0, FTLIST_CLASS, L"", WS_CHILD | WS_VISIBLE | WS_VSCROLL | WS_TABSTOP, 0, 0, 10, 10,
                                    h, (HMENU)(INT_PTR)IDC_FTLIST, g_inst, NULL);
        CreateWindowExW(0, L"STATIC", L"Drop files here to send them to the viewer",
                        WS_CHILD | WS_VISIBLE | SS_ENDELLIPSIS | SS_NOPREFIX, 0, 0, 10, 10, h,
                        (HMENU)(INT_PTR)IDC_FTHINT, g_inst, NULL);
        CreateWindowExW(0, L"BUTTON", L"Send files…", WS_CHILD | WS_VISIBLE | WS_TABSTOP | BS_PUSHBUTTON, 0, 0, 10, 10,
                        h, (HMENU)(INT_PTR)IDC_FTSEND, g_inst, NULL);
        CreateWindowExW(0, L"BUTTON", L"Clear", WS_CHILD | WS_VISIBLE | WS_TABSTOP | BS_PUSHBUTTON, 0, 0, 10, 10, h,
                        (HMENU)(INT_PTR)IDC_FTCLEAR, g_inst, NULL);
        DragAcceptFiles(h, TRUE);
        DragAcceptFiles(g_ft_list, TRUE);
        ChangeWindowMessageFilterEx(h, WM_DROPFILES, MSGFLT_ALLOW, NULL);
        ChangeWindowMessageFilterEx(h, 0x0049 /* WM_COPYGLOBALDATA */, MSGFLT_ALLOW, NULL);
        ChangeWindowMessageFilterEx(g_ft_list, WM_DROPFILES, MSGFLT_ALLOW, NULL);
        ChangeWindowMessageFilterEx(g_ft_list, 0x0049 /* WM_COPYGLOBALDATA */, MSGFLT_ALLOW, NULL);
        ft_fonts();
        return 0;
    case WM_SIZE: ft_bar_layout(h); return 0;
    case WM_DPICHANGED: {
        RECT *r = (RECT *)lp;
        SetWindowPos(h, NULL, r->left, r->top, r->right - r->left, r->bottom - r->top, SWP_NOZORDER);
        ft_fonts();
        ft_refresh(1); /* thumbnails at the new size */
        ft_bar_layout(h);
        return 0;
    }
    case WM_TIMER:
        ft_refresh(0);
        ft_live_refresh();
        return 0;
    case WM_PAINT: ft_live_paint(h); return 0;
    case WM_CTLCOLORSTATIC:
        SetBkMode((HDC)wp, TRANSPARENT);
        SetTextColor((HDC)wp, GetSysColor(COLOR_GRAYTEXT));
        return (LRESULT)GetSysColorBrush(COLOR_WINDOW);
    case WM_COMMAND:
        if (LOWORD(wp) == IDC_FTSEND)
            ft_choose(h);
        else if (LOWORD(wp) == IDC_FTCLEAR &&
                 MessageBoxW(h, L"Clear the list? The files themselves stay where they are.", L"File Transfer",
                             MB_OKCANCEL | MB_ICONQUESTION) == IDOK) {
            rd_agent_transfers_clear();
            ft_refresh(1);
        }
        return 0;
    case WM_DROPFILES:
        if (g_ft_dragging) /* a file from this list, dropped back on it */
            DragFinish((HDROP)wp);
        else
            send_drop((HDROP)wp);
        return 0;
    case WM_FTDRAGGED: g_ft_dragging = 0; return 0;
    case WM_CLOSE:
        KillTimer(h, 1);
        ShowWindow(h, SW_HIDE);
        return 0;
    case WM_DESTROY:
        ft_free();
        free(g_live_text);
        free(g_live_buf);
        g_live_text = g_live_buf = NULL;
        g_liven = 0;
        g_ft = g_ft_list = NULL;
        return 0;
    }
    return DefWindowProcW(h, msg, wp, lp);
}

static void show_files(void)
{
    if (!g_ft) {
        UINT d = dpi_of(NULL);
        CreateWindowExW(0, FT_CLASS, L"File Transfer", WS_OVERLAPPEDWINDOW, CW_USEDEFAULT, CW_USEDEFAULT,
                        MulDiv(480, (int)d, 96), MulDiv(640, (int)d, 96), NULL, NULL, g_inst, NULL);
        if (!g_ft)
            return;
    }
    ShowWindow(g_ft, SW_SHOWNORMAL);
    ft_refresh(1);
    ft_live_refresh();
    SetTimer(g_ft, 1, 700, NULL);
    SetForegroundWindow(g_ft);
}

static void on_paired(void *ud, int ok, const char *msg);

static void start_pair(void)
{
    char *line = text_of(IDC_LINE), *name = text_of(IDC_NAME);
    const char *bad = rd_agent_pair_line(line, name, on_paired, NULL);
    g_pairing = !bad;
    g_pair_msg[0] = 0;
    if (bad) {
        wchar_t *w = wide(bad);
        swprintf(g_pair_msg, 300, L"Pairing failed: %ls", w);
        free(w);
    }
    free(line);
    free(name);
    layout();
}

static LRESULT CALLBACK win_proc(HWND h, UINT msg, WPARAM wp, LPARAM lp)
{
    switch (msg) {
    case WM_CREATE: {
        g_win = h;
        for (size_t i = 0; i < sizeof CTLS / sizeof CTLS[0]; i++)
            CreateWindowExW(0, CTLS[i].cls, CTLS[i].text, WS_CHILD | CTLS[i].style, 0, 0, 10, 10, h,
                            (HMENU)(INT_PTR)CTLS[i].id, g_inst, NULL);
        wchar_t host[64];
        DWORD n = 64;
        if (GetComputerNameW(host, &n))
            SetDlgItemTextW(h, IDC_NAME, host);
        SendDlgItemMessageW(h, IDC_LINE, EM_SETCUEBANNER, TRUE, (LPARAM)L"remodroid enroll --panel https://… --code XXXX-XXXX");
        DragAcceptFiles(h, TRUE);
        ChangeWindowMessageFilterEx(h, WM_DROPFILES, MSGFLT_ALLOW, NULL);
        ChangeWindowMessageFilterEx(h, 0x0049 /* WM_COPYGLOBALDATA */, MSGFLT_ALLOW, NULL);
        set_fonts();
        layout();
        return 0;
    }
    case WM_DPICHANGED: {
        RECT *r = (RECT *)lp;
        SetWindowPos(h, NULL, r->left, r->top, r->right - r->left, r->bottom - r->top, SWP_NOZORDER);
        set_fonts();
        layout();
        return 0;
    }
    case WM_CTLCOLORSTATIC:
        SetBkMode((HDC)wp, TRANSPARENT);
        if ((HWND)lp == GetDlgItem(h, IDC_STATE) && (g_st.problem[0] || g_pair_msg[0]))
            SetTextColor((HDC)wp, RGB(0xB4, 0x23, 0x18));
        return (LRESULT)GetSysColorBrush(COLOR_WINDOW);
    case WM_COMMAND:
        switch (LOWORD(wp)) {
        case IDC_PAIR:
            if (g_st.state == RD_UNPAIRED && !g_pairing)
                start_pair();
            return 0;
        case IDC_UNPAIR:
            if (MessageBoxW(h, L"Unpair this computer? Viewers can't reach it until you pair it again.", L"RemoDroid",
                            MB_OKCANCEL | MB_ICONQUESTION) == IDOK)
                rd_agent_unpair();
            return 0;
        case IDC_OPENPANEL: open_panel(); return 0;
        case IDC_DISC: rd_agent_end_session(); return 0;
        case IDC_VIEWONLY:
            rd_agent_set("desktop.view_only", IsDlgButtonChecked(h, IDC_VIEWONLY) ? "true" : "false");
            return 0;
        case IDC_LOGIN: set_login_ui(IsDlgButtonChecked(h, IDC_LOGIN) == BST_CHECKED); return 0;
        case IDC_SHOWLOG: show_log(); return 0;
        case IDC_FILES: show_files(); return 0;
        }
        break;
    case WM_DROPFILES: send_drop((HDROP)wp); return 0;
    case WM_CLOSE:
        ShowWindow(h, SW_HIDE);
        return 0;
    case WM_DESTROY:
        g_win = NULL;
        return 0;
    }
    return DefWindowProcW(h, msg, wp, lp);
}

static void show_window(void)
{
    if (!g_win) {
        RECT wa;
        SystemParametersInfoW(SPI_GETWORKAREA, 0, &wa, 0);
        CreateWindowExW(0, WIN_CLASS, L"RemoDroid", WS_OVERLAPPED | WS_CAPTION | WS_SYSMENU | WS_MINIMIZEBOX,
                        wa.right - 520, wa.bottom - 460, 440, 400, NULL, NULL, g_inst, NULL);
    }
    layout();
    ShowWindow(g_win, SW_SHOWNORMAL);
    SetForegroundWindow(g_win);
    if (g_st.state == RD_UNPAIRED)
        SetFocus(GetDlgItem(g_win, IDC_LINE));
}

/* ---------------- agent callbacks (agent thread → posted here) ---------------- */

static void on_status(void *ud, const rd_status_t *s)
{
    rd_status_t *c = malloc(sizeof *c);
    *c = *s;
    PostMessageW(g_tray, WM_STATUS, 0, (LPARAM)c);
}

static void on_paired(void *ud, int ok, const char *msg) { PostMessageW(g_tray, WM_PAIRED, ok, (LPARAM)wide(msg)); }
static void on_confirm(void *ud, const char *viewer) { PostMessageW(g_tray, WM_CONFIRM, 0, (LPARAM)wide(viewer)); }
static void on_notify(void *ud, const char *text) { PostMessageW(g_tray, WM_TOAST, 0, (LPARAM)wide(text)); }

static LRESULT CALLBACK tray_proc(HWND h, UINT msg, WPARAM wp, LPARAM lp)
{
    if (WM_TASKBARCREATED && msg == WM_TASKBARCREATED) { /* Explorer restarted: the icon is gone */
        tray_update(1);
        return 0;
    }
    switch (msg) {
    case WM_TRAY:
        switch (LOWORD(lp)) {
        case WM_CONTEXTMENU:
            tray_menu(GET_X_LPARAM(wp), GET_Y_LPARAM(wp)); /* NOTIFYICON_VERSION_4: the anchor point */
            break;
        case NIN_SELECT:
        case NIN_KEYSELECT:
        case WM_LBUTTONUP:
            show_window();
            break;
        }
        return 0;
    case WM_STATUS: {
        rd_status_t *s = (rd_status_t *)lp;
        int was = g_st.state;
        g_st = *s;
        free(s);
        if (was == RD_UNPAIRED && g_st.state != RD_UNPAIRED)
            g_pair_msg[0] = 0;
        tray_update(0);
        layout();
        return 0;
    }
    case WM_PAIRED: {
        wchar_t *m = (wchar_t *)lp;
        g_pairing = 0;
        if (wp)
            swprintf(g_pair_msg, 300, L"Paired as \"%ls\".", m);
        else
            swprintf(g_pair_msg, 300, L"Pairing failed: %ls", m);
        free(m);
        layout();
        if (wp)
            toast(g_pair_msg);
        return 0;
    }
    case WM_CONFIRM: {
        wchar_t *v = (wchar_t *)lp, q[300];
        swprintf(q, 300, L"%ls wants to see and control this computer.\n\nAllow?", v);
        free(v);
        int r = MessageBoxW(NULL, q, L"RemoDroid", MB_YESNO | MB_ICONQUESTION | MB_DEFBUTTON2 | MB_TOPMOST | MB_SETFOREGROUND);
        rd_agent_confirm(r == IDYES);
        return 0;
    }
    case WM_TOAST: {
        wchar_t *t = (wchar_t *)lp;
        toast(t);
        free(t);
        return 0;
    }
    case WM_SHOWWIN:
        show_window();
        return 0;
    case WM_TIMER: { /* a file from the browser: File Transfer opens with it, as a chat would */
        unsigned r = rd_agent_received_seq();
        if (r != g_rx_seq) {
            g_rx_seq = r;
            show_files();
        }
        return 0;
    }
    case WM_CLOSE:
        rd_agent_stop();
        Shell_NotifyIconW(NIM_DELETE, &g_nid);
        if (g_win)
            DestroyWindow(g_win);
        DestroyWindow(h);
        return 0;
    case WM_DESTROY:
        PostQuitMessage(0);
        return 0;
    }
    return DefWindowProcW(h, msg, wp, lp);
}

/* Records where remodroid-desktopd.exe and desktop.ini live so RemoDroidInput can start a pre-login
 * agent on the boot logon screen before anyone signs in. Best-effort (needs admin, which we have). */
static void register_prelogin_cfg(const char *conf_path)
{
    wchar_t exe[MAX_PATH], *slash;
    if (!GetModuleFileNameW(NULL, exe, MAX_PATH))
        return;
    if ((slash = wcsrchr(exe, L'\\')))
        wcscpy(slash + 1, L"remodroid-desktopd.exe");
    const char *cp = conf_path && *conf_path ? conf_path : rd_agent_default_conf();
    wchar_t *wconf = wide(cp);
    HKEY k = NULL;
    if (RegCreateKeyExW(HKEY_LOCAL_MACHINE, L"Software\\RemoDroid", 0, NULL, 0, KEY_SET_VALUE, NULL, &k, NULL) ==
        ERROR_SUCCESS) {
        RegSetValueExW(k, L"AgentExe", 0, REG_SZ, (const BYTE *)exe, (DWORD)((wcslen(exe) + 1) * sizeof(wchar_t)));
        RegSetValueExW(k, L"AgentConf", 0, REG_SZ, (const BYTE *)wconf,
                       (DWORD)((wcslen(wconf) + 1) * sizeof(wchar_t)));
        RegCloseKey(k);
    }
    free(wconf);
}

int WINAPI wWinMain(HINSTANCE inst, HINSTANCE prev, PWSTR cmdline, int show)
{
    g_inst = inst;
    OleInitialize(NULL); /* dragging files out of File Transfer */
    int background = wcsstr(cmdline, L"--background") != NULL;
    char *conf = NULL;
    const wchar_t *c = wcsstr(cmdline, L"--conf ");
    if (c) {
        wchar_t path[MAX_PATH];
        swscanf(c + 7, L"%259ls", path);
        conf = utf8(path);
    }
    /* one instance: a second start shows the first one's window */
    HANDLE mtx = CreateMutexW(NULL, TRUE, L"Local\\RemoDroidDesktop");
    if (GetLastError() == ERROR_ALREADY_EXISTS) {
        HWND other = FindWindowW(TRAY_CLASS, NULL);
        if (other)
            PostMessageW(other, WM_SHOWWIN, 0, 0);
        return 0;
    }
    /* tells the RemoDroidInput service that the interactive tray app is running (hands off pre-login agent) */
    HANDLE gmtx = CreateMutexW(NULL, TRUE, L"Global\\RemoDroidTray");
    WNDCLASSW tc = { .lpfnWndProc = tray_proc, .hInstance = inst, .lpszClassName = TRAY_CLASS };
    RegisterClassW(&tc);
    WNDCLASSW wc = { .lpfnWndProc = win_proc, .hInstance = inst, .lpszClassName = WIN_CLASS,
                     .hCursor = LoadCursorW(NULL, (LPCWSTR)IDC_ARROW), .hbrBackground = GetSysColorBrush(COLOR_WINDOW),
                     .hIcon = LoadIconW(inst, L"APP") };
    RegisterClassW(&wc);
    WNDCLASSW lc = wc;
    lc.lpfnWndProc = log_proc;
    lc.lpszClassName = LOG_CLASS;
    RegisterClassW(&lc);
    WNDCLASSW fc = wc;
    fc.lpfnWndProc = ft_proc;
    fc.lpszClassName = FT_CLASS;
    RegisterClassW(&fc);
    WNDCLASSW flc = { .style = CS_DBLCLKS, .lpfnWndProc = ft_list_proc, .hInstance = inst, .lpszClassName = FTLIST_CLASS,
                      .hCursor = LoadCursorW(NULL, (LPCWSTR)IDC_ARROW) };
    RegisterClassW(&flc);
    WM_TASKBARCREATED = RegisterWindowMessageW(L"TaskbarCreated");
    g_tray = CreateWindowExW(0, TRAY_CLASS, L"RemoDroid", 0, 0, 0, 0, 0, NULL, NULL, inst, NULL);
    int sz = GetSystemMetrics(SM_CXSMICON) * (int)dpi_of(NULL) / 96;
    if (sz < 16)
        sz = 16;
    g_icons[0] = make_icon(sz, RD_ICON_OFF);
    g_icons[1] = make_icon(sz, RD_ICON_ON);
    g_icons[2] = make_icon(sz, RD_ICON_LIVE);
    g_st.state = RD_STOPPED;
    tray_update(1);
    rd_agent_cb_t cb = { on_status, on_confirm, on_notify };
    if (rd_agent_start(conf, cb, NULL) < 0) {
        MessageBoxW(NULL, L"RemoDroid could not start. See desktop.log in %APPDATA%\\RemoDroid.", L"RemoDroid",
                    MB_OK | MB_ICONERROR);
        Shell_NotifyIconW(NIM_DELETE, &g_nid);
        return 1;
    }
    rd_agent_status(&g_st);
    register_prelogin_cfg(conf);
    tray_update(0);
    g_rx_seq = rd_agent_received_seq();
    SetTimer(g_tray, 1, 700, NULL);
    if (!background || g_st.state == RD_UNPAIRED)
        show_window();
    MSG m;
    while (GetMessageW(&m, NULL, 0, 0) > 0) {
        if (g_win && IsDialogMessageW(g_win, &m)) /* Tab between fields, Enter presses Pair */
            continue;
        TranslateMessage(&m);
        DispatchMessageW(&m);
    }
    free(conf);
    if (gmtx) {
        ReleaseMutex(gmtx);
        CloseHandle(gmtx);
    }
    ReleaseMutex(mtx);
    return 0;
}
