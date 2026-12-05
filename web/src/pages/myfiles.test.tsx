import { describe, expect, it, vi } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { type User } from "../api";
import { ToastProvider } from "../components";
import { apiError, fakeServer } from "../test/fakeServer";
import { Files } from "./Files";
import { MyShares } from "./MyShares";
import { Settings } from "./Settings";

// Users who are not administrators, in the web app (ADR-0051).

const bob: User = { name: "bob", admin: false, created: "", sso: false, share_password: true };
const listing = [
  { name: "trips", size: 0, dir: true, mode: "drwxr-xr-x", modified: "2026-11-20T10:00:00Z" },
  { name: "beach.jpg", size: 2048, dir: false, mode: "-rw-r--r--", modified: "2026-11-26T10:00:00Z", owner: "admin" },
];
const share = (writable: boolean) => [{ name: "photos", volume: "", path: "", access: [{ user: "bob", writable }], created: "", webdav: "/dav/photos/" }];

async function pick(user: ReturnType<typeof userEvent.setup>, menu: string, item: string) {
  await user.click(screen.getByRole("button", { name: menu }));
  await user.click(within(screen.getByRole("menu")).getByRole("menuitem", { name: item }));
}

describe("My shares", () => {
  it("links each share to its files", async () => {
    fakeServer({ "GET /api/me/shares": share(true) });
    render(<MyShares user={bob} sftpPort={2222} />);
    const card = await screen.findByRole("article", { name: "photos" });
    expect(within(card).getByRole("link", { name: "Browse" })).toHaveAttribute("href", "#/my/photos?path=%2F");
  });
});

describe("A share's files", () => {
  it("lists, uploads, makes folders, renames and deletes in a share bob may change", async () => {
    const calls = fakeServer({
      "GET /api/me/shares": share(true),
      "GET /api/me/files/photos": listing,
      "POST /api/me/files/photos/mkdir": undefined,
      "POST /api/me/files/photos/move": undefined,
      "DELETE /api/me/files/photos": undefined,
    });
    const sent: string[] = [];
    class FakeXHR {
      upload = { onprogress: null };
      status = 201;
      responseText = JSON.stringify({ name: "new.jpg", size: 3, dir: false, mode: "", modified: "" });
      onload: (() => void) | null = null;
      onerror: (() => void) | null = null;
      url = "";
      open(_m: string, url: string) {
        this.url = url;
      }
      setRequestHeader() {}
      send() {
        sent.push(this.url);
        setTimeout(() => this.onload?.(), 0);
      }
    }
    vi.stubGlobal("XMLHttpRequest", FakeXHR);
    render(<Files share="photos" path="/summer" />);
    expect(await screen.findByRole("link", { name: "beach.jpg" })).toHaveAttribute("href", "/api/me/files/photos/content?path=%2Fsummer%2Fbeach.jpg");
    expect(screen.getByRole("link", { name: "trips" })).toHaveAttribute("href", "#/my/photos?path=%2Fsummer%2Ftrips");
    const crumbs = screen.getByRole("navigation", { name: "Breadcrumb" });
    expect(within(crumbs).getByRole("link", { name: "My shares" })).toHaveAttribute("href", "#/");
    expect(within(crumbs).getByRole("link", { name: "photos" })).toHaveAttribute("href", "#/my/photos?path=%2F");
    // Owners, versions and permissions are for administrators.
    expect(screen.queryByRole("columnheader", { name: "Owner" })).not.toBeInTheDocument();
    expect(screen.queryByText("admin")).not.toBeInTheDocument();
    expect(screen.queryByRole("combobox", { name: "Version" })).not.toBeInTheDocument();
    expect(calls.some((c) => c.path.includes("snapshots"))).toBe(false);

    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "Upload files" }));
    await user.upload(screen.getByTestId("upload"), new File(["abc"], "new.jpg"));
    await waitFor(() => expect(sent).toEqual(["/api/me/files/photos/content?path=%2Fsummer%2Fnew.jpg&exists=fail"]));
    vi.unstubAllGlobals();

    await user.click(screen.getByRole("button", { name: "New folder" }));
    await user.type(screen.getByLabelText(/Folder name/), "autumn");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls.find((c) => c.path.endsWith("/mkdir"))).toMatchObject({ path: "/api/me/files/photos/mkdir", body: { path: "/summer/autumn" } }));

    await user.click(screen.getByRole("button", { name: "Actions for beach.jpg" }));
    expect(within(screen.getByRole("menu")).queryByRole("menuitem", { name: "Permissions" })).not.toBeInTheDocument();
    await user.click(within(screen.getByRole("menu")).getByRole("menuitem", { name: "Rename" }));
    await user.clear(screen.getByLabelText(/New name/));
    await user.type(screen.getByLabelText(/New name/), "sea.jpg");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls.find((c) => c.path.endsWith("/move"))?.body).toEqual({ from: "/summer/beach.jpg", to: "/summer/sea.jpg" }));

    await pick(user, "Actions for trips", "Delete");
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Delete" }));
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE" && c.path === "/api/me/files/photos?path=%2Fsummer%2Ftrips")).toBe(true));
  });

  it("only reads a share bob may only read", async () => {
    fakeServer({ "GET /api/me/shares": share(false), "GET /api/me/files/photos": listing });
    const { container } = render(<Files share="photos" path="/" />);
    expect(await screen.findByText("Read only")).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 1, name: "photos" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Upload files" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "New folder" })).not.toBeInTheDocument();
    // A folder and a file only download.
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Actions for trips" }));
    expect(within(screen.getByRole("menu")).getAllByRole("menuitem").map((m) => m.textContent)).toEqual(["Download as zip"]);
    await user.keyboard("{Escape}");
    await user.click(screen.getByRole("button", { name: "Actions for beach.jpg" }));
    expect(within(screen.getByRole("menu")).getAllByRole("menuitem").map((m) => m.textContent)).toEqual(["Download"]);
    const zone = container.querySelector(".dropzone")!;
    zone.dispatchEvent(new Event("dragover", { bubbles: true }));
    expect(zone).not.toHaveClass("over");
  });

  it("offers to open a share whose private volume is locked, by the share's name, with bob's password", async () => {
    let locked = true;
    const calls = fakeServer({
      "GET /api/me/shares": share(true),
      "GET /api/me/files/photos": () => (locked ? apiError(403, "volume is locked", "volume_locked") : listing),
      "POST /api/me/files/photos/open": () => {
        locked = false;
        return undefined;
      },
    });
    render(<Files share="photos" path="/" />);
    expect(await screen.findByText("This share is locked")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "Open" }));
    const open = screen.getByRole("dialog", { name: "Open photos" });
    expect(within(open).queryByText(/recovery keys/)).not.toBeInTheDocument();
    await user.type(within(open).getByLabelText(/Your password/), "bob's password");
    await user.click(within(open).getByRole("button", { name: "Open share" }));
    expect(await screen.findByRole("link", { name: "beach.jpg" })).toBeInTheDocument();
    expect(calls.find((c) => c.path === "/api/me/files/photos/open")?.body).toEqual({ password: "bob's password" });
    expect(calls.some((c) => c.path.startsWith("/api/volumes"))).toBe(false);
  });

  it("shows nothing of the last share when the next one is locked", async () => {
    fakeServer({
      "GET /api/me/shares": [...share(true), { ...share(true)[0], name: "vault" }],
      "GET /api/me/files/photos": listing,
      "GET /api/me/files/vault": () => apiError(403, "volume is locked", "volume_locked"),
    });
    const { rerender } = render(<Files share="photos" path="/" />);
    expect(await screen.findByRole("link", { name: "beach.jpg" })).toBeInTheDocument();
    rerender(<Files share="vault" path="/" />);
    expect(await screen.findByText("This share is locked")).toBeInTheDocument();
    expect(screen.queryByRole("link", { name: "beach.jpg" })).not.toBeInTheDocument();
    expect(screen.queryByRole("table")).not.toBeInTheDocument();
  });
});

