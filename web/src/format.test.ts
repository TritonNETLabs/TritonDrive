import { describe, expect, it } from "vitest";
import { agoInSentence, browserName, formatAgo, formatBytes, formatFree, formatTime, joinPath, minutesLeft, parentPath, parseSize, percent, poolFree } from "./format";
import { parseHash } from "./router";

describe("formatBytes", () => {
  it.each([
    [0, "0 B"],
    [512, "512 B"],
    [1536, "1.50 KB"],
    [10 * 1024 * 1024, "10.0 MB"],
    [500 * 1024 ** 3, "500 GB"],
    [3 * 1024 ** 4, "3.00 TB"],
    [-1, "—"],
    [Number.NaN, "—"],
  ])("%d -> %s", (n, want) => expect(formatBytes(n)).toBe(want));

  it("says no limit for -1 free", () => {
    expect(formatFree(-1)).toBe("No limit");
    expect(formatFree(1024)).toBe("1.00 KB");
  });
});

describe("parseSize", () => {
  it.each([
    ["", 0],
    ["2048", 2048],
    ["1 KB", 1024],
    ["1.5tb", 1.5 * 1024 ** 4],
    ["500 GiB", 500 * 1024 ** 3],
    ["10m", 10 * 1024 ** 2],
    ["  3 G ", 3 * 1024 ** 3],
  ])("%s -> %d", (s, want) => expect(parseSize(s)).toBe(want));

  it.each(["lots", "-5 GB", "5 XB", "1,5 GB"])("rejects %s", (s) => expect(parseSize(s)).toBeNull());
});

describe("helpers", () => {
  it("formats times", () => {
    expect(formatTime(undefined)).toBe("Never");
    expect(formatTime("0001-01-01T00:00:00Z")).toBe("Never");
    expect(formatTime("garbage")).toBe("Never");
    expect(formatTime("2026-11-26T10:00:00Z")).not.toBe("Never");
  });
  it("computes percentages", () => {
    expect(percent(5, 0)).toBeNull();
    expect(percent(5, 10)).toBe(50);
    expect(percent(50, 10)).toBe(100);
  });
  it("joins and splits paths", () => {
    expect(joinPath("/", "a")).toBe("/a");
    expect(joinPath("/a", "b")).toBe("/a/b");
    expect(parentPath("/a/b")).toBe("/a");
    expect(parentPath("/a")).toBe("/");
    expect(parentPath("/a/b/")).toBe("/a");
  });
  it("parses hash routes", () => {
    expect(parseHash("")).toMatchObject({ page: "", args: [] });
    const r = parseHash("#/files/my%20vol?path=%2Fdocs");
    expect(r.page).toBe("files");
    expect(r.args).toEqual(["my vol"]);
    expect(r.query.get("path")).toBe("/docs");
  });
});

describe("relative times and pool space", () => {
  const now = Date.parse("2026-11-26T12:00:00Z");
  it.each([
    [undefined, "Never"],
    ["0001-01-01T00:00:00Z", "Never"],
    ["2026-11-26T11:59:40Z", "just now"],
    ["2026-11-26T11:55:00Z", "5 min ago"],
    ["2026-11-26T09:00:00Z", "3 h ago"],
    ["2026-11-25T12:00:00Z", "1 day ago"],
    ["2026-11-23T12:00:00Z", "3 days ago"],
  ])("formatAgo(%s) = %s", (iso, want) => expect(formatAgo(iso, now)).toBe(want));

  it("falls back to a date after a week, and reads mid-sentence", () => {
    expect(formatAgo("2026-10-01T12:00:00Z", now)).not.toMatch(/ago/);
    expect(agoInSentence(undefined)).toBe("never");
    expect(agoInSentence("2026-11-26T11:55:00Z", now)).toBe("5 min ago");
  });

  it("caps an account's free space by its storage limit", () => {
    expect(poolFree({ free: 100, quota: 0, stored: 10 })).toBe(100);
    expect(poolFree({ free: 100, quota: 50, stored: 10 })).toBe(40);
    expect(poolFree({ free: 20, quota: 50, stored: 10 })).toBe(20);
    expect(poolFree({ free: -1, quota: 50, stored: 60 })).toBe(0);
    expect(poolFree({ free: -1, quota: 0, stored: 0 })).toBe(-1);
  });

  it("rounds to three significant digits after rounding", () => {
    expect(formatBytes(99.996 * 1024 ** 3)).toBe("100 GB");
    expect(formatBytes(9.999 * 1024 ** 2)).toBe("10.0 MB");
  });

  it("names browsers from their User-Agent (ADR-0057)", () => {
    const cases: [string, string][] = [
      ["Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:140.0) Gecko/20100101 Firefox/140.0", "Firefox on Windows"],
      ["Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Safari/537.36 Edg/141.0.0.0", "Edge on Windows"],
      ["Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.5 Safari/605.1.15", "Safari on a Mac"],
      ["Mozilla/5.0 (iPhone; CPU iPhone OS 18_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/141.0 Mobile/15E148 Safari/604.1", "Chrome on iPhone"],
      ["Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Mobile Safari/537.36", "Chrome on Android"],
      ["Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Safari/537.36 OPR/120.0.0.0", "Opera on Linux"],
      ["curl/8.14.1", "curl"],
      ["Go-http-client/1.1", "Go-http-client"],
      ["", "Unknown browser"],
    ];
    for (const [agent, want] of cases) expect(browserName(agent)).toBe(want);
  });

  it("says how long is left", () => {
    const now = Date.parse("2026-12-07T10:00:00Z");
    expect(minutesLeft("2026-12-07T10:00:20Z", now)).toBe("1 more minute");
    expect(minutesLeft("2026-12-07T10:52:00Z", now)).toBe("52 more minutes");
    expect(minutesLeft("2026-12-07T12:00:00Z", now)).toBe("2 more hours");
    expect(minutesLeft("2026-12-07T09:00:00Z", now)).toBe("1 more minute");
  });
});
