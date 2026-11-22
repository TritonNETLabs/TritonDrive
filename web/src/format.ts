const units = ["B", "KB", "MB", "GB", "TB", "PB"];

/** formatBytes renders a byte count in binary units: 1536 -> "1.5 KB". */
export function formatBytes(n: number): string {
  if (!Number.isFinite(n) || n < 0) return "—";
  let i = 0;
  let v = n;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  // Three significant digits, judged after rounding (99.96 -> "100", not "100.0").
  let digits = i === 0 ? 0 : 2;
  while (digits > 0 && Number(v.toFixed(digits)) >= 10 ** (3 - digits)) digits--;
  return `${v.toFixed(digits)} ${units[i]}`;
}

/** formatSpeed renders bytes per second: 1572864 -> "1.50 MB/s"; 0 or
 * nothing measured -> "—". */
export function formatSpeed(bps: number | undefined | null): string {
  if (!bps || !Number.isFinite(bps) || bps <= 0) return "—";
  return `${formatBytes(bps)}/s`;
}

/** formatLatency renders seconds as a response time: 0.0004 -> "<1 ms",
 * 0.045 -> "45 ms", 1.25 -> "1.3 s"; 0 or nothing -> "—". */
export function formatLatency(seconds: number | undefined | null): string {
  if (!seconds || !Number.isFinite(seconds) || seconds <= 0) return "—";
  const ms = seconds * 1000;
  if (ms < 1) return "<1 ms";
  if (ms < 1000) return `${Math.round(ms)} ms`;
  return `${seconds.toFixed(seconds < 10 ? 1 : 0)} s`;
}

/** formatFree renders a free-space figure where -1 means "no known limit". */
export function formatFree(n: number): string {
  return n < 0 ? "No limit" : formatBytes(n);
}

/**
 * parseSize reads "500 GB", "1.5tb", "2048" (bytes) or "" (0, meaning none).
 * It returns null for anything else.
 */
export function parseSize(text: string): number | null {
  const s = text.trim().toUpperCase();
  if (s === "") return 0;
  const m = /^(\d+(?:\.\d+)?)\s*(B|K|KB|KIB|M|MB|MIB|G|GB|GIB|T|TB|TIB|P|PB|PIB)?$/.exec(s);
  if (!m) return null;
  const unit = (m[2] ?? "B")[0];
  const power = "BKMGTP".indexOf(unit);
  return Math.round(parseFloat(m[1]) * 1024 ** power);
}

/** formatTime renders an ISO time as local date and time, or "Never". */
export function formatTime(iso?: string | null): string {
  if (!iso) return "Never";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime()) || d.getFullYear() < 2000) return "Never";
  return d.toLocaleString();
}

/** formatAgo renders an ISO time relative to now: "just now", "5 min ago",
 * "3 h ago", "2 days ago", then the date; "Never" when unset. */
export function formatAgo(iso?: string | null, now: number = Date.now()): string {
  if (!iso) return "Never";
  const t = new Date(iso).getTime();
  if (Number.isNaN(t) || new Date(iso).getFullYear() < 2000) return "Never";
  const s = Math.round((now - t) / 1000);
  if (s < 45) return "just now";
  if (s < 3600) return `${Math.round(s / 60)} min ago`;
  if (s < 86400) return `${Math.round(s / 3600)} h ago`;
  if (s < 7 * 86400) {
    const d = Math.round(s / 86400);
    return `${d} day${d === 1 ? "" : "s"} ago`;
  }
  return new Date(t).toLocaleDateString();
}

/** browserName names a browser from its User-Agent: "Firefox on Windows".
 * Other clients are named by their first word, such as "curl". */
export function browserName(agent: string): string {
  const a = agent.trim();
  if (!a) return "Unknown browser";
  const browser = /Edg(e|A|iOS)?\//.test(a)
    ? "Edge"
    : /OPR\/|Opera/.test(a)
      ? "Opera"
      : /Firefox\/|FxiOS\//.test(a)
        ? "Firefox"
        : /Chrome\/|CriOS\//.test(a)
          ? "Chrome"
          : /Safari\//.test(a)
            ? "Safari"
            : "";
  const system = /iPhone/.test(a)
    ? "iPhone"
    : /iPad/.test(a)
      ? "iPad"
      : /Android/.test(a)
        ? "Android"
        : /CrOS/.test(a)
          ? "ChromeOS"
          : /Windows/.test(a)
            ? "Windows"
            : /Mac OS X|Macintosh/.test(a)
              ? "a Mac"
              : /Linux/.test(a)
                ? "Linux"
                : "";
  if (!browser) return a.split(/[\s/]/)[0] || "Unknown browser";
  return system ? `${browser} on ${system}` : browser;
}

/** minutesLeft says how long until an ISO time, in words: "52 more minutes". */
export function minutesLeft(iso: string, now: number = Date.now()): string {
  const m = Math.max(1, Math.ceil((new Date(iso).getTime() - now) / 60000));
  if (m === 1) return "1 more minute";
  if (m < 90) return `${m} more minutes`;
  return `${Math.round(m / 60)} more hours`;
}

/** agoInSentence is formatAgo for use mid-sentence ("last check never"). */
export function agoInSentence(iso?: string | null, now?: number): string {
  const s = formatAgo(iso, now);
  return s === "Never" ? "never" : s;
}

/** poolFree is how much more the pool may put in an account: its free space,
 * capped by the account's storage limit; -1 when neither is known. */
export function poolFree(a: { free: number; quota: number; stored: number }): number {
  if (a.quota <= 0) return a.free;
  const left = Math.max(0, a.quota - a.stored);
  return a.free < 0 ? left : Math.min(a.free, left);
}

/** percent is used/total as 0-100, or null when the total is unknown. */
export function percent(used: number, total: number): number | null {
  if (total <= 0) return null;
  return Math.min(100, Math.max(0, (used / total) * 100));
}

/** joinPath joins a folder path and a name: ("/a", "b") -> "/a/b". */
export function joinPath(dir: string, name: string): string {
  return (dir.endsWith("/") ? dir : dir + "/") + name;
}

/** parentPath returns the folder holding a path: "/a/b" -> "/a". */
export function parentPath(p: string): string {
  const i = p.replace(/\/+$/, "").lastIndexOf("/");
  return i <= 0 ? "/" : p.slice(0, i);
}
