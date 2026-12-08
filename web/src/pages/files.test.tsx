import { afterEach, describe, expect, it, vi } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { ToastProvider } from "../components";
import { apiError, fakeServer } from "../test/fakeServer";
import { pause, sizes, uploadFile } from "../uploads";
import { Files } from "./Files";
import { Trash } from "./Trash";

// The file browser's everyday work (ADR-0060): the trash, uploads that ask
// before replacing and go up in pieces, folders, several entries at once,
// search and previews.

const listing = [
  { name: "films", size: 0, dir: true, mode: "drwxr-xr-x", modified: "2026-11-20T10:00:00Z" },
  { name: "b.txt", size: 10, dir: false, mode: "-rw-r--r--", modified: "2026-11-25T10:00:00Z" },
  { name: "a.txt", size: 2048, dir: false, mode: "-rw-r--r--", modified: "2026-11-26T10:00:00Z" },
];

/** fakeXHR answers XMLHttpRequest uploads with reply, and notes each. */
function fakeXHR(reply: (method: string, url: string) => { status: number; body: unknown } | "network") {
  const sent: string[] = [];
  class FakeXHR {
    upload = { onprogress: null };
    status = 0;
    responseText = "";
    onload: (() => void) | null = null;
    onerror: (() => void) | null = null;
    method = "";
    url = "";
    open(m: string, url: string) {
      this.method = m;
      this.url = url;
    }
    setRequestHeader() {}
    send() {
      sent.push(`${this.method} ${this.url}`);
      const r = reply(this.method, this.url);
      setTimeout(() => {
        if (r === "network") {
          this.onerror?.();
          return;
        }
        this.status = r.status;
        this.responseText = JSON.stringify(r.body);
        this.onload?.();
      }, 0);
    }
  }
  vi.stubGlobal("XMLHttpRequest", FakeXHR);
  return sent;
}

const created = { status: 201, body: { name: "x", size: 3, dir: false, mode: "", modified: "", path: "/x" } };
const exists = { status: 409, body: { error: "A file named it is already there.", code: "exists" } };

const usual = { ...sizes };
afterEach(() => {
  Object.assign(sizes, usual);
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  localStorage.clear();
});

