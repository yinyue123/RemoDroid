#!/usr/bin/env python3
"""
Lightweight YouTube Music bridge for music using ytmusicapi.
Supports both unauthenticated search and authenticated library access (Liked Songs, Playlists)
using a single uploaded Netscape cookies.txt or raw Cookie header string.
"""
import hashlib
import json
import os
import re
import subprocess
import sys
import time

import requests

try:
    from ytmusicapi import YTMusic
except ImportError:
    print(json.dumps({"error": "ytmusicapi not installed"}))
    sys.exit(1)


def parse_duration(dur_str):
    if isinstance(dur_str, (int, float)):
        return int(dur_str)
    if not dur_str or not isinstance(dur_str, str):
        return 0
    parts = dur_str.strip().split(":")
    try:
        nums = [int(p) for p in parts]
        if len(nums) == 2:
            return nums[0] * 60 + nums[1]
        if len(nums) == 3:
            return nums[0] * 3600 + nums[1] * 60 + nums[2]
    except ValueError:
        pass
    return 0


def pick_thumbnail(item):
    thumbs = item.get("thumbnails") or []
    if isinstance(thumbs, list) and thumbs:
        return thumbs[-1].get("url", "")
    return ""


def normalize_track(item):
    vid = item.get("videoId")
    if not vid:
        return None
    artists = item.get("artists") or []
    artist_names = [a.get("name", "") for a in artists if isinstance(a, dict) and a.get("name")]
    album_obj = item.get("album")
    album = album_obj.get("name", "") if isinstance(album_obj, dict) else ""
    dur = item.get("duration_seconds")
    if not dur:
        dur = parse_duration(item.get("duration") or item.get("length"))
    return {
        "id": vid,
        "title": item.get("title") or vid,
        "artist": ", ".join(artist_names) or "Unknown Artist",
        "album": album,
        "duration": int(dur or 0),
        "thumbnail": pick_thumbnail(item),
    }


def normalize_shelf_item(item):
    if not isinstance(item, dict):
        return None
    title = item.get("title") or item.get("artist") or item.get("name") or ""
    thumb = pick_thumbnail(item)
    artists = item.get("artists") or []
    artist_names = [a.get("name", "") for a in artists if isinstance(a, dict) and a.get("name")]
    artist_str = ", ".join(artist_names)

    vid = item.get("videoId")
    if vid:
        album_obj = item.get("album")
        album = album_obj.get("name", "") if isinstance(album_obj, dict) else ""
        dur = item.get("duration_seconds") or parse_duration(item.get("duration") or item.get("length"))
        sub = artist_str or item.get("views") or ""
        return {
            "kind": "track",
            "id": vid,
            "title": title or vid,
            "subtitle": sub,
            "artist": artist_str or "Unknown Artist",
            "album": album,
            "duration": int(dur or 0),
            "thumbnail": thumb,
        }

    bid = item.get("browseId") or ""
    if bid.startswith("MPSP"):
        # Skip podcast shows
        return None
    if bid.startswith("MPREb_"):
        sub = " · ".join([x for x in (item.get("type") or "Album", artist_str, str(item.get("year") or "")) if x])
        return {
            "kind": "album",
            "id": bid,
            "title": title or bid,
            "subtitle": sub,
            "artist": artist_str,
            "thumbnail": thumb,
        }
    if bid.startswith("UC") or bid.startswith("MPLA"):
        canon = bid[4:] if bid.startswith("MPLA") else bid
        sub = str(item.get("subscribers") or "Artist")
        return {
            "kind": "artist",
            "id": canon,
            "title": title or canon,
            "subtitle": sub,
            "thumbnail": thumb,
        }

    pid = item.get("playlistId") or ""
    if not pid and (bid.startswith("VL") or bid.startswith("PL") or bid.startswith("RD")):
        pid = bid[2:] if bid.startswith("VL") else bid
    if pid:
        sub = item.get("description") or artist_str or (str(item.get("count") or "") + " tracks" if item.get("count") else "Playlist")
        return {
            "kind": "playlist",
            "id": pid,
            "title": title or pid,
            "subtitle": sub,
            "thumbnail": thumb,
        }
    return None


def extract_cookie_header(raw_text):
    """Accept either Netscape cookies.txt or a raw 'Cookie: ...' / 'k=v; k2=v2' header."""
    lines = [l.strip() for l in raw_text.splitlines() if l.strip()]
    if not lines:
        return ""

    # Check if Netscape cookies.txt format (tab-separated >= 7 columns)
    pairs = {}
    is_netscape = any(
        (not l.startswith("#") or l.startswith("#HttpOnly_")) and len(l.split("\t")) >= 7
        for l in lines
    )
    if is_netscape:
        for l in lines:
            if l.startswith("#HttpOnly_"):
                l = l[len("#HttpOnly_"):]
            elif l.startswith("#"):
                continue
            cols = l.split("\t")
            if len(cols) < 7:
                continue
            domain = cols[0].lower()
            name = cols[5].strip()
            value = cols[6].strip()
            if any(d in domain for d in ("youtube.com", "google.com")):
                if name:
                    pairs[name] = value
        return "; ".join(f"{k}={v}" for k, v in pairs.items())

    # Raw Cookie header
    joined = " ".join(lines)
    if joined.lower().startswith("cookie:"):
        joined = joined[len("cookie:"):].strip()
    return joined


