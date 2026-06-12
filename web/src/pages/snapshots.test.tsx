import { describe, expect, it } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { Profile } from "../api";
import { fakeServer } from "../test/fakeServer";
import { Volumes } from "./Volumes";
import { Files } from "./Files";
import { scheduleSummary } from "./Snapshots";

// Volume snapshots in the web app (ADR-0021).

const GB = 1024 ** 3;
const single: Profile = {
  name: "single", label: "Single", description: "single profile", needs: 1, survives: 0, overhead: 1, available: true, free_data: -1, blocks: 0, bytes: 0,
};
const policy = { hourly: 24, daily: 14, weekly: 8, monthly: 0, lock_days: 0 };
const vol = { name: "media", profile: "single", quota: 0, used: GB, free: -1, created: "", snapshots: policy };
const later = new Date(Date.now() + 86400000).toISOString();
const snaps = [
  { id: 7, name: "", auto: true, created: "2026-11-27T10:00:00Z", locked_until: later },
  { id: 5, name: "Before the upgrade", auto: false, created: "2026-11-26T09:00:00Z" },
];

describe("Snapshots", () => {
  it("summarises schedules", () => {
    expect(scheduleSummary(policy)).toBe("Keeps 24 hourly · 14 daily · 8 weekly");
    expect(scheduleSummary({ ...policy, hourly: 0, weekly: 0, lock_days: 1 })).toBe("Keeps 14 daily · locked 1 day");
    expect(scheduleSummary({ hourly: 0, daily: 0, weekly: 0, monthly: 0, lock_days: 3 })).toBe("Scheduled snapshots off");
    expect(scheduleSummary(undefined)).toBe("");
  });

  it("lists, takes and deletes snapshots and saves the schedule", async () => {
    let list = [...snaps];
    const calls = fakeServer({
      "GET /api/volumes": [vol],
      "GET /api/profiles": [single],
      "GET /api/pool": { exists: true },
      "GET /api/volumes/media/snapshots": () => ({ snapshots: list, held: 3 * GB }),
      "POST /api/volumes/media/snapshots": (b: unknown) => {
        const s = { id: 9, name: (b as { name: string }).name, auto: false, created: "2026-11-27T11:00:00Z" };
        list = [s, ...list];
        return s;
      },
      "DELETE /api/volumes/media/snapshots/5": () => {
        list = list.filter((s) => s.id !== 5);
      },
      "PATCH /api/volumes/media": undefined,
    });
    render(<Volumes />);
    const card = await screen.findByRole("article", { name: "media" });
    expect(within(card).getByText("Keeps 24 hourly · 14 daily · 8 weekly")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(within(card).getByRole("button", { name: "Snapshots" }));
    const dialog = screen.getByRole("dialog", { name: "Snapshots of media" });
    expect(await within(dialog).findByText("3.00 GB held only by snapshots")).toBeInTheDocument();
    expect(calls.find((c) => c.path.startsWith("/api/volumes/media/snapshots"))?.path).toBe("/api/volumes/media/snapshots?held=true");
    expect(within(dialog).getByText("Before the upgrade")).toBeInTheDocument();
    expect(within(dialog).getByText("Scheduled")).toBeInTheDocument();
    expect(within(dialog).getByText(/Locked until/)).toBeInTheDocument();
    const browse = within(dialog).getAllByRole("link", { name: "Browse" });
    expect(browse[1]).toHaveAttribute("href", "#/files/media?path=%2F&snapshot=5");
    const deletes = within(dialog).getAllByRole("button", { name: /Delete the snapshot of/ });
    expect(deletes[0]).toBeDisabled(); // locked
    expect(deletes[1]).toBeEnabled();

    await user.type(within(dialog).getByLabelText("Label"), "Mine");
    await user.click(within(dialog).getByRole("button", { name: "Take snapshot now" }));
    await waitFor(() => expect(calls.find((c) => c.method === "POST")?.body).toEqual({ name: "Mine" }));
    expect(await within(dialog).findByText("Mine")).toBeInTheDocument();

    await user.click(within(dialog).getAllByRole("button", { name: /Delete the snapshot of/ })[2]);
    await user.click(screen.getByRole("button", { name: "Delete snapshot" }));
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE" && c.path.endsWith("/snapshots/5"))).toBe(true));

    const schedule = within(dialog).getByRole("form", { name: "Schedule" });
    await user.clear(within(schedule).getByLabelText("Hourly"));
    await user.type(within(schedule).getByLabelText("Hourly"), "-2");
    await user.click(within(schedule).getByRole("button", { name: "Save schedule" }));
    expect(await within(schedule).findByRole("alert")).toHaveTextContent("whole numbers");
    await user.clear(within(schedule).getByLabelText("Hourly"));
    await user.type(within(schedule).getByLabelText("Hourly"), "0");
    await user.clear(within(schedule).getByLabelText(/Lock each snapshot/));
    await user.type(within(schedule).getByLabelText(/Lock each snapshot/), "7");
    await user.click(within(schedule).getByRole("button", { name: "Save schedule" }));
    await waitFor(() =>
      expect(calls.find((c) => c.method === "PATCH")?.body).toEqual({ snapshots: { hourly: 0, daily: 14, weekly: 8, monthly: 0, lock_days: 7 } }),
    );
  });

  it("browses a snapshot read-only and restores from it", async () => {
    const calls = fakeServer({
      "GET /api/files/media": [
        { name: "docs", size: 0, dir: true, mode: "drwxr-xr-x", modified: "2026-11-20T10:00:00Z" },
        { name: "a.txt", size: 5, dir: false, mode: "-rw-r--r--", modified: "2026-11-20T10:00:00Z" },
      ],
      "GET /api/volumes/media/snapshots": { snapshots: snaps },
      "POST /api/files/media/restore": (b: unknown) => ({ path: (b as { replace: boolean }).replace ? "/" : "/a (restored 2026-11-26 09.00).txt" }),
    });
    render(<Files volume="media" path="/" snapshot={5} />);
    expect(await screen.findByRole("link", { name: "a.txt" })).toHaveAttribute("href", "/api/files/media/content?path=%2Fa.txt&snapshot=5");
    expect(calls[0].path).toBe("/api/files/media?path=%2F&snapshot=5");
    expect(screen.getByRole("link", { name: "docs" })).toHaveAttribute("href", "#/files/media?path=%2Fdocs&snapshot=5");
    expect(await screen.findByText(/Snapshot of/)).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Back to current files" })).toHaveAttribute("href", "#/files/media?path=%2F");
    expect(screen.queryByRole("button", { name: "Upload files" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "New folder" })).not.toBeInTheDocument();
    expect(screen.getByRole("combobox", { name: "Version" })).toHaveValue("5");

    // One file, as a copy.
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Actions for a.txt" }));
    expect(within(screen.getByRole("menu")).queryByRole("menuitem", { name: "Delete" })).not.toBeInTheDocument();
    await user.click(screen.getByRole("menuitem", { name: "Restore" }));
    let dialog = screen.getByRole("dialog", { name: "Restore a.txt" });
    expect(within(dialog).getByRole("radio", { name: /Restore a copy beside it/ })).toBeChecked();
    await user.click(within(dialog).getByRole("button", { name: "Restore" }));
    await waitFor(() => expect(calls.find((c) => c.method === "POST")?.body).toEqual({ snapshot: 5, path: "/a.txt", replace: false }));
    await waitFor(() => expect(window.location.hash).toBe("#/files/media?path=%2F"));

    // The whole volume, in place.
    await user.click(screen.getByRole("button", { name: "Restore volume" }));
    dialog = screen.getByRole("dialog", { name: "Restore the whole of media" });
    await user.click(within(dialog).getByRole("radio", { name: /Put the whole volume back/ }));
    await user.click(within(dialog).getByRole("button", { name: "Restore" }));
    await waitFor(() => expect(calls.filter((c) => c.method === "POST")[1]?.body).toEqual({ snapshot: 5, path: "/", replace: true }));
  });

  it("offers earlier versions of the live files", async () => {
    fakeServer({ "GET /api/files/media": [], "GET /api/volumes/media/snapshots": { snapshots: snaps } });
    render(<Files volume="media" path="/docs" />);
    const picker = await screen.findByRole("combobox", { name: "Version" });
    expect(picker).toHaveValue("");
    const user = userEvent.setup();
    await user.selectOptions(picker, "7");
    expect(window.location.hash).toBe("#/files/media?path=%2Fdocs&snapshot=7");
  });
});
