import { describe, expect, it } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { Account, Day, PoolStatus, Provider, Space } from "../api";
import { fakeServer } from "../test/fakeServer";
import { Accounts } from "./Accounts";
import { Pool } from "./Pool";
import { SpaceCard, gainOf, lastRun, restText, utcTime } from "./Space";
import { totalsOf } from "./Traffic";

// The pool's space, rebalancing, daily limits and traffic (ADR-0037).

const GB = 1024 ** 3;

function day(d: string, extra: Partial<Day> = {}): Day {
  return { day: d, bytes_up: 0, bytes_down: 0, upkeep_up: 0, upkeep_down: 0, upload_bps: 0, download_bps: 0, requests: 0, errors: 0, throttled: 0, ...extra };
}

function account(name: string, extra: Partial<Account> = {}): Account {
  return {
    name, provider: "gdrive", domain: `g/${name}`, quota: 0, in_pool: true, draining: false,
    total: 100 * GB, used: 40 * GB, free: 60 * GB, needs_size: false, created: "", stored: 30 * GB, shards: 3, healthy: true, full: false,
    daily_upload: 750 * GB, daily_download: 10 * 1024 * GB, auto_rebalance: false, reserve: 2 * GB, target: 30 * GB, auto_target: 30 * GB,
    today: day("2026-11-30"),
    ...extra,
  };
}

function space(extra: Partial<Space> = {}): Space {
  return { profile: "mirror", room: 100 * GB, after: 150 * GB, auto_after: 120 * GB, to_move: 40 * GB, auto_to_move: 20 * GB, days: 1, auto_days: 3, ...extra };
}

function pool(accounts: Account[], sp: Space): PoolStatus {
  return { exists: true, name: "home", id: "p1", health: "healthy", accounts, blocks: 9, logical_bytes: 90 * GB, stored_bytes: 180 * GB, degraded_blocks: 0, repair_queue: 0, space: sp };
}