def write_netscape_from_raw(raw_text, netscape_path):
    """If the user pasted a raw Cookie header, also synthesize a Netscape cookies.txt for yt-dlp."""
    lines = [l.strip() for l in raw_text.splitlines() if l.strip()]
    is_netscape = any(
        (not l.startswith("#") or l.startswith("#HttpOnly_")) and len(l.split("\t")) >= 7
        for l in lines
    )
    if is_netscape:
        with open(netscape_path, "w", encoding="utf-8") as f:
            f.write(raw_text)
        return

    cookie_str = extract_cookie_header(raw_text)
    out = ["# Netscape HTTP Cookie File", "# Generated by music"]
    for part in cookie_str.split(";"):
        part = part.strip()
        if "=" not in part:
            continue
        k, v = part.split("=", 1)
        k = k.strip()
        v = v.strip()
        if not k:
            continue
        out.append(f".youtube.com\tTRUE\t/\tTRUE\t2147483647\t{k}\t{v}")
    with open(netscape_path, "w", encoding="utf-8") as f:
        f.write("\n".join(out) + "\n")


def load_ytm(headers_path):
    if headers_path and os.path.exists(headers_path):
        return YTMusic(headers_path)
    return YTMusic()


def _parse_cookie_dict(cookie_str):
    out = {}
    for part in (cookie_str or "").split(";"):
        part = part.strip()
        if "=" not in part:
            continue
        k, v = part.split("=", 1)
        k = k.strip()
        if k:
            out[k] = v.strip()
    return out


def _load_yt_auth(headers_path):
    if not headers_path or not os.path.exists(headers_path):
        raise RuntimeError("Cookies not configured. Please upload YouTube cookies in Settings first.")
    with open(headers_path, "r", encoding="utf-8") as f:
        hdrs = json.load(f)
    cookie_header = hdrs.get("cookie") or hdrs.get("Cookie") or ""
    if not cookie_header:
        raise RuntimeError("Cookies not configured.")
    ua = hdrs.get("user-agent") or hdrs.get("User-Agent") or "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:128.0) Gecko/20100101 Firefox/128.0"
    authuser = str(hdrs.get("x-goog-authuser") or hdrs.get("X-Goog-AuthUser") or "0")
    return cookie_header, ua, authuser


def _build_yt_sapisidhash(cookie_str, origin="https://www.youtube.com"):
    cookies = _parse_cookie_dict(cookie_str)
    ts = str(int(time.time()))
    parts = []
    sapisid = cookies.get("SAPISID") or cookies.get("__Secure-3PAPISID")
    if sapisid:
        digest = hashlib.sha1(f"{ts} {sapisid} {origin}".encode("utf-8")).hexdigest()
        parts.append(f"SAPISIDHASH {ts}_{digest}")
    p1 = cookies.get("__Secure-1PAPISID")
    if p1:
        d1 = hashlib.sha1(f"{ts} {p1} {origin}".encode("utf-8")).hexdigest()
        parts.append(f"SAPISID1PHASH {ts}_{d1}")
    p3 = cookies.get("__Secure-3PAPISID")
    if p3:
        d3 = hashlib.sha1(f"{ts} {p3} {origin}".encode("utf-8")).hexdigest()
        parts.append(f"SAPISID3PHASH {ts}_{d3}")
    return " ".join(parts)


def _yt_innertube_browse(headers_path, browse_id=None, continuation=None):
    cookie_header, ua, authuser = _load_yt_auth(headers_path)
    origin = "https://www.youtube.com"
    headers = {
        "User-Agent": ua,
        "Accept": "*/*",
        "Accept-Language": "en-US,en;q=0.9",
        "Content-Type": "application/json",
        "Origin": origin,
        "Referer": origin + "/",
        "X-Origin": origin,
        "X-Goog-AuthUser": authuser,
        "X-YouTube-Client-Name": "1",
        "X-YouTube-Client-Version": "2.20250101.00.00",
        "Cookie": cookie_header,
    }
    auth = _build_yt_sapisidhash(cookie_header, origin)
    if auth:
        headers["Authorization"] = auth
    body = {
        "context": {
            "client": {
                "clientName": "WEB",
                "clientVersion": "2.20250101.00.00",
                "hl": "en",
                "gl": "US",
            }
        }
    }
    if continuation:
        body["continuation"] = continuation
    else:
        body["browseId"] = browse_id
    resp = requests.post(
        "https://www.youtube.com/youtubei/v1/browse?prettyPrint=false",
        headers=headers,
        json=body,
        timeout=20,
    )
    resp.raise_for_status()
    return resp.json()


def _yt_fetch_initial_data(headers_path, page_url):
    cookie_header, ua, _ = _load_yt_auth(headers_path)
    resp = requests.get(
        page_url,
        headers={
            "User-Agent": ua,
            "Accept-Language": "en-US,en;q=0.9",
            "Cookie": cookie_header,
        },
        timeout=20,
    )
    resp.raise_for_status()
    html = resp.text
    for marker in ("var ytInitialData = ", 'window["ytInitialData"] = ', "ytInitialData = "):
        idx = html.find(marker)
        if idx < 0:
            continue
        start = html.find("{", idx + len(marker))
        if start < 0:
            continue
        decoder = json.JSONDecoder()
        try:
            obj, _ = decoder.raw_decode(html, start)
            if isinstance(obj, dict):
                return obj
        except Exception:
            continue
    return {}


