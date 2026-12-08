import { afterEach, describe, expect, it, vi } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { type PublicLink } from "../api";
import { ToastProvider } from "../components";
import { apiError, fakeServer } from "../test/fakeServer";
import { Files } from "./Files";
import { LinksSetting, PublicLinks } from "./Links";
import { MyShares } from "./MyShares";
import { PublicLinkPage, linkCode } from "./PublicLink";

// Public links (ADR-0061): turned on by an administrator, made from a
// file's or folder's menu, and opened by anyone with the address.

const listing = [
  { name: "films", size: 0, dir: true, mode: "drwxr-xr-x", modified: "2026-11-20T10:00:00Z" },
  { name: "a.txt", size: 2048, dir: false, mode: "-rw-r--r--", modified: "2026-11-26T10:00:00Z" },
];

const made: PublicLink = {
  id: 7,
  url: "/l/abc",
  by: "admin",
  volume: "media",
  path: "/docs/a.txt",
  name: "a.txt",
  dir: false,
  password: true,
  expires: "2027-01-08T10:00:00Z",
  created: "2026-12-09T10:00:00Z",
  downloads: 2,
  state: "open",
};

async function pick(user: ReturnType<typeof userEvent.setup>, menu: string, item: string) {
  await user.click(screen.getByRole("button", { name: menu }));
  await user.click(within(screen.getByRole("menu")).getByRole("menuitem", { name: item }));
}

afterEach(() => {
  vi.restoreAllMocks();
  window.location.hash = "";
});

describe("Turning links on", () => {
  it("is one switch in Settings", async () => {
    const calls = fakeServer({ "GET /api/settings/links": { on: false }, "PUT /api/settings/links": (b: unknown) => b });
    render(<LinksSetting />);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("checkbox", { name: /Let people share files and folders with a link/ }));
    await waitFor(() => expect(calls.find((c) => c.method === "PUT")?.body).toEqual({ on: true }));
    expect(screen.getByRole("checkbox", { name: /Let people share/ })).toBeChecked();
  });
});

describe("Making a link", () => {
  it("makes one with a password, then shows its address", async () => {
    let links: PublicLink[] = [];
    const calls = fakeServer({
      "GET /api/files/media": listing,
      "GET /api/settings/links": { on: true },
      "GET /api/me/links": () => links,
      "POST /api/me/links": () => {
        links = [made];
        return made;
      },
    });
    render(
      <ToastProvider>
        <Files volume="media" path="/docs" />
      </ToastProvider>,
    );
    await screen.findByRole("link", { name: "a.txt" });
    const user = userEvent.setup();
    await pick(user, "Actions for a.txt", "Share link…");
    const dialog = screen.getByRole("dialog", { name: "Share a.txt" });
    expect(within(dialog).getByText(/Nothing can be changed through it/)).toBeInTheDocument();
    await user.click(within(dialog).getByRole("checkbox", { name: /Ask for a password/ }));
    await user.type(within(dialog).getByLabelText(/^Password/), "a test pass");
    await user.click(within(dialog).getByRole("button", { name: "Make a link" }));
    await waitFor(() => expect(calls.find((c) => c.method === "POST")?.body).toMatchObject({ volume: "media", path: "/docs/a.txt", password: "a test pass" }));
    const body = calls.find((c) => c.method === "POST")?.body as { expires: string };
    const days = (new Date(body.expires).getTime() - Date.now()) / 86400000;
    expect(days).toBeGreaterThan(29.9);
    expect(days).toBeLessThan(30.1);
    expect(await within(dialog).findByText(window.location.origin + "/l/abc")).toBeInTheDocument();
    expect(within(dialog).getByText(/Password · Expires .* · 2 downloads/)).toBeInTheDocument();
  });

  it("changes a link's password and expiry, and removes it", async () => {
    const calls = fakeServer({
      "GET /api/files/media": listing,
      "GET /api/settings/links": { on: true },
      "GET /api/me/links": [made, { ...made, id: 8, path: "/docs/other.txt" }],
      "PATCH /api/me/links/7": (b: unknown) => ({ ...made, ...(b as object) }),
      "DELETE /api/me/links/7": undefined,
    });
    render(<Files volume="media" path="/docs" />);
    await screen.findByRole("link", { name: "a.txt" });
    const user = userEvent.setup();
    await pick(user, "Actions for a.txt", "Share link…");
    const dialog = screen.getByRole("dialog", { name: "Share a.txt" });
    // Only the links to this file.
    await within(dialog).findByText(window.location.origin + "/l/abc");
    expect(within(dialog).getAllByRole("button", { name: "Change" })).toHaveLength(1);
    await user.click(within(dialog).getByRole("button", { name: "Change" }));
    const change = screen.getByRole("dialog", { name: "Change the link to a.txt" });
    await user.selectOptions(within(change).getByLabelText("Works for"), "never");
    await user.selectOptions(within(change).getByLabelText("Password"), "none");
    await user.click(within(change).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls.find((c) => c.method === "PATCH")?.body).toEqual({ never: true, password: "" }));
    await user.click(within(dialog).getByRole("button", { name: "Remove this link" }));
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE" && c.path === "/api/me/links/7")).toBe(true));
  });

  it("isn't offered while links are off, nor in a share that doesn't allow them", async () => {
    fakeServer({ "GET /api/files/media": listing, "GET /api/settings/links": { on: false } });
    const first = render(<Files volume="media" path="/docs" />);
    await screen.findByRole("link", { name: "a.txt" });
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Actions for a.txt" }));
    expect(within(screen.getByRole("menu")).queryByRole("menuitem", { name: "Share link…" })).not.toBeInTheDocument();
    first.unmount();

    vi.restoreAllMocks();
    const share = (links: boolean) => [{ name: "photos", volume: "", path: "", access: [{ user: "bob", writable: true }], created: "", links }];
    fakeServer({ "GET /api/me/shares": share(false), "GET /api/me/files/photos": listing });
    const second = render(<Files share="photos" path="/" />);
    await screen.findByRole("link", { name: "a.txt" });
    await user.click(screen.getByRole("button", { name: "Actions for a.txt" }));
    expect(within(screen.getByRole("menu")).getByRole("menuitem", { name: "Rename" })).toBeInTheDocument();
    expect(within(screen.getByRole("menu")).queryByRole("menuitem", { name: "Share link…" })).not.toBeInTheDocument();
    second.unmount();

    vi.restoreAllMocks();
    const calls = fakeServer({ "GET /api/me/shares": share(true), "GET /api/me/files/photos": listing, "GET /api/me/links": [] });
    render(<Files share="photos" path="/" />);
    await screen.findByRole("link", { name: "a.txt" });
    await pick(user, "Actions for a.txt", "Share link…");
    expect(screen.getByRole("dialog", { name: "Share a.txt" })).toBeInTheDocument();
    // A share's user never asks for the node's setting: the share says.
    expect(calls.some((c) => c.path.startsWith("/api/settings"))).toBe(false);
  });
});

