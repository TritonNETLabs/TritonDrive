import { describe, expect, it, vi } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { SessionInfo, SignInProtection as Protection, User } from "../api";
import { fakeServer } from "../test/fakeServer";
import { Sessions, SignInProtection } from "./SignIns";
import { Shares } from "./Shares";

const bob: User = { name: "bob", admin: false, created: "", sso: false, share_password: true };
const firefox = "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:140.0) Gecko/20100101 Firefox/140.0";
const safari = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_5 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.5 Mobile/15E148 Safari/604.1";
const ago = (minutes: number) => new Date(Date.now() - minutes * 60000).toISOString();
const later = (minutes: number) => new Date(Date.now() + minutes * 60000 - 1000).toISOString();

describe("Where you're signed in (ADR-0057)", () => {
  it("lists the browsers, marks this one, and signs others out", async () => {
    let sessions: SessionInfo[] = [
      { id: "this", kind: "password", created: ago(30), used: ago(0), expires: later(9000), address: "192.0.2.7", agent: firefox, current: true },
      { id: "phone", kind: "password", created: ago(3000), used: ago(120), expires: later(9000), address: "2001:db8::7", agent: safari, current: false },
      { id: "old", kind: "link", created: ago(6000), expires: later(9000), address: "", agent: "", current: false },
    ];
    const calls = fakeServer({
      "GET /api/me/sessions": () => sessions,
      "DELETE /api/me/sessions/phone": () => {
        sessions = sessions.filter((s) => s.id !== "phone");
      },
      "POST /api/me/sessions/sign-out-others": () => {
        sessions = sessions.filter((s) => s.current);
        return { signed_out: 1 };
      },
      "POST /api/logout": undefined,
    });
    const onSignOut = vi.fn();
    render(<Sessions user={bob} signIn={{ password: true }} onSignOut={onSignOut} />);
    const table = await screen.findByRole("table", { name: "Where you're signed in" });
    const rows = within(table).getAllByRole("row");
    expect(rows).toHaveLength(3);
    expect(within(rows[0]).getByText("Firefox on Windows")).toBeInTheDocument();
    expect(within(rows[0]).getByText("This browser")).toBeInTheDocument();
    expect(within(rows[0]).getByText("192.0.2.7 · signed in 30 min ago")).toBeInTheDocument();
    expect(within(rows[0]).queryByRole("button")).not.toBeInTheDocument();
    expect(within(rows[1]).getByText("Safari on iPhone")).toBeInTheDocument();
    expect(within(rows[1]).getByText("Used 2 h ago")).toBeInTheDocument();
    expect(within(rows[2]).getByText("Unknown browser")).toBeInTheDocument();
    expect(within(rows[2]).getByText(/Address unknown · signed in .* · with a sign-in link/)).toBeInTheDocument();

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Sign out Safari on iPhone at 2001:db8::7" }));
    await waitFor(() => expect(screen.queryByText("Safari on iPhone")).not.toBeInTheDocument());
    await user.click(screen.getByRole("button", { name: "Sign out everywhere else" }));
    await waitFor(() => expect(screen.queryByText("Unknown browser")).not.toBeInTheDocument());
    expect(screen.queryByRole("button", { name: "Sign out everywhere else" })).not.toBeInTheDocument();
    expect(calls.filter((c) => c.method !== "GET").map((c) => `${c.method} ${c.path}`)).toEqual(["DELETE /api/me/sessions/phone", "POST /api/me/sessions/sign-out-others"]);

    await user.click(screen.getByRole("button", { name: "Sign out" }));
    await waitFor(() => expect(onSignOut).toHaveBeenCalled());
  });
});