def _yt_text(obj):
    if not obj:
        return ""
    if isinstance(obj, str):
        return obj.strip()
    if isinstance(obj, dict):
        if isinstance(obj.get("simpleText"), str):
            return obj["simpleText"].strip()
        if isinstance(obj.get("content"), str):
            return obj["content"].strip()
        runs = obj.get("runs")
        if isinstance(runs, list):
            return "".join(str(r.get("text") or "") for r in runs if isinstance(r, dict)).strip()
    return ""


def _yt_thumb(obj):
    if not isinstance(obj, dict):
        return ""
    # Classic thumbnail.thumbnails
    t = obj.get("thumbnail")
    if isinstance(t, dict) and isinstance(t.get("thumbnails"), list) and t["thumbnails"]:
        return t["thumbnails"][-1].get("url", "")
    if isinstance(obj.get("thumbnails"), list) and obj["thumbnails"]:
        first = obj["thumbnails"][0]
        if isinstance(first, dict) and isinstance(first.get("thumbnails"), list) and first["thumbnails"]:
            return first["thumbnails"][-1].get("url", "")
        if isinstance(obj["thumbnails"][-1], dict):
            return obj["thumbnails"][-1].get("url", "")
    # New lockupViewModel contentImage
    ci = obj.get("contentImage")
    if isinstance(ci, dict):
        stack = [ci]
        while stack:
            cur = stack.pop()
            if isinstance(cur, dict):
                srcs = cur.get("sources")
                if isinstance(srcs, list) and srcs and isinstance(srcs[-1], dict) and srcs[-1].get("url"):
                    return srcs[-1]["url"]
                for v in cur.values():
                    if isinstance(v, (dict, list)):
                        stack.append(v)
            elif isinstance(cur, list):
                for v in cur:
                    if isinstance(v, (dict, list)):
                        stack.append(v)
    return ""


def _find_first_key(obj, target_key):
    stack = [obj]
    while stack:
        cur = stack.pop()
        if isinstance(cur, dict):
            if target_key in cur:
                return cur[target_key]
            for v in cur.values():
                if isinstance(v, (dict, list)):
                    stack.append(v)
        elif isinstance(cur, list):
            for v in reversed(cur):
                if isinstance(v, (dict, list)):
                    stack.append(v)
    return None


def _extract_yt_playlists_from_json(data, limit=50):
    pls = []
    seen = set()

    def add_pl(pid, title, count="", thumb=""):
        if not pid:
            return
        if pid.startswith("VL") and len(pid) > 2:
            pid = pid[2:]
        if pid in seen:
            return
        seen.add(pid)
        pls.append({
            "id": pid,
            "title": title or pid,
            "count": str(count or ""),
            "thumbnail": thumb or "",
        })

    def walk(node):
        if len(pls) >= limit:
            return
        if isinstance(node, list):
            for x in node:
                walk(x)
            return
        if not isinstance(node, dict):
            return

        # New YouTube Web playlist card (lockupViewModel)
        if "lockupViewModel" in node and isinstance(node["lockupViewModel"], dict):
            vm = node["lockupViewModel"]
            ctype = vm.get("contentType") or ""
            cid = vm.get("contentId") or ""
            is_pl = (
                ctype == "LOCKUP_CONTENT_TYPE_PLAYLIST"
                or cid in ("LL", "WL")
                or cid.startswith(("PL", "OLAK", "RD", "FL"))
            )
            pid = cid
            if not is_pl:
                we = _find_first_key(vm, "watchEndpoint")
                if isinstance(we, dict) and we.get("playlistId"):
                    pid = we["playlistId"]
                    is_pl = True
                else:
                    be = _find_first_key(vm, "browseEndpoint")
                    if isinstance(be, dict) and isinstance(be.get("browseId"), str) and be["browseId"].startswith("VL"):
                        pid = be["browseId"][2:]
                        is_pl = True
            if is_pl and pid:
                meta = (vm.get("metadata") or {}).get("lockupMetadataViewModel") or {}
                title = _yt_text(meta.get("title"))
                badge = _find_first_key(vm.get("contentImage") or {}, "thumbnailBadgeViewModel")
                count = _yt_text(badge.get("text")) if isinstance(badge, dict) else ""
                add_pl(pid, title, count, _yt_thumb(vm))
            return

        # Classic YouTube Web playlist renderers
        for key in ("gridPlaylistRenderer", "playlistRenderer", "compactPlaylistRenderer"):
            if key in node and isinstance(node[key], dict):
                pr = node[key]
                pid = pr.get("playlistId") or ""
                title = _yt_text(pr.get("title"))
                count = _yt_text(pr.get("videoCountText")) or str(pr.get("videoCount") or "")
                add_pl(pid, title, count, _yt_thumb(pr))
                return

        for v in node.values():
            if isinstance(v, (dict, list)):
                walk(v)

    walk(data)
    return pls