describe("Your own links", () => {
  it("are listed on My shares where a share allows them", async () => {
    const bob = { name: "bob", admin: false, created: "", sso: false, share_password: true };
    const calls = fakeServer({
      "GET /api/me/shares": [{ name: "photos", volume: "", path: "", access: [{ user: "bob", writable: true }], created: "", webdav: "/dav/photos/", links: true }],
      "GET /api/me/links": [{ ...made, by: "bob", share: "photos", volume: undefined, path: "/beach.jpg", name: "beach.jpg", url: "https://nas.example.com/l/abc" }],
      "DELETE /api/me/links/7": undefined,
    });
    render(<MyShares user={bob} sftpPort={2222} />);
    expect(await screen.findByText("Your public links")).toBeInTheDocument();
    expect(screen.getByText("https://nas.example.com/l/abc")).toBeInTheDocument();
    expect(screen.queryByRole("columnheader", { name: "Made by" })).not.toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Remove the link to beach.jpg" }));
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Remove link" }));
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE" && c.path === "/api/me/links/7")).toBe(true));
  });
});

describe("Every link", () => {
  it("lists each with who made it and why it doesn't work, and removes one", async () => {
    const calls = fakeServer({
      "GET /api/settings/links": { on: true },
      "GET /api/links": [
        { ...made, url: undefined, by: "bob", share: "photos", volume: undefined, path: "/beach.jpg", name: "beach.jpg" },
        { ...made, id: 3, url: undefined, by: "carol", share: "photos", volume: undefined, path: undefined, name: "old", dir: true, password: false, expires: undefined, state: "gone", last_used: undefined },
      ],
      "DELETE /api/links/3": undefined,
    });
    render(<PublicLinks />);
    expect(await screen.findByText("bob")).toBeInTheDocument();
    expect(screen.getByText("share photos, /beach.jpg · Expires", { exact: false })).toBeInTheDocument();
    expect(screen.getByText("Doesn't work")).toBeInTheDocument();
    expect(screen.getByText("share photos · Never expires")).toBeInTheDocument();
    // Nobody but its maker sees a link's address.
    expect(screen.queryByText(/\/l\//)).not.toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Remove the link to old" }));
    const confirm = screen.getByRole("dialog", { name: "Remove the link to old?" });
    await user.click(within(confirm).getByRole("button", { name: "Remove link" }));
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE" && c.path === "/api/links/3")).toBe(true));
  });

  it("says when links are off", async () => {
    fakeServer({ "GET /api/settings/links": { on: false }, "GET /api/links": [] });
    render(<PublicLinks />);
    expect(await screen.findByText("Public links are off")).toBeInTheDocument();
    expect(screen.getByText("No links yet.")).toBeInTheDocument();
  });
});

describe("Opening a link", () => {
  it("finds the code in the address", () => {
    expect(linkCode("/l/Ab_9-x")).toBe("Ab_9-x");
    expect(linkCode("/l/")).toBeNull();
    expect(linkCode("/l/a/b")).toBeNull();
    expect(linkCode("/")).toBeNull();
  });

  it("asks for the password, then shows the file", async () => {
    let open = false;
    const calls = fakeServer({
      "GET /api/l/abc": () => (open ? { name: "report.pdf", dir: false, entry: { name: "report.pdf", size: 4096, dir: false, mode: "", modified: "2026-12-01T10:00:00Z" } } : apiError(401, "This link needs a password.", "link_password")),
      "POST /api/l/abc/password": (b: unknown) => {
        if ((b as { password: string }).password !== "right one") return apiError(401, "Wrong password.", "link_wrong");
        open = true;
        return undefined;
      },
    });
    const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
    render(<PublicLinkPage code="abc" />);
    const user = userEvent.setup();
    await user.type(await screen.findByLabelText(/Password/), "wrong one");
    await user.click(screen.getByRole("button", { name: "Open" }));
    expect(await screen.findByText("Wrong password.")).toBeInTheDocument();
    await user.clear(screen.getByLabelText(/Password/));
    await user.type(screen.getByLabelText(/Password/), "right one");
    await user.click(screen.getByRole("button", { name: "Open" }));
    expect(await screen.findByRole("heading", { name: "report.pdf" })).toBeInTheDocument();
    expect(calls.filter((c) => c.method === "POST").map((c) => c.headers["X-TritonDrive"])).toEqual(["1", "1"]);
    await user.click(screen.getByRole("button", { name: "Download" }));
    expect((click.mock.contexts[0] as HTMLAnchorElement).getAttribute("href")).toBe("/api/l/abc/content?path=%2F");
    await user.click(screen.getByRole("button", { name: "Preview" }));
    expect(screen.getByRole("dialog", { name: "report.pdf" })).toBeInTheDocument();
  });

  it("says plainly why a link doesn't open", async () => {
    fakeServer({ "GET /api/l/old": apiError(410, "This link has expired.", "link_expired") });
    const first = render(<PublicLinkPage code="old" />);
    expect(await screen.findByText("This link has expired.")).toBeInTheDocument();
    expect(screen.getByText("Ask whoever sent it for a new one.")).toBeInTheDocument();
    first.unmount();
    vi.restoreAllMocks();
    fakeServer({ "GET /api/l/gone": apiError(404, "No such link.", "link_gone") });
    const second = render(<PublicLinkPage code="gone" />);
    expect(await screen.findByText("This link no longer exists.")).toBeInTheDocument();
    second.unmount();
    vi.restoreAllMocks();
    fakeServer({ "GET /api/l/shut": apiError(503, "Not available now.", "link_unavailable") });
    render(<PublicLinkPage code="shut" />);
    expect(await screen.findByText("This link isn't available now.")).toBeInTheDocument();
  });

  it("browses a folder, with thumbnails, and downloads it all as a zip", async () => {
    const calls = fakeServer({
      "GET /api/l/abc": { name: "Holiday", dir: true, entry: { name: "Holiday", size: 0, dir: true, mode: "", modified: "2026-12-01T10:00:00Z" } },
      "GET /api/l/abc/files": (_b: unknown, c: { path: string }) =>
        c.path.includes("path=%2Fdays")
          ? [{ name: "one.txt", size: 3, dir: false, mode: "", modified: "2026-12-01T10:00:00Z" }]
          : [
              { name: "days", size: 0, dir: true, mode: "", modified: "2026-12-01T10:00:00Z" },
              { name: "beach.jpg", size: 2048, dir: false, mode: "", modified: "2026-12-02T10:00:00Z" },
            ],
    });
    const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
    const { container } = render(<PublicLinkPage code="abc" />);
    expect(await screen.findByRole("link", { name: "beach.jpg" })).toHaveAttribute("href", "/api/l/abc/content?path=%2Fbeach.jpg");
    expect(container.querySelector("img.thumb")).toHaveAttribute("src", "/api/l/abc/thumbnail?path=%2Fbeach.jpg&t=2026-12-02T10%3A00%3A00Z");
    expect(calls.find((c) => c.path.startsWith("/api/l/abc/files"))?.path).toBe("/api/l/abc/files?path=%2F");
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Download all" }));
    expect((click.mock.contexts[0] as HTMLAnchorElement).getAttribute("href")).toBe("/api/l/abc/zip?path=%2F");
    expect(screen.getByRole("link", { name: "days" })).toHaveAttribute("href", "#/days");
    await user.click(screen.getByRole("link", { name: "days" }));
    expect(await screen.findByRole("link", { name: "one.txt" })).toHaveAttribute("href", "/api/l/abc/content?path=%2Fdays%2Fone.txt");
    expect(screen.getByRole("heading", { name: "days" })).toBeInTheDocument();
    expect(within(screen.getByRole("navigation", { name: "Folder" })).getByRole("link", { name: "Holiday" })).toHaveAttribute("href", "#/");
  });
});