describe("Changing your password", () => {
  it("checks the new password twice, then changes it with the current one", async () => {
    let tries = 0;
    const calls = fakeServer({
      "GET /api/me/s3-keys": [],
      "GET /api/me/sessions": [],
      "GET /api/me/activity": [],
      "GET /api/me/second-step": { on: false, recovery_left: 0, required: false },
      "GET /api/me/app-passwords": [],
      "POST /api/me/password": () => (++tries === 1 ? apiError(403, "Your current password is wrong.", "denied") : bob),
    });
    render(
      <ToastProvider>
        <Settings user={bob} onSignOut={() => {}} />
      </ToastProvider>,
    );
    expect(screen.getByText("Appearance, your password and second step, app passwords, and where you're signed in.")).toBeInTheDocument();
    const user = userEvent.setup();
    const form = screen.getByRole("button", { name: "Change password" }).closest("form")!;
    await user.type(within(form).getByLabelText(/^Current password/), "old password");
    await user.type(within(form).getByLabelText(/^New password \*/), "new password!");
    await user.type(within(form).getByLabelText(/^New password again/), "new password?");
    await user.click(within(form).getByRole("button", { name: "Change password" }));
    expect(await within(form).findByRole("alert")).toHaveTextContent("don't match");
    expect(calls.some((c) => c.path === "/api/me/password")).toBe(false);

    await user.clear(within(form).getByLabelText(/^New password again/));
    await user.type(within(form).getByLabelText(/^New password again/), "new password!");
    await user.click(within(form).getByRole("button", { name: "Change password" }));
    expect(await within(form).findByRole("alert")).toHaveTextContent("Your current password is wrong.");
    await user.click(within(form).getByRole("button", { name: "Change password" }));
    expect(await screen.findByText("Password changed. Other browsers are signed out.")).toBeInTheDocument();
    expect(calls.filter((c) => c.path === "/api/me/password").map((c) => c.body)).toEqual([
      { current: "old password", password: "new password!" },
      { current: "old password", password: "new password!" },
    ]);
    expect(within(form).getByLabelText(/^Current password/)).toHaveValue("");
  });

  it("isn't offered where people sign in through an identity provider", () => {
    fakeServer({ "GET /api/me/sessions": [], "GET /api/me/activity": [] });
    render(<Settings user={{ ...bob, sso: true }} signIn={{ password: false, sso: "authentik" }} onSignOut={() => {}} />);
    expect(screen.queryByRole("button", { name: "Change password" })).not.toBeInTheDocument();
  });
});