def _extract_continuation_token(data):
    cir = _find_first_key(data, "continuationItemRenderer")
    if isinstance(cir, dict):
        cmd = _find_first_key(cir, "continuationCommand")
        if isinstance(cmd, dict) and cmd.get("token"):
            return cmd["token"]
    return None


def _extract_yt_home_videos(data, limit=40):
    tracks = []
    seen = set()

    def add_vid(vid, title, artist, dur, thumb):
        if not vid or vid in seen or len(vid) < 6 or len(vid) > 20:
            return
        seen.add(vid)
        tracks.append({
            "id": vid,
            "title": title or vid,
            "artist": artist or "YouTube",
            "album": "",
            "duration": int(dur or 0),
            "thumbnail": thumb or f"https://i.ytimg.com/vi/{vid}/hqdefault.jpg",
        })

    def walk(node):
        if len(tracks) >= limit:
            return
        if isinstance(node, list):
            for x in node:
                walk(x)
            return
        if not isinstance(node, dict):
            return

        # Skip shorts shelves
        if "reelShelfRenderer" in node or "richShelfRenderer" in node:
            shelf = node.get("richShelfRenderer")
            if isinstance(shelf, dict):
                st = _yt_text(shelf.get("title")).lower()
                if "short" in st:
                    return

        if "videoRenderer" in node and isinstance(node["videoRenderer"], dict):
            vr = node["videoRenderer"]
            vid = vr.get("videoId") or ""
            title = _yt_text(vr.get("title"))
            artist = _yt_text(vr.get("ownerText")) or _yt_text(vr.get("shortBylineText")) or _yt_text(vr.get("longBylineText"))
            dur = parse_duration(_yt_text(vr.get("lengthText")))
            thumb = _yt_thumb(vr)
            add_vid(vid, title, artist, dur, thumb)
            return

        if "lockupViewModel" in node and isinstance(node["lockupViewModel"], dict):
            vm = node["lockupViewModel"]
            ctype = vm.get("contentType") or ""
            if ctype == "LOCKUP_CONTENT_TYPE_PLAYLIST":
                return
            vid = ""
            if ctype == "LOCKUP_CONTENT_TYPE_VIDEO" and vm.get("contentId"):
                vid = vm["contentId"]
            else:
                we = _find_first_key(vm, "watchEndpoint")
                if isinstance(we, dict) and we.get("videoId") and not we.get("playlistId"):
                    vid = we["videoId"]
            if vid:
                meta = (vm.get("metadata") or {}).get("lockupMetadataViewModel") or {}
                title = _yt_text(meta.get("title"))
                artist = ""
                rows = (((meta.get("metadata") or {}).get("contentMetadataViewModel") or {}).get("metadataRows") or [])
                if isinstance(rows, list) and rows:
                    parts = (rows[0] or {}).get("metadataParts") or []
                    if isinstance(parts, list) and parts:
                        artist = _yt_text((parts[0] or {}).get("text"))
                badge = _find_first_key(vm.get("contentImage") or {}, "thumbnailBadgeViewModel")
                dur = parse_duration(_yt_text(badge.get("text"))) if isinstance(badge, dict) else 0
                thumb = _yt_thumb(vm)
                add_vid(vid, title, artist, dur, thumb)
            return

        for v in node.values():
            if isinstance(v, (dict, list)):
                walk(v)

    walk(data)
    return tracks


def fetch_youtube_home(headers_path, limit=40):
    data = {}
    try:
        data = _yt_innertube_browse(headers_path, browse_id="FEwhat_to_watch")
    except Exception:
        data = {}

    tracks = _extract_yt_home_videos(data, limit=limit) if data else []
    seen = {t["id"] for t in tracks}
    cur_data = data
    for _ in range(2):
        if len(tracks) >= limit or not cur_data:
            break
        tok = _extract_continuation_token(cur_data)
        if not tok:
            break
        try:
            cur_data = _yt_innertube_browse(headers_path, continuation=tok)
            more = _extract_yt_home_videos(cur_data, limit=limit - len(tracks))
            if not more:
                break
            for t in more:
                if t["id"] not in seen:
                    seen.add(t["id"])
                    tracks.append(t)
        except Exception:
            break

    if not tracks:
        html_data = _yt_fetch_initial_data(headers_path, "https://www.youtube.com/")
        if html_data:
            tracks = _extract_yt_home_videos(html_data, limit=limit)

    return tracks[:limit]


def fetch_youtube_playlists(headers_path, limit=50):
    data = {}
    try:
        data = _yt_innertube_browse(headers_path, browse_id="FEplaylist_aggregation")
    except Exception:
        data = {}

    pls = _extract_yt_playlists_from_json(data, limit=limit) if data else []

    # Follow up to 2 continuation pages if needed
    seen = {p["id"] for p in pls}
    cur_data = data
    for _ in range(2):
        if len(pls) >= limit or not cur_data:
            break
        tok = _extract_continuation_token(cur_data)
        if not tok:
            break
        try:
            cur_data = _yt_innertube_browse(headers_path, continuation=tok)
            more = _extract_yt_playlists_from_json(cur_data, limit=limit - len(pls))
            if not more:
                break
            for p in more:
                if p["id"] not in seen:
                    seen.add(p["id"])
                    pls.append(p)
        except Exception:
            break

    # Fallback: parse ytInitialData from https://www.youtube.com/feed/playlists
    if not pls:
        html_data = _yt_fetch_initial_data(headers_path, "https://www.youtube.com/feed/playlists")
        if html_data:
            pls = _extract_yt_playlists_from_json(html_data, limit=limit)

    return pls[:limit]


