import { describe, expect, it, vi } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { Account, Profile, Provider } from "../api";
import { fakeServer, apiError } from "../test/fakeServer";
import { Accounts } from "./Accounts";
import { Pool } from "./Pool";
import { Volumes } from "./Volumes";
import { Files } from "./Files";
import { Shares } from "./Shares";
import { Settings } from "./Settings";
import { Dashboard } from "./Dashboard";

const GB = 1024 ** 3;
const folder: Provider = {
  id: "folder",
  label: "Local or mounted folder",
  description: "A directory on this server.",
  oauth: false,
  fields: [{ key: "path", label: "Folder path", kind: "text", required: true }],
};
const s3: Provider = {
  id: "s3",
  label: "S3-compatible storage",
  description: "Buckets.",
  oauth: false,
  fields: [
    { key: "endpoint", label: "Endpoint", kind: "text", required: true },
    { key: "secret_key", label: "Secret access key", kind: "secret", required: true },
    { key: "path_style", label: "Path-style requests", kind: "bool", required: false },
  ],
};
const google: Provider = { id: "gdrive", label: "Google Drive", description: "Sign in with Google.", oauth: true, fields: null };

function account(name: string, extra: Partial<Account> = {}): Account {
  return {
    name, provider: "folder", domain: `folder/${name}`, quota: 0, in_pool: false, draining: false,
    total: 100 * GB, used: 40 * GB, free: 60 * GB, created: "", stored: 0, shards: 0, healthy: true, ...extra,
  };
}

function profile(name: string, needs: number, available: boolean, survives = needs > 1 ? 1 : 0): Profile {
  return { name, label: name[0].toUpperCase() + name.slice(1), description: `${name} profile`, needs, survives, overhead: needs > 1 ? 2 : 1, available, free_data: -1, blocks: 0, bytes: 0 };
}

describe("Accounts", () => {
  it("lists accounts with their space and adds a folder account", async () => {
    let list = [account("disk1", { in_pool: true, stored: 5 * GB })];
    const calls = fakeServer({
      "GET /api/accounts": () => list,
      "GET /api/providers": [google, folder, s3],
      "POST /api/accounts/test": { total: 2 * GB, used: GB, free: GB, pools: ["p1"] },
      "POST /api/accounts": (body: unknown) => {
        const b = body as { name: string };
        list = [...list, account(b.name)];
        return list[1];
      },
    });
    render(<Accounts query={new URLSearchParams("added=g1")} />);
    expect(await screen.findByText("disk1")).toBeInTheDocument();
    expect(screen.getByText("In pool")).toBeInTheDocument();
    expect(screen.getByText(/40.0 GB of 100 GB/)).toBeInTheDocument();
    expect(screen.getByText(/Pool data here: 5.00 GB/)).toBeInTheDocument();
    expect(screen.getByText(/Account “g1” was added/)).toBeInTheDocument();

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Add account" }));
    await user.click(screen.getByRole("button", { name: /Local or mounted folder/ }));
    await user.type(screen.getByLabelText(/Account name/), "disk2");
    await user.type(screen.getByLabelText(/Folder path/), "/mnt/disk2");
    await user.click(screen.getByRole("button", { name: "Test connection" }));
    expect(await screen.findByText(/Connected\. 1.00 GB free of 2.00 GB/)).toBeInTheDocument();
    expect(screen.getByText(/already holds a TritonDrive pool/)).toBeInTheDocument();
    await user.type(screen.getByLabelText(/Most the pool may store here/), "lots");
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Add account" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("as a size");
    await user.clear(screen.getByLabelText(/Most the pool may store here/));
    await user.type(screen.getByLabelText(/Most the pool may store here/), "1 GB");
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Add account" }));
    await screen.findByText("disk2");
    expect(calls.find((c) => c.method === "POST" && c.path === "/api/accounts")?.body).toEqual({
      name: "disk2", provider: "folder", settings: { path: "/mnt/disk2" }, quota: GB,
    });
  });

  it("sends Google accounts to sign in", async () => {
    const assign = vi.fn();
    vi.spyOn(window, "location", "get").mockReturnValue({ ...window.location, assign } as Location);
    fakeServer({ "GET /api/accounts": [], "GET /api/providers": [google], "POST /api/accounts/google": { url: "https://accounts.google.com/o?x" } });
    render(<Accounts query={new URLSearchParams("error=Google+said+no")} />);
    expect(await screen.findByRole("alert")).toHaveTextContent("Google said no");
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Add account" }));
    await user.click(screen.getByRole("button", { name: /Google Drive/ }));
    await user.type(screen.getByLabelText(/Account name/), "gdrive-alex");
    await user.click(screen.getByRole("button", { name: "Sign in with Google" }));
    await waitFor(() => expect(assign).toHaveBeenCalledWith("https://accounts.google.com/o?x"));
  });

  it("refreshes, limits and removes accounts", async () => {
    const calls = fakeServer({
      "GET /api/accounts": [account("disk1", { error: "unreachable", checked: "2026-11-26T10:00:00Z" })],
      "GET /api/providers": [folder],
      "POST /api/accounts/disk1/refresh": account("disk1", { used: 50 * GB }),
      "PATCH /api/accounts/disk1": undefined,
      "DELETE /api/accounts/disk1": undefined,
    });
    render(<Accounts query={new URLSearchParams()} />);
    expect(await screen.findByText(/Last check failed: unreachable/)).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Refresh" }));
    expect(await screen.findByText(/50.0 GB of 100 GB/)).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Limit" }));
    await user.type(screen.getByLabelText(/Most the pool may store here/), "10 GB");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls.some((c) => c.method === "PATCH")).toBe(true));
    expect(calls.find((c) => c.method === "PATCH")?.body).toEqual({ quota: 10 * GB });
    await user.click(screen.getByRole("button", { name: "Remove" }));
    await user.click(screen.getByRole("button", { name: "Remove account" }));
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE")).toBe(true));
  });
});

