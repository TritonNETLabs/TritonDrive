import { describe, expect, it } from "vitest";
import { formatBytes, formatFree, formatTime, joinPath, parentPath, parseSize, percent } from "./format";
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