def _extract_yt_playlist_tracks(data, limit=100):
    tracks = []
    seen = set()

    def walk(node):
        if len(tracks) >= limit:
            return
        if isinstance(node, list):
            for x in node:
                walk(x)
            return
        if not isinstance(node, dict):
            return

        for key in ("playlistVideoRenderer", "playlistPanelVideoRenderer"):
            if key in node and isinstance(node[key], dict):
                vr = node[key]
                vid = vr.get("videoId")
                if not vid or vid in seen:
                    return
                seen.add(vid)
                title = _yt_text(vr.get("title")) or vid
                artist = _yt_text(vr.get("shortBylineText")) or _yt_text(vr.get("longBylineText")) or "YouTube"
                dur = 0
                try:
                    dur = int(vr.get("lengthSeconds") or 0)
                except (TypeError, ValueError):
                    dur = 0
                if not dur:
                    dur = parse_duration(_yt_text(vr.get("lengthText")))
                thumb = _yt_thumb(vr) or f"https://i.ytimg.com/vi/{vid}/hqdefault.jpg"
                tracks.append({
                    "id": vid,
                    "title": title,
                    "artist": artist,
                    "album": "",
                    "duration": int(dur or 0),
                    "thumbnail": thumb,
                })
                return

        for v in node.values():
            if isinstance(v, (dict, list)):
                walk(v)

    walk(data)
    return tracks


def _extract_yt_playlist_title(data, fallback):
    if not isinstance(data, dict):
        return fallback
    meta = (data.get("metadata") or {}).get("playlistMetadataRenderer") or {}
    if isinstance(meta.get("title"), str) and meta["title"].strip():
        return meta["title"].strip()
    hdr = data.get("header") or {}
    phr = hdr.get("playlistHeaderRenderer") or {}
    t = _yt_text(phr.get("title"))
    if t:
        return t
    pgr = hdr.get("pageHeaderRenderer") or {}
    if isinstance(pgr.get("pageTitle"), str) and pgr["pageTitle"].strip():
        return pgr["pageTitle"].strip()
    return fallback


def _ytdlp_playlist_tracks(pid, limit=100):
    cookies_path = os.environ.get("MUSIC_COOKIES_PATH") or os.environ.get("HQNODE_COOKIES_PATH", "")
    url = f"https://www.youtube.com/playlist?list={pid}"
    cmd = ["yt-dlp", "--flat-playlist", "--no-warnings", "--dump-json", "--playlist-end", str(limit)]
    if cookies_path and os.path.exists(cookies_path):
        cmd.extend(["--cookies", cookies_path])
    cmd.append(url)
    proc = subprocess.run(cmd, capture_output=True, text=True, timeout=25)
    if proc.returncode != 0:
        return []
    tracks = []
    for line in proc.stdout.splitlines():
        line = line.strip()
        if not line:
            continue
        try:
            item = json.loads(line)
        except Exception:
            continue
        vid = item.get("id")
        if not vid:
            continue
        artist = item.get("uploader") or item.get("channel") or "YouTube"
        tracks.append({
            "id": vid,
            "title": item.get("title") or vid,
            "artist": artist,
            "album": "",
            "duration": int(item.get("duration") or 0),
            "thumbnail": f"https://i.ytimg.com/vi/{vid}/hqdefault.jpg",
        })
    return tracks


def fetch_youtube_playlist_tracks(headers_path, pid, limit=100):
    m = re.search(r"[?&]list=([A-Za-z0-9_-]+)", pid)
    if m:
        pid = m.group(1)
    browse_id = pid if pid.startswith("VL") else "VL" + pid
    title = pid
    tracks = []
    try:
        data = _yt_innertube_browse(headers_path, browse_id=browse_id)
        title = _extract_yt_playlist_title(data, pid)
        tracks = _extract_yt_playlist_tracks(data, limit=limit)
        seen = {t["id"] for t in tracks}
        cur_data = data
        for _ in range(2):
            if len(tracks) >= limit or not cur_data:
                break
            tok = _extract_continuation_token(cur_data)
            if not tok:
                break
            try:
                cur_data = _yt_innertube_browse(headers_path, continuation=tok)
                more = _extract_yt_playlist_tracks(cur_data, limit=limit - len(tracks))
                if not more:
                    break
                for t in more:
                    if t["id"] not in seen:
                        seen.add(t["id"])
                        tracks.append(t)
            except Exception:
                break
    except Exception:
        tracks = []

    if not tracks:
        tracks = _ytdlp_playlist_tracks(pid, limit=limit)

    return title, tracks[:limit]


