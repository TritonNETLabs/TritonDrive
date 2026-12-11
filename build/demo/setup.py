"""Fills a fresh TritonDrive with made-up content for the demo recording.

Three folder accounts, a pool, three volumes, two share users, shares,
pictures drawn here (no real photos), documents, backups and public links.
The administrator's password is random and stays in /work/admin.json.
"""

import io
import json
import os
import random
import secrets
import sys
import time
import urllib.error
import urllib.request
from http.cookiejar import CookieJar

from PIL import Image, ImageDraw

BASE = os.environ.get("DEMO_URL", "http://nas.local:8080")
WORK = "/work"
GiB = 1 << 30

jar = CookieJar()
opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(jar))


def api(method, path, body=None, raw=None, ok=(200, 201, 204)):
    # A browser's user agent, so the activity log reads as it would.
    ua = "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:146.0) Gecko/20100101 Firefox/146.0"
    data, headers = None, {"X-TritonDrive": "1", "User-Agent": ua}
    if raw is not None:
        data = raw
        headers["Content-Type"] = "application/octet-stream"
    elif body is not None:
        data = json.dumps(body).encode()
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(BASE + path, data=data, method=method, headers=headers)
    try:
        with opener.open(req) as r:
            text = r.read()
            return json.loads(text) if text else None
    except urllib.error.HTTPError as e:
        if e.code in ok:
            return None
        sys.exit(f"{method} {path}: {e.code} {e.read().decode(errors='replace')}")


def wait_ready():
    for _ in range(120):
        try:
            with urllib.request.urlopen(BASE + "/api/state") as r:
                if r.status == 200:
                    return
        except OSError:
            pass
        time.sleep(1)
    sys.exit("TritonDrive did not answer")


# Pictures: flat, poster-style landscapes, so the file browser has real
# thumbnails. Flat colours keep them clean in a GIF, where smooth skies band.

SKIES = {
    "sunset": [(255, 183, 94), (244, 114, 94), (120, 60, 120)],
    "day": [(150, 205, 250), (96, 165, 235), (60, 110, 200)],
    "dusk": [(253, 211, 160), (180, 130, 190), (60, 60, 120)],
    "night": [(52, 64, 120), (26, 34, 80), (10, 14, 40)],
    "dawn": [(255, 226, 190), (250, 180, 170), (150, 160, 210)],
    "storm": [(170, 180, 190), (120, 130, 145), (80, 90, 105)],
}


def lerp(a, b, t):
    return tuple(int(a[i] + (b[i] - a[i]) * t) for i in range(3))


def ridge(rng, w, base, rough):
    pts, y = [], base
    for x in range(0, w + 40, 40):
        y += rng.uniform(-rough, rough)
        y = min(max(y, base - rough * 4), base + rough * 3)
        pts.append((x, y))
    return pts


