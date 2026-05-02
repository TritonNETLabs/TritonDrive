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
  const digits = i === 0 || v >= 100 ? 0 : v >= 10 ? 1 : 2;
  return `${v.toFixed(digits)} ${units[i]}`;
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