describe("Sign-in protection (ADR-0057)", () => {
  const limits = { tries: 10, window_minutes: 15, block_minutes: 60, protect_minutes: 15, place_days: 30 };

  it("shows what is refused, and lifts it", async () => {
    let p: Protection = {
      blocked: [{ address: "198.51.100.1", until: later(52), tries: 12, name: "alice", protocol: "webdav" }],
      protected: [{ name: "alice", until: later(15), tries: 10 }],
      recent: [
        { time: ago(1), name: "alice", address: "198.51.100.1", protocol: "webdav", refused: true },
        { time: ago(2), name: "", address: "203.0.113.9", protocol: "web", refused: false },
      ],
      limits,
      proxies: { trusted: ["172.18.0.5/32"] },
    };
    const calls = fakeServer({
      "GET /api/sign-in-protection": () => p,
      "POST /api/sign-in-protection/unblock": (b: unknown) => {
        const w = b as { address?: string; name?: string };
        p = { ...p, blocked: p.blocked.filter((x) => x.address !== w.address), protected: p.protected.filter((x) => x.name !== w.name) };
      },
    });
    render(<SignInProtection />);
    expect(await screen.findByText(/After 10 wrong passwords from one address within 15 minutes, TritonDrive refuses that address for an hour/)).toBeInTheDocument();
    const blocked = screen.getByRole("table", { name: "Blocked addresses" });
    expect(within(blocked).getByText("198.51.100.1")).toBeInTheDocument();
    expect(within(blocked).getByText(/Blocked for 52 more minutes\. Last tried/)).toHaveTextContent("Blocked for 52 more minutes. Last tried alice over WebDAV.");
    const accounts = screen.getByRole("table", { name: "Accounts refusing new places" });
    expect(within(accounts).getByText("Refuses sign-ins from new places for 15 more minutes.")).toBeInTheDocument();
    const recent = within(screen.getByRole("table", { name: "Latest wrong passwords" })).getAllByRole("row");
    expect(within(recent[0]).getByText("Refused")).toBeInTheDocument();
    expect(within(recent[1]).getByText("A recovery key")).toBeInTheDocument();
    expect(within(recent[1]).getByText("Web app")).toBeInTheDocument();
    expect(screen.getByText("Trusted proxies: 172.18.0.5/32.")).toBeInTheDocument();
    expect(screen.queryByText("A proxy TritonDrive doesn't trust")).not.toBeInTheDocument();

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Unblock 198.51.100.1" }));
    await waitFor(() => expect(screen.queryByRole("table", { name: "Blocked addresses" })).not.toBeInTheDocument());
    await user.click(screen.getByRole("button", { name: "Lift for alice" }));
    expect(await screen.findByText("No address is blocked, and every account takes sign-ins from anywhere.")).toBeInTheDocument();
    expect(calls.filter((c) => c.method === "POST").map((c) => c.body)).toEqual([{ address: "198.51.100.1" }, { name: "alice" }]);
  });

  it("warns of a proxy it doesn't trust, and says when nothing went wrong", async () => {
    fakeServer({
      "GET /api/sign-in-protection": { blocked: [], protected: [], recent: [], limits, proxies: { trusted: [], untrusted: "172.18.0.5", untrusted_seen: ago(1) } },
    });
    render(<SignInProtection />);
    expect(await screen.findByText("A proxy TritonDrive doesn't trust")).toBeInTheDocument();
    expect(screen.getByText(/Requests come through 172\.18\.0\.5, so TritonDrive sees its address instead of people's/)).toBeInTheDocument();
    expect(screen.getByText("None since TritonDrive started.")).toBeInTheDocument();
    expect(screen.queryByText(/Trusted proxies/)).not.toBeInTheDocument();
  });
});

describe("Signing a user out everywhere (ADR-0057)", () => {
  it("is in the user's menu, not a service account's", async () => {
    const calls = fakeServer({
      "GET /api/groups": [],
      "GET /api/locks": [],
      "GET /api/shares": [],
      "GET /api/users": [bob, { name: "k8s", admin: false, created: "", sso: false, share_password: false, service: true }],
      "GET /api/volumes": [],
      "POST /api/users/bob/sign-out": { signed_out: 2 },
    });
    render(<Shares sftpPort={0} />);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "Actions for k8s" }));
    expect(screen.queryByRole("menuitem", { name: "Sign out everywhere" })).not.toBeInTheDocument();
    await user.keyboard("{Escape}");
    await user.click(screen.getByRole("button", { name: "Actions for bob" }));
    await user.click(within(screen.getByRole("menu")).getByRole("menuitem", { name: "Sign out everywhere" }));
    await waitFor(() => expect(calls.some((c) => c.method === "POST" && c.path === "/api/users/bob/sign-out")).toBe(true));
  });
});
