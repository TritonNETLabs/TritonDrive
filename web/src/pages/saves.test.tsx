import { describe, expect, it } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { Profile, Volume } from "../api";
import { fakeServer } from "../test/fakeServer";
import { FastSavesLine } from "./Pool";
import { SavesLine, Volumes, waitText } from "./Volumes";

// Saves that wait for the accounts, and faster saves (ADR-0067).

const single: Profile = {
  name: "single", label: "Single", description: "single profile", needs: 1, survives: 0, overhead: 1, available: true, free_data: -1, blocks: 0, bytes: 0,
};
const policy = { hourly: 24, daily: 14, weekly: 8, monthly: 0, lock_days: 0 };
const vol: Volume = { name: "media", profile: "single", quota: 0, used: 0, free: -1, created: "", snapshots: policy };

describe("waitText", () => {
  it("says a wait in seconds", () => {
    expect(waitText(0.04)).toBe("under 0.1 s");
    expect(waitText(0.84)).toBe("0.8 s");
    expect(waitText(12.6)).toBe("13 s");
  });
});

describe("SavesLine", () => {
  it("says saves finish in the accounts", () => {
    render(<SavesLine volume={vol} />);
    expect(screen.getByText(/Saves/)).toHaveTextContent("Saves finish once they're in your accounts");
  });

  it("says how long saves wait, and how many failed", () => {
    render(<SavesLine volume={{ ...vol, saves: { count: 340, failed: 2, average_seconds: 0.84, longest_seconds: 6.2 } }} />);
    const line = screen.getByText(/Saves wait/);
    expect(line).toHaveTextContent("Saves wait about 0.8 s for your accounts · 2 took too long and failed");
    expect(line).toHaveAttribute("title", expect.stringContaining("Of the last 100 saves. The longest waited 6.2 s."));
  });

  it("warns of faster saves", () => {
    render(<SavesLine volume={{ ...vol, fast_saves: true }} />);
    expect(screen.getByText(/Faster saves/)).toHaveTextContent("Faster saves: the last few seconds of saves are only on this machine");
  });
});

describe("FastSavesLine", () => {
  it("names the volumes with faster saves", () => {
    render(<FastSavesLine volumes={["db"]} />);
    expect(screen.getByText(/Faster saves/)).toHaveTextContent("Faster saves on volume db: its last few seconds of saves are only on this machine");
  });
  it("names several", () => {
    render(<FastSavesLine volumes={["db", "vms"]} />);
    expect(screen.getByText(/Faster saves/)).toHaveTextContent("Faster saves on volumes db, vms: their last few seconds");
  });
});

describe("How it saves", () => {
  it("turns faster saves on, with a warning", async () => {
    const calls = fakeServer({
      "GET /api/volumes": [{ ...vol, saves: { count: 10, failed: 0, average_seconds: 1.2, longest_seconds: 2 } }],
      "GET /api/profiles": [single],
      "GET /api/pool": { exists: true },
      "GET /api/tang": [],
      "PATCH /api/volumes/media": undefined,
    });
    render(<Volumes />);
    const user = userEvent.setup();
    const card = await screen.findByRole("article", { name: "media" });
    expect(within(card).getByText(/Saves wait/)).toHaveTextContent("Saves wait about 1.2 s for your accounts");
    expect(within(card).queryByText("Faster saves")).not.toBeInTheDocument();
    await user.click(within(card).getByRole("button", { name: "Actions for media" }));
    await user.click(screen.getByRole("menuitem", { name: "How it saves" }));
    const dialog = screen.getByRole("dialog", { name: "How media saves" });
    expect(within(dialog).getByRole("radio", { name: /Wait for your accounts/ })).toBeChecked();
    expect(within(dialog).getByText(/wait about 1.2 s/)).toBeInTheDocument();
    expect(within(dialog).getByRole("button", { name: "Change" })).toBeDisabled();
    await user.click(within(dialog).getByRole("radio", { name: /Faster saves/ }));
    expect(within(dialog).getByText(/the last few seconds of saves are lost with it/)).toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: "Change" }));
    await waitFor(() => expect(calls.find((c) => c.method === "PATCH")?.body).toEqual({ fast_saves: true }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
  });

  it("shows a volume with faster saves", async () => {
    fakeServer({
      "GET /api/volumes": [{ ...vol, fast_saves: true }],
      "GET /api/profiles": [single],
      "GET /api/pool": { exists: true },
      "GET /api/tang": [],
    });
    render(<Volumes />);
    const card = await screen.findByRole("article", { name: "media" });
    expect(within(card).getByText("Faster saves", { selector: ".badge" })).toBeInTheDocument();
  });
});