describe("Pool", () => {
  it("creates a pool from chosen accounts", async () => {
    let exists = false;
    const calls = fakeServer({
      "GET /api/pool": () => (exists ? { exists: true, name: "home", id: "p1", health: "healthy", accounts: [], blocks: 0, logical_bytes: 0, stored_bytes: 0, degraded_blocks: 0, repair_queue: 0 } : { exists: false }),
      "GET /api/accounts": [account("a"), account("b"), account("c")],
      "GET /api/profiles": [profile("single", 1, true)],
      "POST /api/pool": () => {
        exists = true;
        return {};
      },
      "POST /api/pool/scan": [{ id: "old", name: "family", created: "", updated: "", accounts: ["a", "b"] }],
    });
    const onChange = vi.fn();
    render(<Pool onChange={onChange} />);
    expect(await screen.findByText("Create a new pool")).toBeInTheDocument();
    expect(screen.getByText(/mirroring or parity/)).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("checkbox", { name: /^c/ }));
    expect(screen.getByText(/With 2 accounts volumes can use mirroring/)).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: /Look for pools/ }));
    expect(await screen.findByText("family")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Create pool" }));
    await waitFor(() => expect(onChange).toHaveBeenCalled());
    expect(calls.find((c) => c.path === "/api/pool" && c.method === "POST")?.body).toEqual({ name: "home", accounts: ["a", "b"] });
  });

  it("shows a running pool and drains accounts", async () => {
    const calls = fakeServer({
      "GET /api/pool": {
        exists: true, name: "home", id: "p1", health: "degraded", created: "2026-11-26T10:00:00Z",
        accounts: [account("a", { in_pool: true, shards: 3, stored: GB }), account("b", { in_pool: true, draining: true, shards: 0 })],
        blocks: 3, logical_bytes: GB, stored_bytes: 2 * GB, degraded_blocks: 2, repair_queue: 2,
        jobs: [{ name: "scrub:deep", running: false, started: "2026-11-26T10:00:00Z", finished: "2026-11-26T10:01:00Z", error: "boom" }],
      },
      "GET /api/accounts": [account("a", { in_pool: true }), account("b", { in_pool: true, draining: true }), account("c")],
      "GET /api/profiles": [profile("single", 1, true), profile("parity", 3, false)],
      "POST /api/pool/accounts/a/drain": undefined,
      "POST /api/pool/accounts": undefined,
      "POST /api/pool/snapshot": undefined,
      "DELETE /api/pool/accounts/b": undefined,
    });
    render(<Pool onChange={() => {}} />);
    expect(await screen.findByText(/Storage pool “home”/)).toBeInTheDocument();
    expect(screen.getByText("Repairing")).toBeInTheDocument();
    expect(screen.getByText(/2 blocks missing a copy/)).toBeInTheDocument();
    expect(screen.getByText(/failed: boom/)).toBeInTheDocument();
    expect(screen.getByText("needs 3 accounts")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Drain" }));
    await user.click(screen.getByRole("button", { name: "+ c" }));
    await user.click(screen.getByRole("button", { name: "Snapshot now" }));
    await user.click(screen.getByRole("button", { name: "Remove" }));
    await user.click(screen.getByRole("button", { name: "Remove from pool" }));
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE")).toBe(true));
    expect(calls.find((c) => c.path === "/api/pool/accounts" && c.method === "POST")?.body).toEqual({ account: "c" });
    expect(calls.find((c) => c.path === "/api/pool/accounts/a/drain")?.body).toEqual({ draining: true });
  });

  it("points to accounts when there are none", async () => {
    fakeServer({ "GET /api/pool": { exists: false }, "GET /api/accounts": [], "GET /api/profiles": [] });
    render(<Pool onChange={() => {}} />);
    expect(await screen.findByText(/Add your accounts/)).toBeInTheDocument();
  });
});

