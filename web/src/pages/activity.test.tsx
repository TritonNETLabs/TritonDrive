import { describe, expect, it } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { AuditEntry, User } from "../api";
import { fakeServer } from "../test/fakeServer";
import { Activity, MyActivity, changeText, dayStart, where } from "./Activity";

const firefox = "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:140.0) Gecko/20100101 Firefox/140.0";
const ago = (minutes: number) => new Date(Date.now() - minutes * 60000).toISOString();
const bob: User = { name: "bob", admin: false, created: "", sso: false, share_password: true };

function entry(id: number, text: string, more: Partial<AuditEntry> = {}): AuditEntry {
  return { id, time: ago(id), by: "admin", address: "192.0.2.7", protocol: "web", agent: firefox, area: "shares", action: "share.add", text, about: "", changes: [], ...more };
}

describe("The activity log (ADR-0059)", () => {
  it("lists changes, filters them, pages back and downloads them", async () => {
    const calls = fakeServer({
      "GET /api/audit": (_: unknown, call: { path: string }) => {
        const q = new URL(call.path, "http://x").searchParams;
        if (q.get("before") === "2") return { entries: [entry(3, "Added volume family.", { area: "volumes" })], more: false };
        if (q.get("area") === "users") return { entries: [entry(9, "Added user bob.", { area: "users", about: "bob" })], more: false };
        return {
          entries: [
            entry(1, "Added share photos on volume family.", { changes: [{ what: "Users", to: "bob (read and write)" }, { what: "Quota", from: "1.00 GB", to: "2.00 GB" }] }),
            entry(2, "Blocked 203.0.113.9 after many wrong passwords, until 10:42 UTC.", { by: "", address: "", protocol: "", agent: "", area: "sign-ins" }),
          ],
          more: true,
        };
      },
    });
    render(<Activity />);
    const table = await screen.findByRole("table", { name: "Activity log" });
    const rows = within(table).getAllByRole("row");
    expect(rows[1]).toHaveTextContent("Added share photos on volume family.");
    expect(rows[1]).toHaveTextContent("admin");
    expect(rows[1]).toHaveTextContent("Web app · 192.0.2.7 · Firefox on Windows");
    expect(rows[1]).toHaveTextContent("Users: bob (read and write)");
    expect(rows[1]).toHaveTextContent("Quota: 1.00 GB → 2.00 GB");
    expect(rows[2]).toHaveTextContent("TritonDrive");
    expect(rows[2]).toHaveTextContent("Sign-ins");

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Show older" }));
    expect(await within(table).findByText("Added volume family.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Show older" })).not.toBeInTheDocument();

    await user.selectOptions(screen.getByLabelText("Area"), "users");
    await user.type(screen.getByLabelText("Person"), "Admin");
    expect(await screen.findByText("Added user bob.")).toBeInTheDocument();
    await waitFor(() => expect(calls.at(-1)?.path).toBe("/api/audit?by=Admin&area=users"));
    expect(screen.getByRole("link", { name: "Download CSV" })).toHaveAttribute("href", "/api/audit.csv?by=Admin&area=users");
  });

  it("says when nothing matches", async () => {
    fakeServer({ "GET /api/audit": { entries: [], more: false } });
    render(<Activity />);
    expect(await screen.findByText("Nothing yet")).toBeInTheDocument();
    await userEvent.setup().type(screen.getByLabelText("Search"), "nope");
    expect(await screen.findByText("Nothing matches")).toBeInTheDocument();
  });

  it("shows people their own account's activity", async () => {
    fakeServer({
      "GET /api/me/activity": [
        entry(1, "Changed their password.", { by: "bob", area: "users", changes: [{ what: "Password" }] }),
        entry(2, "Signed in with a password.", { by: "bob", area: "sign-ins" }),
        entry(3, "Turned off bob's second sign-in step.", { about: "bob", area: "users" }),
        entry(4, "Made a sign-in link for bob on the command line.", { by: "", about: "bob", protocol: "cli", address: "", agent: "", area: "sign-ins" }),
      ],
    });
    render(<MyActivity user={bob} />);
    const table = await screen.findByRole("table", { name: "Recent activity on your account" });
    const rows = within(table).getAllByRole("row");
    expect(rows).toHaveLength(4);
    expect(rows[0]).toHaveTextContent("Changed their password.");
    expect(rows[0]).toHaveTextContent("Password: changed");
    expect(rows[0]).not.toHaveTextContent("By ");
    expect(rows[2]).toHaveTextContent("Turned off bob's second sign-in step. By admin.");
    expect(rows[3]).toHaveTextContent("Made a sign-in link for bob on the command line. By someone on the node.");
    expect(rows[3]).toHaveTextContent("Command line");
    expect(screen.getByText(/Something here you didn't do/)).toBeInTheDocument();
  });

  it("says when there's nothing, and shows the rest on asking", async () => {
    fakeServer({ "GET /api/me/activity": [] });
    const { unmount } = render(<MyActivity user={bob} />);
    expect(await screen.findByText("Nothing in the last 30 days.")).toBeInTheDocument();
    unmount();
    fakeServer({ "GET /api/me/activity": Array.from({ length: 12 }, (_, i) => entry(i + 1, `Signed in ${i + 1}.`, { by: "bob" })) });
    render(<MyActivity user={bob} />);
    const table = await screen.findByRole("table", { name: "Recent activity on your account" });
    expect(within(table).getAllByRole("row")).toHaveLength(10);
    await userEvent.setup().click(screen.getByRole("button", { name: "Show all 12" }));
    expect(within(table).getAllByRole("row")).toHaveLength(12);
  });

  it("says changes, days and where from", () => {
    expect(changeText({ what: "Password" })).toBe("changed");
    expect(changeText({ what: "Volume", to: "family" })).toBe("family");
    expect(changeText({ what: "Quota", from: "1.00 GB", to: "2.00 GB" })).toBe("1.00 GB → 2.00 GB");
    expect(changeText({ what: "Users", from: "bob" })).toBe("bob → none");
    expect(new Date(dayStart("2026-12-09")!).getTime()).toBe(new Date(2026, 11, 9).getTime());
    expect(new Date(dayStart("2026-12-31", true)!).getTime()).toBe(new Date(2027, 0, 1).getTime());
    expect(dayStart("")).toBeUndefined();
    expect(where(entry(1, "x", { protocol: "cli", address: "", agent: "" }))).toBe("Command line");
    expect(where(entry(1, "x", { protocol: "webdav", agent: "rclone/v1.70" }))).toBe("WebDAV · 192.0.2.7");
  });
});
