import { describe, expect, it } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { Account, AccountPerformance, Performance, SpeedPoint, SpeedWindow } from "./api";
import { ToastProvider } from "./components";
import { formatLatency, formatSpeed } from "./format";
import { figuresOf } from "./speed";
import { fakeServer } from "./test/fakeServer";
import { Accounts } from "./pages/Accounts";
import { Pool } from "./pages/Pool";
import { Dashboard } from "./pages/Dashboard";

const MB = 1024 ** 2;
const GB = 1024 ** 3;

function win(extra: Partial<SpeedWindow> = {}): SpeedWindow {
  return { seconds: 300, download_bps: 0, upload_bps: 0, bytes_down: 0, bytes_up: 0, latency_p50: 0, latency_p95: 0, requests: 0, errors: 0, throttled: 0, ...extra };
}

function history(busy: boolean): SpeedPoint[] {
  return Array.from({ length: 60 }, (_, i) => ({
    t: new Date(Date.now() - (59 - i) * 60_000).toISOString(),
    download_bps: busy && i > 50 ? 10 * MB : 0,
    upload_bps: busy && i > 55 ? 2 * MB : 0,
    bytes_down: 0,
    bytes_up: 0,
  }));
}

function perfOf(name: string, extra: Partial<AccountPerformance> = {}): AccountPerformance {
  return { name, provider: "folder", in_pool: true, recent: win(), hour: win({ seconds: 3600 }), history: history(false), ...extra };
}

const minutesAgo = (m: number) => new Date(Date.now() - m * 60_000).toISOString();

function account(name: string, extra: Partial<Account> = {}): Account {
  return {
    name, provider: "folder", domain: `folder/${name}`, quota: 0, in_pool: true, draining: false,
    total: 100 * GB, used: 40 * GB, free: 60 * GB, needs_size: false, created: "", stored: GB, shards: 3, healthy: true, full: false,
    daily_upload: 0, daily_download: 0, auto_rebalance: false, reserve: 0, target: GB, auto_target: GB,
    today: { day: "2026-11-30", bytes_up: 0, bytes_down: 0, upkeep_up: 0, upkeep_down: 0, upload_bps: 0, download_bps: 0, requests: 0, errors: 0, throttled: 0 },
    ...extra,
  };
}

describe("speed formats", () => {
  it.each([
    [0, "—"],
    [undefined, "—"],
    [Number.NaN, "—"],
    [512, "512 B/s"],
    [10 * MB, "10.0 MB/s"],
  ])("formatSpeed(%s) = %s", (n, want) => expect(formatSpeed(n)).toBe(want));

  it.each([
    [0, "—"],
    [null, "—"],
    [0.0004, "<1 ms"],
    [0.045, "45 ms"],
    [1.25, "1.3 s"],
    [12.4, "12 s"],
  ])("formatLatency(%s) = %s", (s, want) => expect(formatLatency(s)).toBe(want));

  it("prefers recent traffic, then the hour, then the latest speed test", () => {
    const now = Date.parse("2026-11-27T12:00:00Z");
    const test = { at: "2026-11-27T11:57:00Z", download_bps: 30 * MB, upload_bps: 5 * MB, latency: 0.02, bytes: 8 * MB };
    expect(figuresOf(perfOf("a"), now)).toBeNull();
    expect(figuresOf(perfOf("a", { speed_test: { ...test, error: "upload: no" } }), now)).toBeNull();
    expect(figuresOf(perfOf("a", { speed_test: test }), now)).toMatchObject({ download: 30 * MB, source: "speed test, 3 min ago" });
    const hour = perfOf("a", { speed_test: test, hour: win({ download_bps: MB, errors: 2 }) });
    expect(figuresOf(hour, now)).toMatchObject({ download: MB, source: "last hour", errors: 2 });
    const recent = { ...hour, recent: win({ upload_bps: 4 * MB, latency_p50: 0.03 }) };
    expect(figuresOf(recent, now)).toMatchObject({ download: 0, upload: 4 * MB, latency: 0.03, source: "last 5 minutes" });
  });
});