describe("Volumes", () => {
  it("creates a volume with an available profile", async () => {
    let vols = [{ name: "media", profile: "mirror", quota: 10 * GB, used: GB, free: 9 * GB, created: "" }];
    const calls = fakeServer({
      "GET /api/volumes": () => vols,
      "GET /api/profiles": [profile("single", 1, true), profile("mirror", 2, true), profile("parity", 3, false)],
      "GET /api/pool": { exists: true },
      "POST /api/volumes": (b: unknown) => {
        vols = [...vols, { ...(b as typeof vols[0]), used: 0, free: -1, created: "" }];
        return vols[1];
      },
      "DELETE /api/volumes/media": undefined,
    });
    render(<Volumes />);
    expect(await screen.findByText("media")).toBeInTheDocument();
    expect(screen.getByText(/1.00 GB of 10.0 GB/)).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Create volume" }));
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getByRole("radio", { name: /Parity/ })).toBeDisabled();
    expect(within(dialog).getByRole("radio", { name: /Mirror/ })).toBeChecked();
    await user.type(within(dialog).getByLabelText(/Name/), "photos");
    await user.type(within(dialog).getByLabelText(/Size limit/), "1 TB");
    await user.click(within(dialog).getByRole("button", { name: "Create volume" }));
    await screen.findByText("photos");
    expect(calls.find((c) => c.method === "POST")?.body).toEqual({ name: "photos", profile: "mirror", quota: 1024 ** 4 });

    await user.click(screen.getAllByRole("button", { name: "Delete" })[0]);
    await user.click(screen.getByRole("button", { name: /Delete volume and all its files/ }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Type the volume's name");
    await user.type(screen.getByLabelText(/Type the volume's name/), "media");
    await user.click(screen.getByRole("button", { name: /Delete volume and all its files/ }));
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE")).toBe(true));
  });

  it("asks for a pool first", async () => {
    fakeServer({ "GET /api/volumes": [], "GET /api/profiles": [], "GET /api/pool": { exists: false } });
    render(<Volumes />);
    expect(await screen.findByText(/Create the pool/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Create volume" })).toBeDisabled();
  });
});

describe("Files", () => {
  it("lists, creates folders, renames and deletes", async () => {
    const calls = fakeServer({
      "GET /api/files/media": [
        { name: "films", size: 0, dir: true, mode: "drwxr-xr-x", modified: "" },
        { name: "a.txt", size: 2048, dir: false, mode: "-rw-r--r--", modified: "2026-11-26T10:00:00Z" },
      ],
      "POST /api/files/media/mkdir": undefined,
      "POST /api/files/media/move": () => apiError(409, "something named \"b.txt\" already exists", "conflict"),
      "DELETE /api/files/media": undefined,
    });
    render(<Files volume="media" path="/docs" />);
    expect(await screen.findByText(/a\.txt/)).toBeInTheDocument();
    expect(screen.getByText("2.00 KB")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: /a\.txt/ })).toHaveAttribute("href", "/api/files/media/content?path=%2Fdocs%2Fa.txt");
    expect(screen.getByRole("link", { name: /films/ })).toHaveAttribute("href", "#/files/media?path=%2Fdocs%2Ffilms");
    expect(screen.getByRole("link", { name: /Up/ })).toHaveAttribute("href", "#/files/media?path=%2F");

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "New folder" }));
    await user.type(screen.getByLabelText(/Folder name/), "a/b");
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("without slashes");
    await user.clear(screen.getByLabelText(/Folder name/));
    await user.type(screen.getByLabelText(/Folder name/), "new");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls.find((c) => c.path.endsWith("/mkdir"))?.body).toEqual({ path: "/docs/new" }));

    await user.click(screen.getAllByRole("button", { name: "Rename" })[1]);
    await user.clear(screen.getByLabelText(/New name/));
    await user.type(screen.getByLabelText(/New name/), "b.txt");
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("already exists");
    await user.click(screen.getByRole("button", { name: "Cancel" }));

    await user.click(screen.getAllByRole("button", { name: "Delete" })[0]);
    expect(screen.getByText(/everything in it will be deleted/)).toBeInTheDocument();
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Delete" }));
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE" && c.path.includes("films"))).toBe(true));
  });

  it("uploads files", async () => {
    const sent: { url: string; body: unknown }[] = [];
    class FakeXHR {
      upload = { onprogress: null as ((e: { lengthComputable: boolean; loaded: number; total: number }) => void) | null };
      status = 201;
      responseText = JSON.stringify({ name: "up.bin", size: 3, dir: false, mode: "", modified: "" });
      onload: (() => void) | null = null;
      onerror: (() => void) | null = null;
      url = "";
      open(_m: string, url: string) {
        this.url = url;
      }
      setRequestHeader() {}
      send(body: unknown) {
        sent.push({ url: this.url, body });
        this.upload.onprogress?.({ lengthComputable: true, loaded: 1, total: 3 });
        setTimeout(() => this.onload?.(), 0);
      }
    }
    vi.stubGlobal("XMLHttpRequest", FakeXHR);
    fakeServer({ "GET /api/files/media": [] });
    render(<Files volume="media" path="/" />);
    expect(await screen.findByText("This folder is empty.")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.upload(screen.getByTestId("upload"), new File(["abc"], "up.bin"));
    await waitFor(() => expect(sent).toHaveLength(1));
    expect(sent[0].url).toBe("/api/files/media/content?path=%2Fup.bin");
    vi.unstubAllGlobals();
  });
});

