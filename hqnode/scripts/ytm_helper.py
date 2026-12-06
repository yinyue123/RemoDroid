#!/usr/bin/env python3
"""
Lightweight YouTube Music bridge for hqnode using ytmusicapi.
Supports both unauthenticated search and authenticated library access (Liked Songs, Playlists)
using a single uploaded Netscape cookies.txt or raw Cookie header string.
"""
import json
import os
import re
import sys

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
    out = ["# Netscape HTTP Cookie File", "# Generated by hqnode"]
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


def main():
    if len(sys.argv) < 2:
        print(json.dumps({"error": "missing command"}))
        sys.exit(1)

    cmd = sys.argv[1]
    headers_path = os.environ.get("HQNODE_YTM_HEADERS", "/data/config/ytm_headers.json")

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

        if cmd == "playlist":
            pid = sys.argv[2] if len(sys.argv) > 2 else ""
            limit = int(sys.argv[3]) if len(sys.argv) > 3 else 100
            m = re.search(r"[?&]list=([A-Za-z0-9_-]+)", pid)
            if m:
                pid = m.group(1)
            ytm = load_ytm(headers_path)
            if pid == "LM":
                res = ytm.get_liked_songs(limit=limit)
            elif pid.startswith("RD"):
                res = ytm.get_watch_playlist(playlistId=pid, limit=limit)
            else:
                res = ytm.get_playlist(pid, limit=limit)
            tracks = [t for t in (normalize_track(x) for x in (res.get("tracks") or [])) if t]
            print(json.dumps({"id": pid, "title": res.get("title") or pid, "tracks": tracks}, ensure_ascii=False))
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

        raise ValueError(f"unknown command: {cmd}")

    except Exception as e:
        print(json.dumps({"error": str(e)}, ensure_ascii=False))
        sys.exit(1)


if __name__ == "__main__":
    main()