describe("space", () => {
  it("formats rests, runs and gains", () => {
    const now = new Date("2026-11-30T15:00:00Z");
    expect(utcTime("2026-11-30T16:05:00Z", now)).toBe("16:05 UTC");
    expect(utcTime("2026-12-01T00:00:00Z", now)).toMatch(/Dec 1, 00:00 UTC|1 Dec, 00:00 UTC/);
    expect(restText({ reason: "refusing", until: "2026-11-30T16:05:00Z" })).toMatch(/^Refusing uploads: tried again at/);
    expect(restText({ reason: "daily-limit", until: "2026-12-01T00:00:00Z" })).toMatch(/^Daily upload limit reached: it takes no new data until .+\. New data goes to the other accounts, if there are enough of them$/);
    expect(gainOf(-1, -1)).toBe(0);
    expect(gainOf(10, 5)).toBe(0);
    expect(gainOf(10, 15)).toBe(5);
    expect(lastRun({ running: false, auto: true, started: "", finished: new Date().toISOString(), to_move: 0, moved: GB, stopped: "daily-limits" })).toMatch(
      /^Automatic rebalancing stopped for the day .* at the accounts' daily limits, after moving 1.00 GB\.$/,
    );
    expect(lastRun({ running: false, auto: false, started: "", to_move: 0, moved: 0, error: "boom" })).toMatch(/^Rebalancing failed .*: boom$/);
  });

  it("shows the room, starts rebalancing and picks accounts for automatic rebalancing", async () => {
    const accounts = [
      account("a", { stored: 50 * GB, used: 60 * GB, free: 40 * GB, target: 30 * GB, today: day("2026-11-30", { bytes_up: 210 * GB, bytes_down: GB }) }),
      account("b", { auto_rebalance: true, rest: { reason: "daily-limit", until: "2026-12-01T00:00:00Z" } }),
      account("c", { provider: "s3", total: 0, free: -1, used: 0, daily_upload: 0, daily_download: 0, quota: 500 * GB }),
    ];
    const calls = fakeServer({
      "GET /api/pool": pool(accounts, space()),
      "GET /api/accounts": accounts,
      "GET /api/profiles": [],
      "POST /api/pool/rebalance": undefined,
      "PATCH /api/accounts/a": undefined,
    });
    render(<Pool onChange={() => {}} />);
    const card = (await screen.findByRole("heading", { name: "Space" })).closest(".card") as HTMLElement;
    expect(within(card).getByText("+50.0 GB")).toBeInTheDocument();
    expect(within(card).getByText("moves 40.0 GB")).toBeInTheDocument();
    expect(within(card).getByText("100 GB")).toBeInTheDocument(); // room now
    expect(within(card).getByText("for mirror volumes")).toBeInTheDocument();
    expect(within(card).getByText(/50.0 GB pool data · 10.0 GB owner's files · 40.0 GB free · 30.0 GB after rebalancing/)).toBeInTheDocument();
    expect(within(card).getByText(/↑ 210 GB of 750 GB · ↓ 1.00 GB of 10.0 TB/)).toBeInTheDocument();
    expect(within(card).getByText(/Resting until/)).toBeInTheDocument();
    expect(within(card).getByText(/30.0 GB pool data · the pool may store 500 GB/)).toBeInTheDocument();
    expect(within(card).getByText(/Tick at least one more account/)).toBeInTheDocument();
    expect(within(card).getByRole("meter", { name: /a: 50.0 GB pool data, 10.0 GB owner's files, 2.00 GB kept free/ })).toBeInTheDocument();

    const user = userEvent.setup();
    await user.click(within(card).getByRole("button", { name: "Rebalance now" }));
    await waitFor(() => expect(calls.some((c) => c.method === "POST" && c.path === "/api/pool/rebalance")).toBe(true));
    await user.click(within(card).getByRole("checkbox", { name: "Automatic rebalancing for a" }));
    await waitFor(() => expect(calls.find((c) => c.method === "PATCH")?.body).toEqual({ auto_rebalance: true }));
  });

  it("follows a running rebalance and stops it", async () => {
    const accounts = [account("a", { auto_rebalance: true }), account("b", { auto_rebalance: true })];
    const sp = space({ rebalance: { running: true, auto: false, started: "2026-11-30T10:00:00Z", to_move: 40 * GB, moved: 10 * GB, paused_until: "2026-12-01T00:00:00Z" } });
    const calls = fakeServer({ "DELETE /api/pool/rebalance": undefined, "GET /api/pool": pool(accounts, sp) });
    render(<SpaceCard pool={pool(accounts, sp)} onChanged={() => {}} />);
    expect(screen.getByText("Rebalancing: 10.0 GB of 40.0 GB moved")).toBeInTheDocument();
    expect(screen.getByRole("progressbar", { name: "Rebalancing" })).toHaveAttribute("aria-valuenow", String(10 * GB));
    expect(screen.getByText(/Paused until .*00:00 UTC: the accounts reached today's share of their daily limits/)).toBeInTheDocument();
    expect(screen.getByText(/could add \+20.0 GB of room/)).toBeInTheDocument();
    expect(screen.getByText(/about 3 for this one/)).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Rebalance now" })).not.toBeInTheDocument();
    await userEvent.setup().click(screen.getByRole("button", { name: "Stop" }));
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE")).toBe(true));
  });

  it("says when there is nothing to gain", () => {
    const sp = space({ after: 100 * GB, rebalance: { running: false, auto: true, started: "", finished: new Date().toISOString(), to_move: 0, moved: 5 * GB, stopped: "balanced" } });
    render(<SpaceCard pool={pool([account("a")], sp)} onChanged={() => {}} />);
    expect(screen.getByText("Nothing")).toBeInTheDocument();
    expect(screen.getByText(/Nothing to move now\. Automatic rebalancing finished .* after moving 5.00 GB\./)).toBeInTheDocument();
    expect(screen.getByText(/Tick accounts to let TritonDrive rebalance them on its own/)).toBeInTheDocument();
    expect(screen.queryByText(/no size/)).not.toBeInTheDocument();
  });

  it("says why rebalancing gains nothing while members have no size", () => {
    const members = [account("a"), account("b", { total: 0, free: -1, needs_size: true }), account("c", { total: 0, free: -1, needs_size: true })];
    const { unmount } = render(<SpaceCard pool={pool(members, space({ after: 100 * GB }))} onChanged={() => {}} />);
    expect(screen.getByText("Nothing")).toBeInTheDocument();
    expect(screen.getByText("until every account has a size")).toBeInTheDocument();
    expect(screen.getByText("b, c have no size.")).toBeInTheDocument();
    expect(screen.getByText(/They report none, so the pool can't count their room, and rebalancing would fill them as if they never ran out\. Set the most/)).toBeInTheDocument();
    expect(screen.getAllByText(/· no size set/)).toHaveLength(2);
    unmount();
    // Enough of them for any stripe: the room is unlimited.
    render(<SpaceCard pool={pool(members.slice(1), space({ room: -1, after: -1, auto_after: -1 }))} onChanged={() => {}} />);
    expect(screen.getByText(/which leaves the pool's room unlimited and nothing for rebalancing to even out/)).toBeInTheDocument();
  });
});

describe("limits and traffic", () => {
  const google: Provider = { id: "gdrive", label: "Google Drive", description: "", oauth: true, fields: null, reports_size: true, daily_upload: 750 * GB, daily_download: 10 * 1024 * GB };

  it("sets daily limits with the provider's shown, and shows today's traffic", async () => {
    const calls = fakeServer({
      "GET /api/accounts": [account("g1", { today: day("2026-11-30", { bytes_up: 75 * GB, bytes_down: 2 * GB }), rest: { reason: "refusing", until: "2026-11-30T16:05:00Z" } })],
      "GET /api/providers": [google],
      "PATCH /api/accounts/g1": undefined,
    });
    render(<Accounts query={new URLSearchParams()} />);
    const card = await screen.findByRole("article", { name: "g1" });
    expect(within(card).getByText(/↑ 75.0 GB of 750 GB · ↓ 2.00 GB of 10.0 TB/)).toBeInTheDocument();
    expect(within(card).getByText(/Refusing uploads: tried again at/)).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(within(card).getByRole("button", { name: "Actions for g1" }));
    await user.click(within(screen.getByRole("menu")).getByRole("menuitem", { name: "Limits" }));
    const dialog = screen.getByRole("dialog", { name: "Limits for g1" });
    expect(within(dialog).getByText(/Google Drive allows 750 GB of uploads and about 10.0 TB of downloads a day/)).toBeInTheDocument();
    expect(within(dialog).getByLabelText(/Daily upload limit/)).toHaveValue("750 GB");
    await user.clear(within(dialog).getByLabelText(/Daily upload limit/));
    await user.type(within(dialog).getByLabelText(/Daily upload limit/), "500 GB");
    await user.clear(within(dialog).getByLabelText(/Daily download limit/));
    await user.type(within(dialog).getByLabelText(/Daily download limit/), "much");
    await user.click(within(dialog).getByRole("button", { name: "Save" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("Enter the daily limits as sizes such as 500 GB");
    await user.clear(within(dialog).getByLabelText(/Daily download limit/));
    await user.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls.find((c) => c.method === "PATCH")?.body).toEqual({ quota: 0, daily_upload: 500 * GB, daily_download: 0 }));
  });

  it("shows an account's traffic by day", async () => {
    const days = [day("2026-11-28"), day("2026-11-29", { bytes_up: 4 * GB, upkeep_up: GB, upload_bps: 4 * 1024 ** 2, throttled: 2 }), day("2026-11-30", { bytes_down: GB, upkeep_down: GB, download_bps: 8 * 1024 ** 2 })];
    const calls = fakeServer({
      "GET /api/accounts": [account("g1")],
      "GET /api/providers": [google],
      "GET /api/accounts/g1/traffic": days,
    });
    render(<Accounts query={new URLSearchParams()} />);
    const card = await screen.findByRole("article", { name: "g1" });
    const user = userEvent.setup();
    await user.click(within(card).getByRole("button", { name: "Actions for g1" }));
    await user.click(within(screen.getByRole("menu")).getByRole("menuitem", { name: "Traffic history" }));
    const dialog = screen.getByRole("dialog", { name: "Traffic of g1" });
    expect(await within(dialog).findByRole("img", { name: "Uploaded and downloaded per UTC day" })).toBeInTheDocument();
    const rows = within(dialog).getAllByRole("row");
    expect(rows).toHaveLength(3); // the header, then the two days with traffic, newest first
    expect(rows[1]).toHaveTextContent("2026-11-30");
    expect(rows[2]).toHaveTextContent(/2026-11-294.00 GB1.00 GB upkeep.*4.00 MB\/s.*2/);
    expect(within(dialog).getByText(/In all: ↑ 4.00 GB \(1.00 GB upkeep\) at 4.00 MB\/s · ↓ 1.00 GB \(1.00 GB upkeep\) at 8.00 MB\/s/)).toBeInTheDocument();
    expect(within(dialog).getByText(/Daily upload limit, 750 GB/)).toBeInTheDocument();
    await user.selectOptions(within(dialog).getByLabelText("Show"), "90");
    await waitFor(() => expect(calls.some((c) => c.path === "/api/accounts/g1/traffic?days=90")).toBe(true));
    expect(calls.some((c) => c.path === "/api/accounts/g1/traffic?days=30")).toBe(true);
  });

  it("totals speeds by the bytes they moved", () => {
    const t = totalsOf([day("a", { bytes_up: 100, upload_bps: 10 }), day("b", { bytes_up: 300, upload_bps: 100 }), day("c")]);
    expect(t.up).toBe(400);
    expect(t.uploadBps).toBeCloseTo(400 / (10 + 3));
    expect(t.downloadBps).toBe(0);
  });
});