def picture(seed, sky, water=False, stars=False, w=1600, h=1067):
    rng = random.Random(seed)
    horizon, top, mid, low = int(h * (0.62 if water else 0.72)), *SKIES[sky][::-1]
    im = Image.new("RGB", (w, h), top)
    d = ImageDraw.Draw(im)
    bands = 6
    for i in range(1, bands):
        t = i / (bands - 1)
        colour = lerp(top, mid, t * 2) if t <= 0.5 else lerp(mid, low, t * 2 - 1)
        d.rectangle([0, int(horizon * i / bands), w, h], fill=colour)
    if stars:
        for _ in range(220):
            x, y = rng.randrange(w), rng.randrange(int(h * 0.55))
            r = rng.choice([2, 2, 3])
            d.ellipse([x, y, x + r, y + r], fill=(255, 255, 240))
    sx, sy = rng.randint(w // 5, 4 * w // 5), rng.randint(h // 5, h // 2)
    sun = (255, 244, 214) if sky != "night" else (235, 235, 250)
    for r, t in ((200, 0.8), (130, 0.55), (62, 0)):
        d.ellipse([sx - r, sy - r, sx + r, sy + r], fill=lerp(sun, mid, t))
    for layer in range(3):
        shade = lerp(top, (10, 15, 30), 0.35 + layer * 0.22)
        pts = ridge(rng, w, horizon - 160 + layer * 70, 26 - layer * 5)
        d.polygon(pts + [(w, h), (0, h)], fill=shade)
    if water:
        sea = horizon + 40
        d.rectangle([0, sea, w, h], fill=lerp(mid, (20, 40, 80), 0.5))
        for _ in range(45):
            y, x = rng.randint(sea + 10, h), rng.randint(0, w)
            d.rectangle([x, y, x + rng.randint(60, 200), y + 3], fill=lerp(sun, mid, 0.4))
    out = io.BytesIO()
    im.save(out, "JPEG", quality=92)
    return out.getvalue()


PICTURES = {
    "/2026/summer/beach-sunset.jpg": (1, "sunset", True, False),
    "/2026/summer/lake-morning.jpg": (2, "dawn", True, False),
    "/2026/summer/mountain-hike.jpg": (3, "day", False, False),
    "/2026/summer/camping-night.jpg": (4, "night", False, True),
    "/2026/summer/coast-road.jpg": (5, "dusk", True, False),
    "/2026/summer/storm-coming.jpg": (6, "storm", False, False),
    "/2026/city-lights.jpg": (7, "night", True, True),
    "/2026/first-snow.jpg": (8, "storm", False, False),
    "/2026/harbour-dawn.jpg": (9, "dawn", True, False),
    "/2026/hills-at-dusk.jpg": (10, "dusk", False, False),
    "/2026/morning-walk.jpg": (11, "day", True, False),
    "/2026/road-trip.jpg": (12, "sunset", False, False),
    "/2026/stargazing.jpg": (13, "night", False, True),
    "/2026/valley-view.jpg": (14, "day", False, False),
    "/2025/autumn-forest.jpg": (15, "dusk", False, False),
    "/2025/winter-lake.jpg": (16, "storm", True, False),
}


def pdf(title, lines):
    im = Image.new("RGB", (1240, 1754), "white")
    d = ImageDraw.Draw(im)
    d.rectangle([0, 0, 1240, 150], fill=(37, 99, 235))
    d.text((80, 60), title, fill="white", font_size=48)
    y = 230
    for line in lines:
        d.text((80, y), line, fill=(30, 30, 30), font_size=30)
        y += 56
    out = io.BytesIO()
    im.save(out, "PDF", resolution=150)
    return out.getvalue()


DOCUMENTS = {
    "/home/insurance-2026.pdf": pdf("Home insurance 2026", ["Policy for 12 Harbour Road", "Cover: building and contents", "Renews 1 March 2027"]),
    "/home/power-bill-november.pdf": pdf("Power bill - November", ["Usage: 412 kWh", "Due 20 December"]),
    "/tax/2026-return.pdf": pdf("Tax return 2026", ["Prepared for the household", "Filed 30 June"]),
    "/recipes/sourdough.md": b"# Sourdough\n\n- 500 g flour\n- 350 g water\n- 100 g starter\n- 10 g salt\n\nMix, fold four times, shape, prove overnight, bake at 250 C.\n",
    "/recipes/lemon-cake.md": b"# Lemon cake\n\nZest of two lemons, 200 g butter, 200 g sugar, 4 eggs, 200 g flour.\n",
    "/budget-2026.csv": b"month,income,spending\nJanuary,5200,4310\nFebruary,5200,3980\nMarch,5350,4425\n",
    "/notes.txt": b"Renew passports before June.\nBook the car service.\n",
}


def main():
    wait_ready()
    password = secrets.token_urlsafe(12)
    api("POST", "/api/setup", {"username": "admin", "password": password})
    with open(f"{WORK}/admin.json", "w") as f:
        json.dump({"username": "admin", "password": password}, f)
    os.chmod(f"{WORK}/admin.json", 0o600)

    accounts = [("nas-ssd", "/srv/nas-ssd", 400 * GiB), ("office-share", "/srv/office-share", 0), ("usb-archive", "/srv/usb-archive", 0)]
    for name, path, quota in accounts:
        api("POST", "/api/accounts", {"name": name, "provider": "folder", "settings": {"path": path}, "quota": quota})
    api("POST", "/api/pool", {"name": "home", "accounts": [a[0] for a in accounts]})

    api("POST", "/api/volumes", {"name": "photos", "profile": "parity", "quota": 500 * GiB})
    api("POST", "/api/volumes", {"name": "documents", "profile": "mirror3"})
    api("POST", "/api/volumes", {"name": "backups", "profile": "mirror", "quota": 1024 * GiB})

    for user in ("alice", "sam"):
        api("POST", "/api/users", {"name": user, "password": secrets.token_urlsafe(12)})

    def mkdirs(volume, paths):
        for p in sorted({p.rsplit("/", 1)[0] for p in paths if p.count("/") > 1}):
            api("POST", f"/api/files/{volume}/mkdir", {"path": p})

    def put(volume, path, data):
        api("PUT", f"/api/files/{volume}/content?path={urllib.request.quote(path)}", raw=data)

    mkdirs("photos", PICTURES)
    for path, args in PICTURES.items():
        put("photos", path, picture(*args))
    mkdirs("documents", DOCUMENTS)
    for path, data in DOCUMENTS.items():
        put("documents", path, data)
    rng = random.Random(42)
    api("POST", "/api/files/backups/mkdir", {"path": "/laptop"})
    for day, mb in (("2026-11-28", 6), ("2026-12-05", 7), ("2026-12-12", 5)):
        put("backups", f"/laptop/laptop-{day}.tar.zst", rng.randbytes(mb << 20))

    lan = [{"network": "192.168.1.0/24", "writable": True, "user": "alice"}]
    api("POST", "/api/shares", {"name": "family-photos", "volume": "photos", "path": "/", "links": True,
                                "access": [{"user": "alice", "writable": True}, {"user": "sam", "writable": False}], "nfs_clients": lan})
    api("POST", "/api/shares", {"name": "documents", "volume": "documents", "path": "/", "links": True,
                                "access": [{"user": "alice", "writable": True}, {"user": "sam", "writable": True}]})
    api("POST", "/api/shares", {"name": "backups", "volume": "backups", "path": "/", "access": [{"user": "sam", "writable": True}]})

    api("PUT", "/api/settings/links", {"on": True})
    api("POST", "/api/me/links", {"volume": "photos", "path": "/2026/summer"})
    api("POST", "/api/me/links", {"volume": "documents", "path": "/recipes/sourdough.md", "password": secrets.token_urlsafe(8)})

    for volume in ("photos", "documents", "backups"):
        api("POST", f"/api/volumes/{volume}/snapshots", {})
    api("POST", "/api/pool/snapshot", {})
    api("POST", "/api/pool/scrub", {})
    print("demo content ready")


if __name__ == "__main__":
    main()