describe("Uploads", () => {
  it("asks before replacing a file, once or for every file", async () => {
    const sent = fakeXHR((_m, url) => (url.includes("exists=fail") ? exists : created));
    const calls = fakeServer({ "GET /api/files/media": listing });
    render(<Files volume="media" path="/docs" />);
    await screen.findByRole("link", { name: "a.txt" });
    const user = userEvent.setup();
    await user.upload(screen.getByTestId("upload"), [new File(["new a"], "a.txt"), new File(["new b"], "b.txt")]);
    const ask = await screen.findByRole("dialog", { name: "“a.txt” is already here" });
    expect(within(ask).getByText(/goes to the trash/)).toBeInTheDocument();
    await user.click(within(ask).getByLabelText("Do the same for every other file already here"));
    await user.click(within(ask).getByRole("button", { name: "Keep both" }));
    await waitFor(() => expect(sent).toHaveLength(4));
    expect(sent).toEqual([
      "PUT /api/files/media/content?path=%2Fdocs%2Fa.txt&exists=fail",
      "PUT /api/files/media/content?path=%2Fdocs%2Fa.txt&exists=keep",
      "PUT /api/files/media/content?path=%2Fdocs%2Fb.txt&exists=fail",
      "PUT /api/files/media/content?path=%2Fdocs%2Fb.txt&exists=keep",
    ]);
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    expect(calls.filter((c) => c.method !== "GET")).toEqual([]);
  });

  it("skips a file when asked to", async () => {
    const sent = fakeXHR(() => exists);
    fakeServer({ "GET /api/files/media": listing });
    render(<Files volume="media" path="/docs" />);
    await screen.findByRole("link", { name: "a.txt" });
    const user = userEvent.setup();
    await user.upload(screen.getByTestId("upload"), new File(["new a"], "a.txt"));
    const ask = await screen.findByRole("dialog", { name: "“a.txt” is already here" });
    expect(within(ask).queryByLabelText(/Do the same/)).not.toBeInTheDocument();
    await user.click(within(ask).getByRole("button", { name: "Skip" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(sent).toHaveLength(1);
  });

  it("uploads a folder with the folders in it", async () => {
    const sent = fakeXHR(() => created);
    const calls = fakeServer({ "GET /api/files/media": [], "POST /api/files/media/mkdir": undefined });
    render(<Files volume="media" path="/" />);
    await screen.findByText("This folder is empty.");
    const inFolder = (content: string, rel: string) => {
      const f = new File([content], rel.split("/").pop()!);
      Object.defineProperty(f, "webkitRelativePath", { value: rel });
      return f;
    };
    expect(screen.getByTestId("upload-folder")).toHaveAttribute("webkitdirectory");
    const user = userEvent.setup();
    await user.upload(screen.getByTestId("upload-folder"), [inFolder("a", "trip/day 1/a.jpg"), inFolder("b", "trip/b.jpg")]);
    await waitFor(() => expect(sent).toHaveLength(2));
    expect(calls.filter((c) => c.path.endsWith("/mkdir")).map((c) => c.body)).toEqual([{ path: "/trip" }, { path: "/trip/day 1" }]);
    expect(sent).toEqual(["PUT /api/files/media/content?path=%2Ftrip%2Fday%201%2Fa.jpg&exists=fail", "PUT /api/files/media/content?path=%2Ftrip%2Fb.jpg&exists=fail"]);
  });

  it("sends a big file in pieces, and goes on from what the node has after a dropped connection", async () => {
    Object.assign(sizes, { piecesAbove: 4, piece: 4 });
    vi.spyOn(pause, "ms").mockResolvedValue();
    let pieces = 0;
    const sent = fakeXHR((_m, url) => {
      pieces++;
      if (pieces === 2) return "network";
      const off = Number(new URL(url, "http://x").searchParams.get("offset"));
      return { status: 200, body: { id: "w1", path: "/big.bin", size: 10, have: Math.min(off + 4, 10) } };
    });
    let finished = 0;
    const calls = fakeServer({
      "POST /api/files/media/uploads": { id: "w1", path: "/big.bin", size: 10, have: 0 },
      "GET /api/files/media/uploads/w1": { id: "w1", path: "/big.bin", size: 10, have: 4 },
      "POST /api/files/media/uploads/w1/finish": () => (++finished === 1 ? apiError(409, "A file named big.bin is already there.", "exists") : { name: "big.bin", size: 10 }),
    });
    const progress: number[] = [];
    const ask = vi.fn().mockResolvedValue("replace");
    const r = await uploadFile("media", "/big.bin", new File(["0123456789"], "big.bin"), ask, (p) => progress.push(p));
    expect(r).toBe("done");
    expect(sent).toEqual([
      "PUT /api/files/media/uploads/w1?offset=0",
      "PUT /api/files/media/uploads/w1?offset=4",
      "PUT /api/files/media/uploads/w1?offset=4",
      "PUT /api/files/media/uploads/w1?offset=8",
    ]);
    expect(calls.map((c) => `${c.method} ${c.path}`)).toEqual([
      "POST /api/files/media/uploads",
      "GET /api/files/media/uploads/w1",
      "POST /api/files/media/uploads/w1/finish",
      "POST /api/files/media/uploads/w1/finish",
    ]);
    expect(calls[0].body).toEqual({ path: "/big.bin", size: 10, exists: "fail" });
    // Someone made big.bin meanwhile: asked, then finished without sending it again.
    expect(ask).toHaveBeenCalledTimes(1);
    expect(calls[3].body).toEqual({ exists: "replace" });
    expect(progress[progress.length - 1]).toBe(1);
  });

  it("gives up on a big file after five failed tries, and drops what came of it", async () => {
    Object.assign(sizes, { piecesAbove: 4, piece: 4 });
    vi.spyOn(pause, "ms").mockResolvedValue();
    const sent = fakeXHR(() => "network");
    const calls = fakeServer({
      "POST /api/files/media/uploads": { id: "w1", path: "/big.bin", size: 10, have: 0 },
      "GET /api/files/media/uploads/w1": () => apiError(502, "unavailable", "unavailable"),
      "DELETE /api/files/media/uploads/w1": undefined,
    });
    await expect(uploadFile("media", "/big.bin", new File(["0123456789"], "big.bin"), vi.fn(), () => {})).rejects.toThrow("interrupted");
    expect(sent).toHaveLength(5);
    expect(calls.some((c) => c.method === "DELETE")).toBe(true);
  });
});

describe("Several at once", () => {
  it("ticks entries to download as a zip, move and delete", async () => {
    const calls = fakeServer({ "GET /api/files/media": listing, "POST /api/files/media/move": undefined, "DELETE /api/files/media": undefined });
    const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
    render(<Files volume="media" path="/docs" />);
    await screen.findByRole("link", { name: "a.txt" });
    const user = userEvent.setup();
    await user.click(screen.getByRole("checkbox", { name: "Select a.txt" }));
    await user.click(screen.getByRole("checkbox", { name: "Select b.txt" }));
    const bar = screen.getByRole("toolbar", { name: "Ticked" });
    expect(within(bar).getByText("2 selected")).toBeInTheDocument();
    expect(screen.getByRole("checkbox", { name: "Select all" })).toHaveProperty("indeterminate", true);

    await user.click(within(bar).getByRole("button", { name: "Download" }));
    expect((click.mock.contexts[0] as HTMLAnchorElement).getAttribute("href")).toBe("/api/files/media/zip?path=%2Fdocs&name=a.txt&name=b.txt");

    await user.click(within(bar).getByRole("button", { name: "Move to…" }));
    const move = screen.getByRole("dialog", { name: "Move 2 items" });
    expect(within(move).getByRole("button", { name: "Move here" })).toBeDisabled();
    await user.click(await within(move).findByRole("button", { name: "films" }));
    await user.click(within(move).getByRole("button", { name: "Move here" }));
    await waitFor(() => expect(calls.filter((c) => c.path.endsWith("/move")).map((c) => c.body)).toEqual([
      { from: "/docs/a.txt", to: "/docs/films/a.txt" },
      { from: "/docs/b.txt", to: "/docs/films/b.txt" },
    ]));

    await user.click(screen.getByRole("checkbox", { name: "Select all" }));
    await user.click(within(screen.getByRole("toolbar", { name: "Ticked" })).getByRole("button", { name: "Delete" }));
    const confirm = screen.getByRole("dialog", { name: "Delete 3 items?" });
    expect(within(confirm).getByText("They go to the trash. You can restore them for 30 days.")).toBeInTheDocument();
    await user.click(within(confirm).getByRole("button", { name: "Delete" }));
    await waitFor(() => expect(calls.filter((c) => c.method === "DELETE").map((c) => c.path)).toEqual([
      "/api/files/media?path=%2Fdocs%2Ffilms",
      "/api/files/media?path=%2Fdocs%2Fa.txt",
      "/api/files/media?path=%2Fdocs%2Fb.txt",
    ]));
  });

  it("downloads a folder as a zip, and links to the trash", async () => {
    fakeServer({ "GET /api/files/media": listing });
    const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
    render(<Files volume="media" path="/docs" />);
    await screen.findByRole("link", { name: "a.txt" });
    expect(screen.getByRole("link", { name: "Trash" })).toHaveAttribute("href", "#/trash/media");
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Actions for films" }));
    await user.click(within(screen.getByRole("menu")).getByRole("menuitem", { name: "Download as zip" }));
    expect((click.mock.contexts[0] as HTMLAnchorElement).getAttribute("href")).toBe("/api/files/media/zip?path=%2Fdocs%2Ffilms");
  });
});

describe("Copies", () => {
  it("copies in the volume at once, into a folder picked", async () => {
    const calls = fakeServer({
      "GET /api/files/media": listing,
      "GET /api/volumes": [{ name: "media" }],
      "POST /api/files/media/copy": (b: unknown) => ({ path: `/docs/films/${(b as { from: string }).from.split("/").pop()}` }),
    });
    render(
      <ToastProvider>
        <Files volume="media" path="/docs" />
      </ToastProvider>,
    );
    await screen.findByRole("link", { name: "a.txt" });
    const user = userEvent.setup();
    await user.click(screen.getByRole("checkbox", { name: "Select a.txt" }));
    await user.click(screen.getByRole("checkbox", { name: "Select films" }));
    await user.click(within(screen.getByRole("toolbar", { name: "Ticked" })).getByRole("button", { name: "Copy to…" }));
    const copy = screen.getByRole("dialog", { name: "Copy 2 items" });
    expect(within(copy).getByText(/take no time and no extra space/)).toBeInTheDocument();
    // One volume: nowhere else to pick.
    expect(within(copy).queryByLabelText("Volume")).not.toBeInTheDocument();
    await user.click(await within(copy).findByRole("button", { name: "films" }));
    expect(within(copy).getByText("A folder can't be copied into itself.")).toBeInTheDocument();
    expect(within(copy).getByRole("button", { name: "Copy here" })).toBeDisabled();
    await user.click(within(copy).getByRole("button", { name: "docs" }));
    await user.click(within(copy).getByRole("button", { name: "Copy here" }));
    await waitFor(() =>
      expect(calls.filter((c) => c.path.endsWith("/copy")).map((c) => c.body)).toEqual([
        { from: "/docs/films", into: "/docs" },
        { from: "/docs/a.txt", into: "/docs" },
      ]),
    );
    expect(await screen.findByText("Copied 2 items")).toBeInTheDocument();
  });

  it("copies to another volume in the background, and cancels it", async () => {
    const job = { id: "j1", by: "admin", from: "media", sources: ["/docs/a.txt"], to: "backup", into: "/", started: "2026-12-09T10:00:00Z", state: "running", files: 0, bytes: 512, total_files: 1, total_bytes: 2048 };
    let jobs: unknown[] = [];
    const calls = fakeServer({
      "GET /api/files/media": listing,
      "GET /api/files/backup": [],
      "GET /api/volumes": [{ name: "media" }, { name: "backup" }],
      "POST /api/files/media/copy": () => {
        jobs = [job];
        return job;
      },
      "GET /api/copies": () => jobs,
      "POST /api/copies/j1/cancel": () => {
        jobs = [{ ...job, state: "cancelled" }];
        return undefined;
      },
    });
    render(
      <ToastProvider>
        <Files volume="media" path="/docs" />
      </ToastProvider>,
    );
    await screen.findByRole("link", { name: "a.txt" });
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Actions for a.txt" }));
    await user.click(within(screen.getByRole("menu")).getByRole("menuitem", { name: "Copy to…" }));
    const copy = screen.getByRole("dialog", { name: "Copy a.txt" });
    await user.selectOptions(await within(copy).findByLabelText("Volume"), "backup");
    expect(within(copy).getByText("Copies to another volume run in the background.")).toBeInTheDocument();
    expect(await within(copy).findByText("No folders here.")).toBeInTheDocument();
    await user.click(within(copy).getByRole("button", { name: "Copy here" }));
    await waitFor(() => expect(calls.find((c) => c.path === "/api/files/media/copy")?.body).toEqual({ sources: ["/docs/a.txt"], volume: "backup", into: "/" }));
    const panel = await screen.findByRole("status", { name: "Copies to other volumes" });
    expect(await within(panel).findByText("Copying a.txt to backup")).toBeInTheDocument();
    expect(within(panel).getByText("512 B of 2.00 KB")).toBeInTheDocument();
    await user.click(within(panel).getByRole("button", { name: "Cancel" }));
    expect(await within(panel).findByText("Cancelled a.txt to backup")).toBeInTheDocument();
    expect(calls.some((c) => c.method === "POST" && c.path === "/api/copies/j1/cancel")).toBe(true);
    await user.click(within(panel).getByRole("button", { name: "Close" }));
    await waitFor(() => expect(screen.queryByRole("status", { name: "Copies to other volumes" })).not.toBeInTheDocument());
  });
});

describe("Thumbnails", () => {
  it("shows pictures' thumbnails in the list and in a grid, which is kept", async () => {
    fakeServer({ "GET /api/files/media": [...listing, { name: "photo.png", size: 4, dir: false, mode: "", modified: "2026-11-26T10:00:00Z" }] });
    const first = render(<Files volume="media" path="/docs" />);
    expect(await screen.findByRole("link", { name: "photo.png" })).toBeInTheDocument();
    const thumbs = () => [...first.container.querySelectorAll("img.thumb")].map((i) => i.getAttribute("src"));
    expect(thumbs()).toEqual(["/api/files/media/thumbnail?path=%2Fdocs%2Fphoto.png&t=2026-11-26T10%3A00%3A00Z"]);
    const user = userEvent.setup();
    expect(screen.getByRole("button", { name: "List" })).toHaveAttribute("aria-pressed", "true");
    await user.click(screen.getByRole("button", { name: "Grid" }));
    const grid = screen.getByRole("list", { name: "In docs" });
    expect(within(grid).getAllByRole("listitem")).toHaveLength(4);
    expect(within(grid).getByRole("link", { name: /^films Folder$/ })).toHaveAttribute("href", "#/files/media?path=%2Fdocs%2Ffilms");
    expect(within(grid).getByRole("link", { name: /^a\.txt 2\.00 KB$/ })).toHaveAttribute("href", "/api/files/media/content?path=%2Fdocs%2Fa.txt");
    expect(thumbs()).toHaveLength(1);
    expect(within(grid).getByRole("button", { name: "Actions for a.txt" })).toBeInTheDocument();
    first.unmount();
    render(<Files volume="media" path="/docs" />);
    expect(await screen.findByRole("list", { name: "In docs" })).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Grid" })).toHaveAttribute("aria-pressed", "true");
  });
});

describe("Search", () => {
  it("finds names below the folder, each with its folder", async () => {
    const calls = fakeServer({
      "GET /api/files/media": listing,
      "GET /api/files/media/search": {
        results: [{ name: "Budget 2026.xlsx", size: 5, dir: false, mode: "", modified: "2026-11-26T10:00:00Z", folder: "/docs/plans" }],
        more: false,
      },
    });
    render(<Files volume="media" path="/docs" />);
    await screen.findByRole("link", { name: "a.txt" });
    const user = userEvent.setup();
    await user.type(screen.getByRole("searchbox", { name: "Search by name" }), "budget 2026{Enter}");
    expect(await screen.findByText("1 found for “budget 2026” in docs.")).toBeInTheDocument();
    expect(calls.find((c) => c.path.includes("/search"))?.path).toBe("/api/files/media/search?path=%2Fdocs&q=budget%202026");
    expect(screen.getByRole("link", { name: "/docs/plans" })).toHaveAttribute("href", "#/files/media?path=%2Fdocs%2Fplans");
    expect(screen.getByRole("link", { name: "Budget 2026.xlsx" })).toHaveAttribute("href", "/api/files/media/content?path=%2Fdocs%2Fplans%2FBudget%202026.xlsx");
    expect(screen.queryByRole("link", { name: "a.txt" })).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Clear search" }));
    expect(screen.getByRole("link", { name: "a.txt" })).toBeInTheDocument();
  });
});

describe("Previews", () => {
  it("shows a file, with the next and previous", async () => {
    fakeServer({
      "GET /api/files/media": [...listing, { name: "photo.png", size: 4, dir: false, mode: "", modified: "2026-11-26T10:00:00Z" }],
      "GET /api/files/media/content": () => new Response("hello from b", { status: 206 }),
    });
    render(<Files volume="media" path="/docs" />);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("link", { name: "photo.png" }));
    const view = screen.getByRole("dialog", { name: "photo.png" });
    expect(within(view).getByRole("img", { name: "photo.png" })).toHaveAttribute("src", "/api/files/media/content?path=%2Fdocs%2Fphoto.png&inline=1");
    expect(within(view).getByText("3 of 3")).toBeInTheDocument();
    expect(within(view).getByRole("button", { name: "Next file" })).toBeDisabled();
    await user.click(within(view).getByRole("button", { name: "Previous file" }));
    const text = await screen.findByRole("dialog", { name: "b.txt" });
    expect(await within(text).findByText("hello from b")).toBeInTheDocument();
    await user.keyboard("{ArrowLeft}");
    expect(await screen.findByRole("dialog", { name: "a.txt" })).toBeInTheDocument();
  });
});

describe("Trash", () => {
  const items = [
    { id: "t2", path: "/docs/old", dir: true, size: 2048, deleted: "2026-12-08T10:00:00Z", by: "alice" },
    { id: "t1", path: "/docs/a.txt", dir: false, size: 3, deleted: "2026-12-07T10:00:00Z", by: "admin" },
  ];

  it("restores, deletes forever, and empties a volume's trash", async () => {
    const calls = fakeServer({
      "GET /api/files/media/trash": items,
      "POST /api/files/media/trash/t1/restore": { path: "/docs/a (2).txt" },
      "DELETE /api/files/media/trash/t2": undefined,
      "DELETE /api/files/media/trash": { deleted: 2, left: 0 },
    });
    render(<Trash volume="media" />);
    expect(await screen.findByText("old")).toBeInTheDocument();
    expect(screen.getByRole("heading", { level: 1, name: "Trash" })).toBeInTheDocument();
    expect(screen.getAllByRole("link", { name: "/docs" })[0]).toHaveAttribute("href", "#/files/media?path=%2Fdocs");
    expect(screen.getByText(/by alice/)).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Actions for a.txt" }));
    await user.click(within(screen.getByRole("menu")).getByRole("menuitem", { name: "Restore" }));
    await waitFor(() => expect(calls.some((c) => c.path === "/api/files/media/trash/t1/restore")).toBe(true));

    await user.click(screen.getByRole("button", { name: "Actions for old" }));
    await user.click(within(screen.getByRole("menu")).getByRole("menuitem", { name: "Delete forever" }));
    const forever = screen.getByRole("dialog", { name: "Delete old forever?" });
    expect(within(forever).getByText(/The folder and everything in it will be gone for good/)).toBeInTheDocument();
    await user.click(within(forever).getByRole("button", { name: "Delete forever" }));
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE" && c.path === "/api/files/media/trash/t2")).toBe(true));

    await user.click(screen.getByRole("button", { name: "Empty trash" }));
    await user.click(within(screen.getByRole("dialog", { name: "Empty the trash?" })).getByRole("button", { name: "Empty trash" }));
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE" && c.path === "/api/files/media/trash")).toBe(true));
  });

  it("only shows a share's trash to who may only read it", async () => {
    fakeServer({
      "GET /api/me/files/photos/trash": [{ ...items[1], path: "/a.txt", by: undefined }],
      "GET /api/me/shares": [{ name: "photos", volume: "", path: "", access: [{ user: "carol", writable: false }], created: "", webdav: "" }],
    });
    render(<Trash share="photos" />);
    expect(await screen.findByText("You can only read this share, so you can't restore from its trash.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Empty trash" })).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Actions for a.txt" })).not.toBeInTheDocument();
    expect(screen.getByRole("link", { name: "/" })).toHaveAttribute("href", "#/my/photos?path=%2F");
  });

  it("says what the trash is for when it is empty", async () => {
    fakeServer({ "GET /api/files/media/trash": [] });
    render(<Trash volume="media" />);
    expect(await screen.findByText("The trash is empty.")).toBeInTheDocument();
    expect(screen.getByText(/snapshots keep those/)).toBeInTheDocument();
  });
});