describe("Shares", () => {
  it("creates a share with per-user access and shows how to connect", async () => {
    let shares: object[] = [];
    const calls = fakeServer({
      "GET /api/shares": () => shares,
      "GET /api/users": [{ name: "admin", admin: true, created: "" }, { name: "alice", admin: false, created: "" }],
      "GET /api/volumes": [{ name: "media", profile: "single", quota: 0, used: 0, free: -1, created: "" }],
      "POST /api/shares": (b: unknown) => {
        shares = [{ ...(b as object), created: "", webdav: "/dav/films/" }];
        return shares[0];
      },
    });
    render(<Shares sftpPort={2222} />);
    expect(await screen.findByText("alice")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Create share" }));
    await user.type(screen.getByLabelText(/Share name/), "films");
    await user.clear(screen.getByLabelText(/Folder/));
    await user.type(screen.getByLabelText(/Folder/), "/films");
    await user.selectOptions(screen.getByLabelText("Access for alice"), "rw");
    await user.selectOptions(screen.getByLabelText("Access for admin"), "ro");
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Create share" }));
    expect(await screen.findByText(/alice · read & write/)).toBeInTheDocument();
    expect(calls.find((c) => c.method === "POST")?.body).toEqual({
      name: "films", volume: "media", path: "/films",
      access: [{ user: "alice", writable: true }, { user: "admin", writable: false }],
    });
    await user.click(screen.getByRole("button", { name: "How to connect" }));
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getAllByText(`${window.location.origin}/dav/films/`).length).toBeGreaterThan(0);
    expect(within(dialog).getByText(`sftp://${window.location.hostname}:2222/films`)).toBeInTheDocument();
  });

  it("manages users", async () => {
    const calls = fakeServer({
      "GET /api/shares": [],
      "GET /api/users": [{ name: "admin", admin: true, created: "" }],
      "GET /api/volumes": [],
      "POST /api/users": (b: unknown) => ({ ...(b as object), created: "" }),
      "PATCH /api/users/admin": undefined,
    });
    render(<Shares sftpPort={0} />);
    expect(await screen.findByText(/Create a volume/)).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Add user" }));
    await user.type(screen.getByLabelText(/User name/), "Bob");
    await user.type(screen.getByLabelText(/Password/), "password1");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls.find((c) => c.method === "POST")?.body).toEqual({ name: "bob", password: "password1", admin: false }));
    await user.click(screen.getByRole("button", { name: "Set password" }));
    await user.type(screen.getByLabelText(/Password/), "password2");
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText(/Password changed/)).toBeInTheDocument();
  });
});

