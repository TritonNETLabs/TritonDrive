import { describe, expect, it } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { App } from "./App";
import { apiError, fakeServer } from "./test/fakeServer";

const admin = { name: "admin", admin: true, created: "", sso: false, share_password: true };
const passwords = { password: true };
const signedIn = { setup_needed: false, user: admin, pool: false, version: "test", sftp_port: 2222, sign_in: passwords };
const emptyNAS = {
  "GET /api/accounts": [],
  "GET /api/pool": { exists: false },
  "GET /api/volumes": [],
  "GET /api/shares": [],
};

describe("App", () => {
  it("asks for the first administrator on a new node", async () => {
    let state: object = { setup_needed: true, user: null, pool: false, version: "test", sftp_port: 0, sign_in: passwords };
    const calls = fakeServer({
      "GET /api/state": () => state,
      "POST /api/setup": () => {
        state = signedIn;
        return admin;
      },
      "PUT /api/security": { level: "automatic", also: [], env: false },
      ...emptyNAS,
    });
    render(<App />);
    expect(await screen.findByRole("heading", { name: "Welcome" })).toBeInTheDocument();
    const user = userEvent.setup();
    await user.type(screen.getByLabelText(/^Password \*$/), "correct horse");
    await user.type(screen.getByLabelText(/Password again/), "different");
    await user.click(screen.getByRole("button", { name: /Create administrator/ }));
    expect(await screen.findByRole("alert")).toHaveTextContent("don't match");

    await user.clear(screen.getByLabelText(/Password again/));
    await user.type(screen.getByLabelText(/Password again/), "correct horse");
    await user.click(screen.getByRole("button", { name: /Create administrator/ }));
    expect(await screen.findByRole("heading", { name: "How should TritonDrive unlock after a restart?" })).toBeInTheDocument();
    await user.click(screen.getByRole("radio", { name: /^Automatic/ }));
    await user.click(screen.getByRole("button", { name: "Continue" }));
    expect(await screen.findByText("Getting started")).toBeInTheDocument();
    expect(calls.find((c) => c.path === "/api/setup")?.body).toEqual({ username: "admin", password: "correct horse" });
    expect(calls.find((c) => c.path === "/api/security")?.body).toEqual({ level: "automatic", also: [], password: "correct horse" });
  });

  it("shows the locked page, not setup or sign-in, while TritonDrive is locked", async () => {
    let state: object = { ...signedIn, user: null, locked: true, level: "admin" };
    fakeServer({
      "GET /api/state": () => state,
      "POST /api/unlock": () => {
        state = signedIn;
        return { locked: false };
      },
      ...emptyNAS,
    });
    render(<App />);
    expect(await screen.findByRole("heading", { name: "TritonDrive is locked" })).toBeInTheDocument();
    const user = userEvent.setup();
    await user.type(screen.getByLabelText(/User name/), "admin");
    await user.type(screen.getByLabelText(/^Password/), "pw");
    await user.click(screen.getByRole("button", { name: "Unlock" }));
    expect(await screen.findByText("Getting started")).toBeInTheDocument();
  });

  it("signs in and shows server errors", async () => {
    let state: object = { ...signedIn, user: null };
    fakeServer({
      "GET /api/state": () => state,
      "POST /api/login": (body: unknown) => {
        if ((body as { password: string }).password !== "right password") return apiError(401, "wrong user name or password", "denied");
        state = signedIn;
        return admin;
      },
      ...emptyNAS,
    });
    render(<App />);
    const user = userEvent.setup();
    await user.type(await screen.findByLabelText(/User name/), "admin");
    await user.type(screen.getByLabelText(/Password/), "nope");
    await user.click(screen.getByRole("button", { name: "Sign in" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("wrong user name or password");
    await user.clear(screen.getByLabelText(/Password/));
    await user.type(screen.getByLabelText(/Password/), "right password");
    await user.click(screen.getByRole("button", { name: "Sign in" }));
    const sidebar = await screen.findByRole("complementary", { name: "Main" });
    expect(within(sidebar).getByText("Administrator")).toBeInTheDocument();
    expect(within(sidebar).getByText("No storage pool yet")).toBeInTheDocument();
  });

  it("explains when the server is unreachable", async () => {
    fakeServer({ "GET /api/state": () => new Response("down", { status: 503, statusText: "Unavailable" }) });
    render(<App />);
    expect(await screen.findByRole("alert")).toHaveTextContent("Cannot reach the TritonDrive server");
  });

  it("routes between pages from the sidebar", async () => {
    fakeServer({
      "GET /api/state": signedIn,
      ...emptyNAS,
      "GET /api/providers": [],
      "GET /api/users": [admin],
      "GET /api/profiles": [],
      "GET /api/settings/google": { client_id: "", configured: false, redirect_url: "" }, "GET /api/settings/microsoft": { client_id: "", configured: false, redirect_url: "" },
      "GET /api/audit": { entries: [], more: false },
    });
    render(<App />);
    await screen.findByText("Getting started");
    for (const [link, heading] of [
      ["Cloud accounts", "Cloud accounts"],
      ["Storage pool", "Storage pool"],
      ["Volumes", "Volumes"],
      ["Shares & users", "Shares"],
      ["Activity log", "Activity log"],
      ["Settings", "Settings"],
    ]) {
      window.location.hash = screen.getByRole("link", { name: link }).getAttribute("href")!;
      await waitFor(() => expect(screen.getByRole("heading", { level: 1, name: heading })).toBeInTheDocument());
      expect(screen.getByRole("link", { name: link })).toHaveAttribute("aria-current", "page");
    }
    // The file browser highlights Volumes.
    window.location.hash = "#/files/media?path=%2F";
    fakeServer({ "GET /api/state": signedIn, ...emptyNAS, "GET /api/files/media": [] });
    const nav = screen.getByRole("complementary", { name: "Main" });
    await waitFor(() => expect(within(nav).getByRole("link", { name: "Volumes" })).toHaveAttribute("aria-current", "page"));
  });

  it("shows pool health, switches theme, opens the drawer and signs out", async () => {
    let state: object = signedIn;
    fakeServer({
      "GET /api/state": () => state,
      ...emptyNAS,
      "GET /api/pool": { exists: true, name: "home", health: "degraded", degraded_blocks: 4, last_snapshot: new Date().toISOString() },
      "POST /api/logout": () => {
        state = { ...signedIn, user: null };
        return undefined;
      },
    });
    render(<App />);
    const sidebar = await screen.findByRole("complementary", { name: "Main" });
    expect(await within(sidebar).findByText("Pool repairing")).toBeInTheDocument();
    expect(within(sidebar).getByText("Snapshot just now")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Theme: system. Switch to light" }));
    expect(document.documentElement).toHaveAttribute("data-theme", "light");
    expect(window.localStorage.getItem("tritondrive.theme")).toBe("light");
    await user.click(screen.getByRole("button", { name: "Theme: light. Switch to dark" }));
    expect(document.documentElement).toHaveAttribute("data-theme", "dark");
    await user.click(screen.getByRole("button", { name: "Theme: dark. Switch to system" }));
    expect(document.documentElement).not.toHaveAttribute("data-theme");
    expect(window.localStorage.getItem("tritondrive.theme")).toBeNull();

    await user.click(screen.getByRole("button", { name: "Open navigation" }));
    expect(document.querySelector(".shell")).toHaveClass("open");
    await user.click(document.querySelector(".scrim")!);
    expect(document.querySelector(".shell")).not.toHaveClass("open");

    await user.click(screen.getByRole("button", { name: "Sign out" }));
    expect(await screen.findByRole("heading", { name: "Sign in" })).toBeInTheDocument();
  });

  it("signs in through the identity provider, showing why the last try failed", async () => {
    window.location.hash = "#/?error=" + encodeURIComponent("Sign-in was not completed: access_denied");
    const sso = { password: false, sso: "authentik", admin_group: "tritondrive-admins" };
    fakeServer({ "GET /api/state": { ...signedIn, user: null, sign_in: sso } });
    render(<App />);
    const button = await screen.findByRole("link", { name: "Sign in with authentik" });
    expect(button).toHaveAttribute("href", "/api/auth/oidc/start");
    expect(screen.getByRole("alert")).toHaveTextContent("access_denied");
    expect(screen.getByText("tritondrive-admins")).toBeInTheDocument();
    expect(screen.queryByLabelText(/Password/)).not.toBeInTheDocument();
    window.location.hash = "";
  });

  it("shows share users only their shares and share password", async () => {
    window.location.hash = "";
    const bob = { name: "bob", admin: false, created: "", sso: true, share_password: false };
    const calls = fakeServer({
      "GET /api/state": { ...signedIn, user: bob, sign_in: { password: false, sso: "authentik" } },
      "GET /api/me/shares": [{ name: "photos", volume: "", path: "", access: [{ user: "bob", writable: false }], created: "", webdav: "/dav/photos/" }],
      "POST /api/me/share-password": { password: "abcde-fghjk-mnpqr-stuvw" },
    });
    render(<App />);
    expect(await screen.findByRole("heading", { level: 1, name: "My shares" })).toBeInTheDocument();
    const sidebar = screen.getByRole("complementary", { name: "Main" });
    expect(within(sidebar).getByText("Share user")).toBeInTheDocument();
    expect(within(sidebar).queryByRole("link", { name: "Cloud accounts" })).not.toBeInTheDocument();
    expect(within(sidebar).queryByRole("link", { name: "Activity log" })).not.toBeInTheDocument();
    expect(within(sidebar).getByRole("link", { name: "Settings" })).toBeInTheDocument();
    const card = await screen.findByRole("article", { name: "photos" });
    expect(within(card).getByText("Read only")).toBeInTheDocument();
    expect(within(card).getByText(`${window.location.origin}/dav/photos/`)).toBeInTheDocument();

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Make a share password" }));
    expect(await screen.findByText("abcde-fghjk-mnpqr-stuvw")).toBeInTheDocument();
    expect(screen.getByText(/won't be shown again/)).toBeInTheDocument();
    await user.click(within(card).getByRole("button", { name: "How to connect" }));
    expect(screen.getByRole("dialog", { name: "Connect to photos" })).toBeInTheDocument();
    expect(calls.some((c) => c.path.startsWith("/api/pool"))).toBe(false);
    expect(calls.some((c) => c.path.startsWith("/api/security"))).toBe(false);
  });

  it("lets a user who signs in with a password browse a share's files (ADR-0051)", async () => {
    window.location.hash = "#/my/photos?path=%2Ftrips";
    const carol = { name: "carol", admin: false, created: "", sso: false, share_password: true };
    const calls = fakeServer({
      "GET /api/state": { ...signedIn, user: carol },
      "GET /api/me/shares": [{ name: "photos", volume: "family", path: "", access: [{ user: "carol", writable: true }], created: "", webdav: "/dav/photos/" }],
      "GET /api/me/files/photos": [{ name: "beach.jpg", size: 3, dir: false, mode: "", modified: "2026-11-26T10:00:00Z" }],
    });
    render(<App />);
    expect(await screen.findByRole("heading", { level: 1, name: "trips" })).toBeInTheDocument();
    expect(await screen.findByRole("link", { name: "beach.jpg" })).toBeInTheDocument();
    const sidebar = screen.getByRole("complementary", { name: "Main" });
    expect(within(sidebar).getByRole("link", { name: "My shares" })).toHaveAttribute("aria-current", "page");
    expect(calls.find((c) => c.path.startsWith("/api/me/files/"))?.path).toBe("/api/me/files/photos?path=%2Ftrips");
    window.location.hash = "";
  });
});

describe("An imported pool's old security level (ADR-0049)", () => {
  it("warns administrators at the top of every page, until they keep this machine's level", async () => {
    window.location.hash = "#/";
    let sec: object = { level: "automatic", also: [], env: false, imported: { level: "admin", also: [] } };
    const calls = fakeServer({
      "GET /api/state": signedIn,
      ...emptyNAS,
      "GET /api/security": () => sec,
      "DELETE /api/security/imported": () => {
        sec = { level: "automatic", also: [], env: false };
      },
    });
    render(<App />);
    expect(await screen.findByText("Your old machine used Administrator.")).toBeInTheDocument();
    expect(screen.getByText("This machine unlocks by itself until you choose.")).toBeInTheDocument();
    window.location.hash = "#/volumes";
    await waitFor(() => expect(screen.getByRole("heading", { level: 1, name: "Volumes" })).toBeInTheDocument());
    expect(screen.getByText("Your old machine used Administrator.")).toBeInTheDocument();

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Keep Automatic" }));
    await waitFor(() => expect(screen.queryByText(/Your old machine used/)).not.toBeInTheDocument());
    expect(calls.filter((c) => c.method === "DELETE").map((c) => c.path)).toEqual(["/api/security/imported"]);
  });

  it("switches to the old machine's level, its options picked, after the password", async () => {
    window.location.hash = "#/";
    let sec: object = { level: "network", also: [], env: false, imported: { level: "admin", also: ["services"] } };
    const calls = fakeServer({
      "GET /api/state": signedIn,
      ...emptyNAS,
      "GET /api/security": () => sec,
      "PUT /api/security": (b: unknown) => {
        const { level, also } = b as { level: string; also: string[] };
        sec = { level, also, env: false };
        return sec;
      },
    });
    render(<App />);
    expect(await screen.findByText("This machine uses Your network.")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Switch to Administrator" }));
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getByRole("heading", { name: "Raise to Administrator?" })).toBeInTheDocument();
    expect(within(dialog).getByRole("radio", { name: /^Administrator/ })).toBeChecked();
    expect(within(dialog).getByLabelText(/Service accounts can unlock it/)).toBeChecked();
    await user.type(within(dialog).getByLabelText(/Your password/), "pw");
    await user.click(within(dialog).getByRole("button", { name: "Raise level" }));
    await waitFor(() => expect(screen.queryByText(/Your old machine used/)).not.toBeInTheDocument());
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    expect(calls.filter((c) => c.method === "PUT").map((c) => c.body)).toEqual([{ level: "admin", also: ["services"], password: "pw" }]);
  });

  it("goes once the level is chosen in Settings", async () => {
    window.location.hash = "#/settings";
    let sec: object = { level: "automatic", also: [], env: false, imported: { level: "recovery", also: [] } };
    fakeServer({
      "GET /api/state": signedIn,
      ...emptyNAS,
      "GET /api/settings/google": { client_id: "", configured: false, redirect_url: "" }, "GET /api/settings/microsoft": { client_id: "", configured: false, redirect_url: "" },
      "GET /api/tang": [],
      "GET /api/keys": { current: "m", older: [], legacy: false, slots: [], saved: true },
      "GET /api/security": () => sec,
      "PUT /api/security": (b: unknown) => {
        const { level, also } = b as { level: string; also: string[] };
        sec = { level, also, env: false };
        return sec;
      },
    });
    render(<App />);
    expect(await screen.findByText("Your old machine used Recovery key only.")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "Change" }));
    const dialog = screen.getByRole("dialog");
    await user.click(within(dialog).getByRole("radio", { name: /^Administrator/ }));
    await user.type(within(dialog).getByLabelText(/Your password/), "pw");
    await user.click(within(dialog).getByRole("button", { name: "Raise level" }));
    await waitFor(() => expect(screen.queryByText(/Your old machine used/)).not.toBeInTheDocument());
  });
});