def main():
    if len(sys.argv) < 2:
        print(json.dumps({"error": "missing command"}))
        sys.exit(1)

    cmd = sys.argv[1]
    headers_path = os.environ.get("MUSIC_YTM_HEADERS") or os.environ.get("HQNODE_YTM_HEADERS", "/data/config/ytm_headers.json")

    try:
        if cmd == "setup_cookies":
            if len(sys.argv) < 4:
                raise ValueError("usage: setup_cookies <raw_cookies_file> <netscape_out> [headers_out]")
            raw_path = sys.argv[2]
            netscape_out = sys.argv[3]
            headers_out = sys.argv[4] if len(sys.argv) > 4 else headers_path

            with open(raw_path, "r", encoding="utf-8", errors="ignore") as f:
                raw_text = f.read()

            cookie_header = extract_cookie_header(raw_text)
            if not cookie_header:
                raise ValueError("No valid cookies found in input")
            if "SAPISID" not in cookie_header and "__Secure-3PAPISID" not in cookie_header:
                raise ValueError("Missing SAPISID / __Secure-3PAPISID cookie. Please export cookies while logged into music.youtube.com")

            write_netscape_from_raw(raw_text, netscape_out)

            browser_auth = {
                "user-agent": "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:128.0) Gecko/20100101 Firefox/128.0",
                "accept": "*/*",
                "accept-language": "en-US,en;q=0.5",
                "content-type": "application/json",
                "authorization": "SAPISIDHASH 0_0",
                "x-goog-authuser": "0",
                "x-origin": "https://music.youtube.com",
                "cookie": cookie_header,
            }
            os.makedirs(os.path.dirname(headers_out), exist_ok=True)
            with open(headers_out, "w", encoding="utf-8") as f:
                json.dump(browser_auth, f, indent=2)

            # Verify by fetching 1 liked song
            ytm = YTMusic(headers_out)
            res = ytm.get_liked_songs(limit=1)
            tracks = res.get("tracks") or []
            print(json.dumps({"ok": True, "liked_sample_count": len(tracks)}))
            return

        if cmd == "search":
            query = sys.argv[2] if len(sys.argv) > 2 else ""
            flt = sys.argv[3] if len(sys.argv) > 3 else "songs"
            limit = int(sys.argv[4]) if len(sys.argv) > 4 else 20
            ytm = load_ytm(headers_path)
            raw = ytm.search(query, filter=flt if flt in ("songs", "videos") else "songs", limit=limit)
            tracks = [t for t in (normalize_track(x) for x in raw) if t]
            print(json.dumps({"tracks": tracks}, ensure_ascii=False))
            return

        if cmd == "liked":
            limit = int(sys.argv[2]) if len(sys.argv) > 2 else 100
            if not os.path.exists(headers_path):
                raise RuntimeError("Cookies not configured. Please upload YouTube Music cookies in Settings first.")
            ytm = YTMusic(headers_path)
            res = ytm.get_liked_songs(limit=limit)
            tracks = [t for t in (normalize_track(x) for x in (res.get("tracks") or [])) if t]
            print(json.dumps({"title": "Liked Music", "tracks": tracks}, ensure_ascii=False))
            return

        if cmd == "playlists":
            limit = int(sys.argv[2]) if len(sys.argv) > 2 else 50
            if not os.path.exists(headers_path):
                raise RuntimeError("Cookies not configured. Please upload YouTube Music cookies in Settings first.")
            ytm = YTMusic(headers_path)
            raw = ytm.get_library_playlists(limit=limit)
            pls = []
            for p in raw:
                pid = p.get("playlistId")
                if not pid:
                    continue
                pls.append({
                    "id": pid,
                    "title": p.get("title") or pid,
                    "count": str(p.get("count") or ""),
                    "thumbnail": pick_thumbnail(p),
                })
            print(json.dumps({"playlists": pls}, ensure_ascii=False))
            return

        if cmd == "yt_home":
            limit = int(sys.argv[2]) if len(sys.argv) > 2 else 40
            tracks = fetch_youtube_home(headers_path, limit=limit)
            print(json.dumps({"tracks": tracks}, ensure_ascii=False))
            return

        if cmd == "yt_playlists":
            limit = int(sys.argv[2]) if len(sys.argv) > 2 else 50
            pls = fetch_youtube_playlists(headers_path, limit=limit)
            print(json.dumps({"playlists": pls}, ensure_ascii=False))
            return

        if cmd == "yt_playlist":
            pid = sys.argv[2] if len(sys.argv) > 2 else ""
            limit = int(sys.argv[3]) if len(sys.argv) > 3 else 100
            title, tracks = fetch_youtube_playlist_tracks(headers_path, pid, limit=limit)
            print(json.dumps({"id": pid, "title": title, "tracks": tracks}, ensure_ascii=False))
            return

        if cmd == "playlist":
            pid = sys.argv[2] if len(sys.argv) > 2 else ""
            limit = int(sys.argv[3]) if len(sys.argv) > 3 else 100
            m = re.search(r"[?&]list=([A-Za-z0-9_-]+)", pid)
            if m:
                pid = m.group(1)
            if pid in ("WL", "LL"):
                title, tracks = fetch_youtube_playlist_tracks(headers_path, pid, limit=limit)
                print(json.dumps({"id": pid, "title": title, "tracks": tracks}, ensure_ascii=False))
                return
            ytm = load_ytm(headers_path)
            try:
                if pid == "LM":
                    res = ytm.get_liked_songs(limit=limit)
                elif pid.startswith("RD"):
                    res = ytm.get_watch_playlist(playlistId=pid, limit=limit)
                else:
                    res = ytm.get_playlist(pid, limit=limit)
                tracks = [t for t in (normalize_track(x) for x in (res.get("tracks") or [])) if t]
                title = res.get("title") or pid
            except Exception:
                tracks = []
                title = pid
            if not tracks and os.path.exists(headers_path):
                title, tracks = fetch_youtube_playlist_tracks(headers_path, pid, limit=limit)
            print(json.dumps({"id": pid, "title": title, "tracks": tracks}, ensure_ascii=False))
            return

        if cmd == "radio":
            vid = sys.argv[2] if len(sys.argv) > 2 else ""
            limit = int(sys.argv[3]) if len(sys.argv) > 3 else 20
            ytm = load_ytm(headers_path)
            res = ytm.get_watch_playlist(videoId=vid, limit=limit)
            tracks = [t for t in (normalize_track(x) for x in (res.get("tracks") or [])) if t]
            print(json.dumps({"tracks": tracks}, ensure_ascii=False))
            return

        if cmd == "albums":
            limit = int(sys.argv[2]) if len(sys.argv) > 2 else 60
            if not os.path.exists(headers_path):
                raise RuntimeError("Cookies not configured.")
            ytm = YTMusic(headers_path)
            raw = ytm.get_library_albums(limit=limit)
            albums = []
            for a in raw:
                bid = a.get("browseId")
                if not bid:
                    continue
                artists = [x.get("name", "") for x in (a.get("artists") or []) if isinstance(x, dict) and x.get("name")]
                albums.append({
                    "id": bid,
                    "title": a.get("title") or bid,
                    "artist": ", ".join(artists),
                    "year": str(a.get("year") or ""),
                    "thumbnail": pick_thumbnail(a),
                })
            print(json.dumps({"albums": albums}, ensure_ascii=False))
            return

        if cmd == "album":
            bid = sys.argv[2] if len(sys.argv) > 2 else ""
            ytm = load_ytm(headers_path)
            res = ytm.get_album(bid)
            album_title = res.get("title") or bid
            album_thumb = pick_thumbnail(res)
            tracks = []
            for t in (res.get("tracks") or []):
                nt = normalize_track(t)
                if nt:
                    if not nt["album"]:
                        nt["album"] = album_title
                    if not nt["thumbnail"]:
                        nt["thumbnail"] = album_thumb
                    tracks.append(nt)
            print(json.dumps({"id": bid, "title": album_title, "thumbnail": album_thumb, "tracks": tracks}, ensure_ascii=False))
            return

        if cmd == "artists":
            limit = int(sys.argv[2]) if len(sys.argv) > 2 else 60
            if not os.path.exists(headers_path):
                raise RuntimeError("Cookies not configured.")
            ytm = YTMusic(headers_path)
            seen = set()
            artists = []
            for fn in (ytm.get_library_subscriptions, ytm.get_library_artists):
                try:
                    raw = fn(limit=limit) or []
                except Exception:
                    raw = []
                for a in raw:
                    bid = a.get("browseId")
                    if not bid:
                        continue
                    canon = bid[4:] if bid.startswith("MPLA") else bid
                    if canon in seen:
                        continue
                    seen.add(canon)
                    artists.append({
                        "id": canon,
                        "name": a.get("artist") or a.get("name") or bid,
                        "subscribers": str(a.get("subscribers") or ""),
                        "thumbnail": pick_thumbnail(a),
                    })
            print(json.dumps({"artists": artists}, ensure_ascii=False))
            return

        if cmd == "artist":
            cid = sys.argv[2] if len(sys.argv) > 2 else ""
            if cid.startswith("MPLA"):
                cid = cid[4:]
            ytm = load_ytm(headers_path)
            res = ytm.get_artist(cid)
            name = res.get("name") or cid
            songs_obj = res.get("songs") or {}
            tracks = [t for t in (normalize_track(x) for x in (songs_obj.get("results") or [])) if t]
            songs_browse_id = songs_obj.get("browseId")
            if songs_browse_id:
                try:
                    full_pl = ytm.get_playlist(songs_browse_id, limit=50)
                    full_tracks = [t for t in (normalize_track(x) for x in (full_pl.get("tracks") or [])) if t]
                    if full_tracks:
                        tracks = full_tracks
                except Exception:
                    pass
            albums_obj = res.get("albums") or {}
            albums = []
            for a in (albums_obj.get("results") or []):
                bid = a.get("browseId")
                if not bid:
                    continue
                albums.append({
                    "id": bid,
                    "title": a.get("title") or bid,
                    "artist": name,
                    "year": str(a.get("year") or ""),
                    "thumbnail": pick_thumbnail(a),
                })
            print(json.dumps({"id": cid, "name": name, "tracks": tracks, "albums": albums}, ensure_ascii=False))
            return

        if cmd == "library_songs":
            limit = int(sys.argv[2]) if len(sys.argv) > 2 else 100
            if not os.path.exists(headers_path):
                raise RuntimeError("Cookies not configured.")
            ytm = YTMusic(headers_path)
            raw = ytm.get_library_songs(limit=limit) or []
            tracks = [t for t in (normalize_track(x) for x in raw) if t]
            print(json.dumps({"tracks": tracks}, ensure_ascii=False))
            return

        if cmd == "home":
            limit = int(sys.argv[2]) if len(sys.argv) > 2 else 6
            ytm = load_ytm(headers_path)
            raw = ytm.get_home(limit=limit) or []
            sections = []
            for sec in raw:
                if not isinstance(sec, dict):
                    continue
                items = [x for x in (normalize_shelf_item(c) for c in (sec.get("contents") or [])) if x]
                if not items:
                    continue
                sections.append({
                    "title": sec.get("title") or "Recommended",
                    "items": items,
                })
            print(json.dumps({"sections": sections}, ensure_ascii=False))
            return

        if cmd == "explore":
            ytm = load_ytm(headers_path)
            raw = ytm.get_explore() or {}
            sections = []
            def add_sec(title, raw_list):
                items = [x for x in (normalize_shelf_item(c) for c in (raw_list or [])) if x]
                if items:
                    sections.append({"title": title, "items": items})
            add_sec("New albums & singles", raw.get("new_releases"))
            top_songs = raw.get("top_songs")
            if isinstance(top_songs, dict):
                add_sec("Top songs", top_songs.get("items"))
            elif isinstance(top_songs, list):
                add_sec("Top songs", top_songs)
            trending = raw.get("trending")
            if isinstance(trending, dict):
                add_sec("Trending", trending.get("items"))
            elif isinstance(trending, list):
                add_sec("Trending", trending)
            add_sec("New music videos", raw.get("new_videos"))

            moods = []
            for m in (raw.get("moods_and_genres") or []):
                if isinstance(m, dict) and m.get("title") and m.get("params"):
                    moods.append({"title": m["title"], "params": m["params"]})
            print(json.dumps({"sections": sections, "moods": moods}, ensure_ascii=False))
            return

        if cmd == "mood":
            params = sys.argv[2] if len(sys.argv) > 2 else ""
            if not params:
                raise ValueError("missing mood params")
            ytm = load_ytm(headers_path)
            raw = ytm.get_mood_playlists(params) or []
            pls = []
            for p in raw:
                if not isinstance(p, dict):
                    continue
                pid = p.get("playlistId")
                if not pid:
                    continue
                pls.append({
                    "id": pid,
                    "title": p.get("title") or pid,
                    "count": str(p.get("description") or p.get("count") or ""),
                    "thumbnail": pick_thumbnail(p),
                })
            print(json.dumps({"playlists": pls}, ensure_ascii=False))
            return

        if cmd == "lyrics":
            vid = sys.argv[2].strip() if len(sys.argv) > 2 else ""
            title = sys.argv[3].strip() if len(sys.argv) > 3 else ""
            artist = sys.argv[4].strip() if len(sys.argv) > 4 else ""
            if not vid:
                raise ValueError("missing video_id")
            ytm = load_ytm(headers_path)

            def fetch_lyrics_for_vid(target_vid):
                wp = ytm.get_watch_playlist(videoId=target_vid, limit=1) or {}
                lid = wp.get("lyrics")
                if not lid:
                    return None
                res = None
                try:
                    res = ytm.get_lyrics(lid, timestamps=True)
                except Exception:
                    res = None
                if not res:
                    try:
                        res = ytm.get_lyrics(lid, timestamps=False)
                    except Exception:
                        res = None
                return res

            res = None
            try:
                res = fetch_lyrics_for_vid(vid)
            except Exception:
                res = None

            # Fallback: if this is a YouTube video/MV without lyrics, look up the matching YTM song.
            if not res and title:
                q = f"{title} {artist}".strip() if artist and artist.lower() != "unknown artist" else title
                try:
                    hits = ytm.search(q, filter="songs", limit=2) or []
                    for h in hits:
                        hvid = h.get("videoId")
                        if hvid and hvid != vid:
                            res = fetch_lyrics_for_vid(hvid)
                            if res:
                                break
                except Exception:
                    pass

            if not res:
                print(json.dumps({"video_id": vid, "lyrics": "", "lines": [], "has_timestamps": False, "source": ""}, ensure_ascii=False))
                return

            source = res.get("source") or ""
            raw_lyrics = res.get("lyrics")
            has_ts = bool(res.get("hasTimestamps")) and isinstance(raw_lyrics, list)
            lines = []
            text = ""
            if has_ts:
                parts = []
                for ln in raw_lyrics:
                    if isinstance(ln, dict):
                        t = ln.get("text") or ln.get("lyricLine") or ""
                        st = int(ln.get("start_time") or 0)
                        et = int(ln.get("end_time") or 0)
                    else:
                        t = getattr(ln, "text", "") or ""
                        st = int(getattr(ln, "start_time", 0) or 0)
                        et = int(getattr(ln, "end_time", 0) or 0)
                    lines.append({"text": t, "start_ms": st, "end_ms": et})
                    parts.append(t)
                text = "\n".join(parts)
            elif isinstance(raw_lyrics, str):
                text = raw_lyrics

            print(json.dumps({
                "video_id": vid,
                "lyrics": text,
                "lines": lines,
                "has_timestamps": has_ts and len(lines) > 0,
                "source": source,
            }, ensure_ascii=False))
            return

        raise ValueError(f"unknown command: {cmd}")

    except Exception as e:
        print(json.dumps({"error": str(e)}, ensure_ascii=False))
        sys.exit(1)


if __name__ == "__main__":
    main()