describe("speeds in the pages", () => {
  it("shows each account's speed and runs a speed test", async () => {
    let perf: Performance = {
      accounts: [
        perfOf("disk1", {
          recent: win({ download_bps: 10 * MB, upload_bps: 2 * MB, latency_p50: 0.045, errors: 2, throttled: 1 }),
          history: history(true),
          speed_test: { at: minutesAgo(3), download_bps: 30 * MB, upload_bps: 5 * MB, latency: 0.02, bytes: 8 * MB },
        }),
        perfOf("disk2", { in_pool: false }),
      ],
      pool: { recent: win(), hour: win(), history: history(false) },
    };
    const calls = fakeServer({
      "GET /api/accounts": [account("disk1"), account("disk2", { in_pool: false })],
      "GET /api/providers": [],
      "GET /api/performance": () => perf,
      "POST /api/accounts/disk2/speedtest": () => {
        const t = { at: new Date().toISOString(), download_bps: 40 * MB, upload_bps: 8 * MB, latency: 0.012, bytes: 8 * MB };
        perf = { ...perf, accounts: [perf.accounts[0], { ...perf.accounts[1], speed_test: t }] };
        return t;
      },
    });
    render(
      <ToastProvider>
        <Accounts query={new URLSearchParams()} />
      </ToastProvider>,
    );
    const busy = await screen.findByRole("article", { name: "disk1" });
    await within(busy).findByText("10.0 MB/s");
    expect(within(busy).getByText("2.00 MB/s")).toBeInTheDocument();
    expect(within(busy).getByText("45 ms")).toBeInTheDocument();
    expect(within(busy).getByText("From traffic, last 5 minutes")).toBeInTheDocument();
    expect(within(busy).getByText(/2 failed requests · throttled 1 time by the provider/)).toBeInTheDocument();
    expect(within(busy).getByText(/Speed test 3 min ago/)).toHaveTextContent("↓ 30.0 MB/s · ↑ 5.00 MB/s · 20 ms");
    expect(within(busy).getByRole("img", { name: /speed per minute/ })).toBeInTheDocument();

    const idle = screen.getByRole("article", { name: "disk2" });
    expect(within(idle).getByText("No traffic in the last hour")).toBeInTheDocument();
    expect(within(idle).getByText("Not tested yet")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(within(idle).getByRole("button", { name: "Test speed" }));
    expect(await screen.findByText("disk2: ↓ 40.0 MB/s · ↑ 8.00 MB/s")).toBeInTheDocument();
    expect(screen.getByText("Response time 12 ms")).toBeInTheDocument();
    expect(await within(idle).findByText(/Speed test just now/)).toHaveTextContent("↓ 40.0 MB/s");
    expect(calls.filter((c) => c.path === "/api/accounts/disk2/speedtest" && c.method === "POST")).toHaveLength(1);
  });

  it("reports a failed speed test", async () => {
    fakeServer({
      "GET /api/accounts": [account("disk1")],
      "GET /api/providers": [],
      "GET /api/performance": { accounts: [perfOf("disk1")], pool: { recent: win(), hour: win(), history: [] } },
      "POST /api/accounts/disk1/speedtest": { at: new Date().toISOString(), download_bps: 0, upload_bps: 0, latency: 0, bytes: 0, error: "upload: bucket is full" },
    });
    render(
      <ToastProvider>
        <Accounts query={new URLSearchParams()} />
      </ToastProvider>,
    );
    const card = await screen.findByRole("article", { name: "disk1" });
    await userEvent.setup().click(await within(card).findByRole("button", { name: "Test speed" }));
    expect(await screen.findByText("Speed test of disk1 failed")).toBeInTheDocument();
    expect(screen.getByText("upload: bucket is full")).toBeInTheDocument();
  });

  it("shows the pool's speed, the cache and each member's speed", async () => {
    fakeServer({
      "GET /api/pool": {
        exists: true, name: "home", id: "p1", health: "healthy", created: "2026-11-26T10:00:00Z",
        accounts: [account("a"), account("b")], blocks: 3, logical_bytes: GB, stored_bytes: 2 * GB, degraded_blocks: 0, repair_queue: 0, jobs: [],
      },
      "GET /api/accounts": [account("a"), account("b")],
      "GET /api/profiles": [],
      "GET /api/performance": {
        accounts: [perfOf("a", { speed_test: { at: minutesAgo(3), download_bps: 30 * MB, upload_bps: 5 * MB, latency: 0.02, bytes: 8 * MB } }), perfOf("b")],
        pool: { recent: win({ download_bps: 20 * MB, upload_bps: 4 * MB, bytes_down: 300 * MB, bytes_up: 100 * MB }), hour: win(), history: history(true) },
        cache: { hits: 3, misses: 1, hit_ratio: 0.75, used_bytes: GB, max_bytes: 2 * GB, dirty_bytes: 0 },
      },
    });
    render(<Pool onChange={() => {}} />);
    expect(await screen.findByText("Read speed")).toBeInTheDocument();
    expect(screen.getByText("20.0 MB/s")).toBeInTheDocument();
    expect(screen.getByText("4.00 MB/s")).toBeInTheDocument();
    expect(screen.getByText("400 MB")).toBeInTheDocument(); // moved, last 5 minutes
    expect(screen.getByText("75%")).toBeInTheDocument();
    expect(screen.getByText(/Reads and writes of the pool's blocks, last 5 minutes/)).toBeInTheDocument();
    const rowA = screen.getByRole("row", { name: /folder\/a/ });
    expect(within(rowA).getByText("↓ 30.0 MB/s")).toBeInTheDocument();
    expect(within(rowA).getByText(/speed test, 3 min ago/)).toBeInTheDocument();
    const rowB = screen.getByRole("row", { name: /folder\/b/ });
    expect(within(rowB).getByRole("button", { name: "Test speed" })).toBeInTheDocument();
  });

  it("summarises speeds on the overview", async () => {
    fakeServer({
      "GET /api/accounts": [account("a"), account("b")],
      "GET /api/pool": { exists: true, name: "home", health: "healthy", degraded_blocks: 0 },
      "GET /api/volumes": [{ name: "media", profile: "single", quota: 0, used: GB, free: 9 * GB, created: "" }],
      "GET /api/shares": [{ name: "s" }],
      "GET /api/performance": {
        accounts: [perfOf("a", { hour: win({ download_bps: 6 * MB, upload_bps: 3 * MB }) }), perfOf("b"), perfOf("c", { in_pool: false })],
        pool: { recent: win(), hour: win(), history: history(false) },
      },
    });
    render(<Dashboard />);
    expect(await screen.findByText(/No reads or writes in the last hour/)).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Test accounts" })).toHaveAttribute("href", "#/accounts");
    const table = screen.getByRole("table", { name: "Speed by account" });
    await waitFor(() => expect(within(table).getAllByRole("row")).toHaveLength(2)); // c is not in the pool
    expect(within(table).getByRole("row", { name: /^a/ })).toHaveTextContent("↓ 6.00 MB/s↑ 3.00 MB/slast hour");
    expect(within(table).getByRole("row", { name: /^b/ })).toHaveTextContent("not measured yet");
  });
});
