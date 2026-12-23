#!/usr/bin/env bash
# Sync YouTube/Google cookies from sx (browser-sx Alice profile) into music.
# Usage:
#   MUSIC_URL=http://100.100.0.11:8890 MUSIC_TOKEN='...' ./sync-sx-cookies.sh
# Can be run directly on sx, or from yinyue2 (it will SSH to sx automatically).
set -euo pipefail

MUSIC_URL="${MUSIC_URL:-${HQNODE_URL:-http://100.100.0.11:8890}}"
MUSIC_TOKEN="${MUSIC_TOKEN:-${HQNODE_TOKEN:-}}"
COOKIES_DB="${COOKIES_DB:-/var/hqnode/containers/22b7ec8c53c5/data/users/Alice/profile/Default/Cookies}"
SX_HOST="${SX_HOST:-sx}"

run_py='
import sqlite3, shutil, os, sys, hashlib, subprocess, json, urllib.request

src = sys.argv[1]
url = sys.argv[2].rstrip("/") + "/api/settings/cookies"
token = sys.argv[3]

if not os.path.exists(src):
    print(f"ERROR: cookies DB not found: {src}", file=sys.stderr)
    sys.exit(1)

tmp = f"/tmp/music_ck_{os.getpid()}.db"
shutil.copy2(src, tmp)

key = hashlib.pbkdf2_hmac("sha1", b"peanuts", b"saltysalt", 1, 16)
iv = b" " * 16

def decrypt_v10(enc, host_key):
    if not enc:
        return ""
    if not enc.startswith(b"v10"):
        return enc.decode("utf-8", errors="ignore")
    p = subprocess.run(
        ["openssl", "enc", "-d", "-aes-128-cbc", "-K", key.hex(), "-iv", iv.hex()],
        input=enc[3:], capture_output=True
    )
    if p.returncode != 0:
        return ""
    pt = p.stdout
    h = hashlib.sha256(host_key.encode("utf-8")).digest()
    if len(pt) >= 32 and pt[:32] == h:
        pt = pt[32:]
    return pt.decode("utf-8", errors="ignore")

con = sqlite3.connect(tmp)
rows = con.execute("""
    SELECT host_key, path, is_secure, expires_utc, name, value, encrypted_value
    FROM cookies
    WHERE host_key LIKE "%youtube.com%" OR host_key LIKE "%google.com%"
""").fetchall()
con.close()
os.remove(tmp)

lines = ["# Netscape HTTP Cookie File"]
count = 0
for host_key, path, is_secure, expires_utc, name, value, enc in rows:
    val = value if value else decrypt_v10(enc, host_key)
    if not val:
        continue
    exp = int(expires_utc / 1_000_000 - 11644473600) if expires_utc else 2147483647
    if exp <= 0:
        exp = 2147483647
    inc_sub = "TRUE" if host_key.startswith(".") else "FALSE"
    sec = "TRUE" if is_secure else "FALSE"
    lines.append(f"{host_key}\t{inc_sub}\t{path}\t{sec}\t{exp}\t{name}\t{val}")
    count += 1

cookies_txt = "\n".join(lines) + "\n"
print(f"Exported {count} cookies from {src}")

headers = {"Content-Type": "application/json"}
if token:
    headers["Authorization"] = "Bearer " + token

req = urllib.request.Request(
    url,
    data=json.dumps({"cookies": cookies_txt}).encode("utf-8"),
    headers=headers,
    method="POST",
)
try:
    with urllib.request.urlopen(req, timeout=60) as resp:
        print("OK:", resp.status, resp.read().decode("utf-8"))
except urllib.error.HTTPError as e:
    print("ERROR:", e.code, e.read().decode("utf-8"), file=sys.stderr)
    sys.exit(1)
'

if [ -f "$COOKIES_DB" ]; then
  python3 -c "$run_py" "$COOKIES_DB" "$MUSIC_URL" "$MUSIC_TOKEN"
else
  ssh -o ConnectTimeout=8 "$SX_HOST" python3 - "$COOKIES_DB" "$MUSIC_URL" "$MUSIC_TOKEN" <<<"$run_py"
fi