describe("Settings and Dashboard", () => {
  it("saves the Google client and downloads the recovery key", async () => {
    const calls = fakeServer({
      "GET /api/settings/google": { client_id: "old-id", configured: true, redirect_url: "https://nas/api/oauth/google/callback" },
      "PUT /api/settings/google": undefined,
      "POST /api/recovery-key": (b: unknown) => ((b as { password: string }).password === "pw" ? { key: "KEY" } : apiError(403, "access denied", "denied")),
    });
    URL.createObjectURL = vi.fn(() => "blob:key");
    URL.revokeObjectURL = vi.fn();
    const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
    render(<Settings user={{ name: "admin", admin: true, created: "" }} onSignOut={() => {}} />);
    expect(await screen.findByText("https://nas/api/oauth/google/callback")).toBeInTheDocument();
    expect(screen.getByText(/A client is configured \(old-id\)/)).toBeInTheDocument();
    const user = userEvent.setup();
    await user.type(screen.getByLabelText(/Client ID/), "id");
    await user.type(screen.getByLabelText(/Client secret/), "secret");
    await user.click(screen.getByRole("button", { name: "Save Google client" }));
    expect(await screen.findByText("Saved.")).toBeInTheDocument();
    expect(calls.find((c) => c.method === "PUT")?.body).toEqual({ client_id: "id", client_secret: "secret" });
    await user.type(screen.getByLabelText(/Password for admin/), "bad");
    await user.click(screen.getByRole("button", { name: "Download recovery key" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("access denied");
    await user.clear(screen.getByLabelText(/Password for admin/));
    await user.type(screen.getByLabelText(/Password for admin/), "pw");
    await user.click(screen.getByRole("button", { name: "Download recovery key" }));
    await waitFor(() => expect(click).toHaveBeenCalled());
    expect(URL.createObjectURL).toHaveBeenCalled();
  });

  it("summarises a working NAS", async () => {
    fakeServer({
      "GET /api/accounts": [account("a", { in_pool: true })],
      "GET /api/pool": { exists: true, name: "home", health: "healthy", degraded_blocks: 0, last_snapshot: "2026-11-26T10:00:00Z" },
      "GET /api/volumes": [{ name: "media", profile: "single", quota: 0, used: GB, free: 9 * GB, created: "" }],
      "GET /api/shares": [{ name: "s" }],
    });
    render(<Dashboard />);
    expect(await screen.findByText("Healthy")).toBeInTheDocument();
    expect(screen.queryByText("Getting started")).not.toBeInTheDocument();
    expect(screen.getByText("60.0 GB")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "media" })).toHaveAttribute("href", "#/files/media");
  });
});
