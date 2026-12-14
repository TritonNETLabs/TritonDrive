import { describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { type Account, type KeyRotation, type KeySlot, type Profile, type Provider, type SignIn, type User, browser } from "../api";
import { fakeServer, apiError } from "../test/fakeServer";
import { Accounts } from "./Accounts";
import { Pool } from "./Pool";
import { Volumes } from "./Volumes";
import { Files, fileIcon } from "./Files";
import { Shares } from "./Shares";
import { MyShares } from "./MyShares";
import { Settings } from "./Settings";
import { Dashboard } from "./Dashboard";

const GB = 1024 ** 3;
const localAdmin: User = { name: "admin", admin: true, created: "", sso: false, share_password: true };
const ssoAdmin: User = { name: "alice", admin: true, created: "", sso: true, share_password: false };
const authentik: SignIn = { password: false, sso: "authentik", admin_group: "tritondrive-admins" };
const nodeSlot: KeySlot = { id: "n1", kind: "node", created: "2026-12-01T00:00:00Z" };
const folder: Provider = {
  id: "folder",
  label: "Local or mounted folder",
  description: "A directory on this server.",
  oauth: false,
  reports_size: true,
  fields: [{ key: "path", label: "Folder path", kind: "text", required: true }],
};
const s3: Provider = {
  id: "s3",
  label: "S3-compatible storage",
  description: "Buckets.",
  oauth: false,
  reports_size: false,
  fields: [
    { key: "endpoint", label: "Endpoint", kind: "text", required: true },
    { key: "secret_key", label: "Secret access key", kind: "secret", required: true },
    { key: "path_style", label: "Path-style requests", kind: "bool", required: false },
  ],
};
const google: Provider = { id: "gdrive", label: "Google Drive", description: "Sign in with Google.", oauth: true, fields: null, reports_size: true };
const onedrive: Provider = { id: "onedrive", label: "OneDrive", description: "Sign in with a personal Microsoft account.", oauth: true, fields: null, reports_size: true };

function account(name: string, extra: Partial<Account> = {}): Account {
  return {
    name, provider: "folder", domain: `folder/${name}`, quota: 0, in_pool: false, draining: false,
    total: 100 * GB, used: 40 * GB, free: 60 * GB, needs_size: false, created: "", stored: 0, shards: 0, healthy: true, full: false,
    daily_upload: 0, daily_download: 0, auto_rebalance: false, reserve: 0, target: 0, auto_target: 0,
    today: { day: "2026-11-30", bytes_up: 0, bytes_down: 0, upkeep_up: 0, upkeep_down: 0, upload_bps: 0, download_bps: 0, requests: 0, errors: 0, throttled: 0 },
    ...extra,
  };
}

function profile(name: string, needs: number, available: boolean, survives = needs > 1 ? 1 : 0): Profile {
  return { name, label: name[0].toUpperCase() + name.slice(1), description: `${name} profile`, needs, survives, overhead: needs > 1 ? 2 : 1, available, free_data: -1, blocks: 0, bytes: 0 };
}

/** pick opens a "…" menu and chooses an item. */
async function pick(user: ReturnType<typeof userEvent.setup>, menu: string, item: string) {
  await user.click(screen.getByRole("button", { name: menu }));
  await user.click(within(screen.getByRole("menu")).getByRole("menuitem", { name: item }));
}

describe("Accounts", () => {
  it("lists accounts with their space and adds a folder account", async () => {
    let list = [account("disk1", { in_pool: true, stored: 5 * GB, quota: 50 * GB })];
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
    const card = await screen.findByRole("article", { name: "disk1" });
    expect(within(card).getByText("In pool")).toBeInTheDocument();
    expect(within(card).getByText("60.0 GB")).toBeInTheDocument();
    expect(within(card).getByText("40.0 GB of 100 GB used")).toBeInTheDocument();
    expect(within(card).getByText("5.00 GB")).toBeInTheDocument(); // pool data
    expect(within(card).getByText("50.0 GB")).toBeInTheDocument(); // the pool may store
    expect(within(card).getByRole("meter")).toHaveAccessibleName("40.0 GB of 100 GB used");
    expect(screen.getByText(/Account “g1” was added/)).toBeInTheDocument();

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Add account" }));
    await user.click(screen.getByRole("button", { name: /Local or mounted folder/ }));
    const dialog = screen.getByRole("dialog", { name: "Add Local or mounted folder" });
    await user.type(within(dialog).getByLabelText(/Account name/), "disk2");
    await user.type(within(dialog).getByLabelText(/Folder path/), "/mnt/disk2");
    await user.click(within(dialog).getByRole("button", { name: "Test connection" }));
    expect(await within(dialog).findByText(/1.00 GB free of 2.00 GB/)).toBeInTheDocument();
    expect(within(dialog).getByText(/already holds a TritonDrive pool/)).toBeInTheDocument();
    // A folder reports its size: all its free space, unless a size is set.
    expect(within(dialog).getByRole("radio", { name: /All the space the account has free/ })).toBeChecked();
    expect(within(dialog).queryByLabelText(/Most the pool may store here/)).not.toBeInTheDocument();
    await user.click(within(dialog).getByRole("radio", { name: /Up to a size/ }));
    await user.type(within(dialog).getByLabelText(/Most the pool may store here/), "lots");
    await user.click(within(dialog).getByRole("button", { name: "Add account" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("as a size");
    await user.clear(within(dialog).getByLabelText(/Most the pool may store here/));
    await user.type(within(dialog).getByLabelText(/Most the pool may store here/), "1 GB");
    await user.click(within(dialog).getByRole("button", { name: "Add account" }));
    expect(await screen.findByRole("article", { name: "disk2" })).toHaveTextContent("Not in pool");
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    expect(calls.find((c) => c.method === "POST" && c.path === "/api/accounts")?.body).toEqual({
      name: "disk2", provider: "folder", settings: { path: "/mnt/disk2" }, quota: GB,
    });
  });

  it("fills secret and switch settings, and goes back to the provider list", async () => {
    const calls = fakeServer({ "GET /api/accounts": [], "GET /api/providers": [folder, s3], "POST /api/accounts/test": apiError(502, "bucket not found", "unavailable") });
    render(<Accounts query={new URLSearchParams()} />);
    expect(await screen.findByText("Add your first cloud account")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getAllByRole("button", { name: "Add account" })[0]);
    await user.click(screen.getByRole("button", { name: /S3-compatible storage/ }));
    await user.click(screen.getByRole("button", { name: "Back" }));
    await user.click(screen.getByRole("button", { name: /S3-compatible storage/ }));
    await user.type(screen.getByLabelText(/Endpoint/), "s3.example.com");
    const secret = screen.getByLabelText(/Secret access key/);
    expect(secret).toHaveAttribute("type", "password");
    await user.type(secret, "s3cr3t");
    await user.click(screen.getByRole("checkbox", { name: /Path-style requests/ }));
    await user.click(screen.getByRole("button", { name: "Test connection" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("bucket not found");
    expect(calls.find((c) => c.path === "/api/accounts/test")?.body).toEqual({
      provider: "s3", settings: { endpoint: "s3.example.com", secret_key: "s3cr3t", path_style: "true" },
    });
  });

  it("sends Google accounts to sign in", async () => {
    const assign = vi.fn();
    vi.spyOn(window, "location", "get").mockReturnValue({ ...window.location, assign } as Location);
    fakeServer({ "GET /api/accounts": [], "GET /api/providers": [google], "POST /api/accounts/google": { url: "https://accounts.google.com/o?x" } });
    render(<Accounts query={new URLSearchParams("error=Google+said+no")} />);
    expect(await screen.findByRole("alert")).toHaveTextContent("Google said no");
    const user = userEvent.setup();
    await user.click(screen.getAllByRole("button", { name: "Add account" })[0]);
    await user.click(screen.getByRole("button", { name: /Google Drive/ }));
    await user.type(screen.getByLabelText(/Account name/), "gdrive-alex");
    expect(screen.getByRole("radio", { name: /All the space the account has free/ })).toHaveAccessibleName(/Google Workspace/);
    await user.click(screen.getByRole("button", { name: "Sign in with Google" }));
    await waitFor(() => expect(assign).toHaveBeenCalledWith("https://accounts.google.com/o?x"));
  });

  it("sends OneDrive accounts to sign in with Microsoft (ADR-0053)", async () => {
    const assign = vi.fn();
    vi.spyOn(window, "location", "get").mockReturnValue({ ...window.location, assign } as Location);
    const calls = fakeServer({
      "GET /api/accounts": [],
      "GET /api/providers": [google, onedrive],
      "POST /api/accounts/microsoft": { url: "https://login.microsoftonline.com/consumers/oauth2/v2.0/authorize?x" },
    });
    render(<Accounts query={new URLSearchParams()} />);
    const user = userEvent.setup();
    await user.click((await screen.findAllByRole("button", { name: "Add account" }))[0]);
    await user.click(screen.getByRole("button", { name: /OneDrive/ }));
    expect(screen.getByLabelText(/Account name/)).toHaveAttribute("placeholder", "onedrive-alex");
    await user.type(screen.getByLabelText(/Account name/), "onedrive-alex");
    expect(screen.getByRole("radio", { name: /All the space the account has free/ })).toHaveAccessibleName(/Outlook\.com mail uses the same space/);
    expect(screen.getByText(/You'll be sent to Microsoft to sign in/)).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Sign in with Microsoft" }));
    await waitFor(() => expect(assign).toHaveBeenCalledWith("https://login.microsoftonline.com/consumers/oauth2/v2.0/authorize?x"));
    expect(calls.find((c) => c.path === "/api/accounts/microsoft")?.body).toEqual({ name: "onedrive-alex", quota: 0 });
    expect(calls.some((c) => c.path === "/api/accounts/google")).toBe(false);
  });

  it("adds an S3 account only with a size", async () => {
    let list: Account[] = [];
    const calls = fakeServer({
      "GET /api/accounts": () => list,
      "GET /api/providers": [s3],
      "POST /api/accounts": (body: unknown) => {
        const b = body as { name: string; quota: number };
        list = [account(b.name, { provider: "s3", total: 0, used: 0, free: -1, quota: b.quota })];
        return list[0];
      },
    });
    render(<Accounts query={new URLSearchParams()} />);
    const user = userEvent.setup();
    await user.click((await screen.findAllByRole("button", { name: "Add account" }))[0]);
    await user.click(screen.getByRole("button", { name: /S3-compatible storage/ }));
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).queryByRole("radio")).not.toBeInTheDocument(); // no "all it has free"
    expect(within(dialog).getByText(/S3-compatible storage reports no size/)).toBeInTheDocument();
    const size = within(dialog).getByLabelText(/Most the pool may store here/);
    expect(size).toBeRequired();
    await user.type(within(dialog).getByLabelText(/Account name/), "r2");
    await user.type(within(dialog).getByLabelText(/Endpoint/), "r2.example.com");
    await user.type(within(dialog).getByLabelText(/Secret access key/), "s3cr3t");
    fireEvent.submit(size.closest("form") as HTMLFormElement); // past the browser's own check of the field
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("as a size");
    expect(calls.some((c) => c.method === "POST" && c.path === "/api/accounts")).toBe(false);
    await user.type(size, "500 GB");
    await user.click(within(dialog).getByRole("button", { name: "Add account" }));
    const card = await screen.findByRole("article", { name: "r2" });
    expect(within(card).getByText("500 GB")).toBeInTheDocument(); // the pool may store
    expect(calls.find((c) => c.method === "POST" && c.path === "/api/accounts")?.body).toMatchObject({ name: "r2", provider: "s3", quota: 500 * GB });
  });

  it("asks for the size of a Google account that reports no limit, once signed in", async () => {
    let list = [account("g1", { provider: "gdrive", domain: "google/g1@example.com", total: 0, used: GB, free: -1, needs_size: true })];
    const calls = fakeServer({
      "GET /api/accounts": () => list,
      "GET /api/providers": [google],
      "PATCH /api/accounts/g1": (body: unknown) => {
        list = [account("g1", { provider: "gdrive", total: 0, used: GB, free: -1, quota: (body as { quota: number }).quota })];
      },
    });
    render(<Accounts query={new URLSearchParams("added=g1")} />);
    const dialog = await screen.findByRole("dialog", { name: "Limits for g1" });
    expect(within(dialog).queryByRole("radio")).not.toBeInTheDocument();
    expect(within(dialog).getByText(/Google reports no storage limit for this account, so set/)).toBeInTheDocument();
    const user = userEvent.setup();
    fireEvent.submit(within(dialog).getByLabelText(/Most the pool may store here/).closest("form") as HTMLFormElement);
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("as a size");
    await user.type(within(dialog).getByLabelText(/Most the pool may store here/), "1 TB");
    await user.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(calls.find((c) => c.method === "PATCH")?.body).toEqual({ quota: 1024 ** 4, daily_upload: 0, daily_download: 0 });
    const card = await screen.findByRole("article", { name: "g1" });
    await waitFor(() => expect(within(card).queryByText(/Set the most the pool may store here/)).not.toBeInTheDocument());
    expect(within(card).getByText("1.00 TB")).toBeInTheDocument();
  });

  it("warns about an account with no size, and sets one from its card", async () => {
    fakeServer({
      "GET /api/accounts": [account("g1", { provider: "gdrive", total: 0, free: -1, needs_size: true })],
      "GET /api/providers": [google],
    });
    render(<Accounts query={new URLSearchParams()} />);
    const card = await screen.findByRole("article", { name: "g1" });
    expect(within(card).getByText("Not set")).toBeInTheDocument();
    expect(within(card).getByText(/Google reports no storage limit for this account. Set the most the pool may store here before adding it to the pool/)).toBeInTheDocument();
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument(); // not just added: no dialog on its own
    await userEvent.setup().click(within(card).getByRole("button", { name: "Set a size" }));
    expect(screen.getByRole("dialog", { name: "Limits for g1" })).toBeInTheDocument();
  });

  it("goes back from a size to all the free space of an account that reports one", async () => {
    const calls = fakeServer({
      "GET /api/accounts": [account("disk1", { quota: 50 * GB })],
      "GET /api/providers": [folder],
      "PATCH /api/accounts/disk1": undefined,
    });
    render(<Accounts query={new URLSearchParams()} />);
    await screen.findByRole("article", { name: "disk1" });
    const user = userEvent.setup();
    await pick(user, "Actions for disk1", "Limits");
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getByRole("radio", { name: /Up to a size/ })).toBeChecked();
    expect(within(dialog).getByLabelText(/Most the pool may store here/)).toHaveValue("50.0 GB");
    expect(within(dialog).getByRole("radio", { name: /All the space/ })).toHaveAccessibleName(/reports 100 GB, 60.0 GB free/);
    await user.click(within(dialog).getByRole("radio", { name: /All the space/ }));
    await user.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls.find((c) => c.method === "PATCH")?.body).toEqual({ quota: 0, daily_upload: 0, daily_download: 0 }));
  });

  it("refreshes, limits and removes accounts from the actions menu", async () => {
    const calls = fakeServer({
      "GET /api/accounts": [account("disk1", { error: "unreachable", checked: "2026-11-26T10:00:00Z", total: 0, free: -1 })],
      "GET /api/providers": [folder],
      "POST /api/accounts/disk1/refresh": account("disk1", { used: 50 * GB }),
      "PATCH /api/accounts/disk1": undefined,
      "DELETE /api/accounts/disk1": undefined,
    });
    render(<Accounts query={new URLSearchParams()} />);
    expect(await screen.findByText(/Last check failed: unreachable/)).toBeInTheDocument();
    expect(screen.getByText("No limit")).toBeInTheDocument(); // the provider reports no capacity
    const user = userEvent.setup();
    await pick(user, "Actions for disk1", "Refresh");
    expect(await screen.findByText("50.0 GB of 100 GB used")).toBeInTheDocument();
    expect(screen.queryByText(/Last check failed/)).not.toBeInTheDocument();
    await pick(user, "Actions for disk1", "Limits");
    await user.click(screen.getByRole("radio", { name: /Up to a size/ }));
    await user.type(screen.getByLabelText(/Most the pool may store here/), "10 GB");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls.some((c) => c.method === "PATCH")).toBe(true));
    expect(calls.find((c) => c.method === "PATCH")?.body).toEqual({ quota: 10 * GB, daily_upload: 0, daily_download: 0 });
    await pick(user, "Actions for disk1", "Remove account");
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Remove account" }));
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE")).toBe(true));
  });

  it("offers no removal for pool members", async () => {
    fakeServer({ "GET /api/accounts": [account("disk1", { in_pool: true, draining: true }), account("disk2", { in_pool: true, healthy: false })], "GET /api/providers": [folder] });
    render(<Accounts query={new URLSearchParams()} />);
    expect(await screen.findByText("Draining")).toBeInTheDocument();
    expect(screen.getByText("Unreachable")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Actions for disk1" }));
    expect(within(screen.getByRole("menu")).queryByRole("menuitem", { name: "Remove account" })).not.toBeInTheDocument();
  });

  it("says what is wrong with a pool member: credentials refused, not answering, full (ADR-0041)", async () => {
    const since = new Date(Date.now() - 5 * 60_000).toISOString();
    fakeServer({
      "GET /api/accounts": [
        account("drive-1", { provider: "gdrive", in_pool: true, healthy: false, problem: { kind: "refused", since, message: "Google refused the account's credentials" } }),
        account("s3-1", { provider: "s3", in_pool: true, healthy: false, problem: { kind: "refused", since, message: "InvalidAccessKeyId" } }),
        account("s3-2", { provider: "s3", in_pool: true, healthy: false, problem: { kind: "unreachable", since, message: "no answer within 20s" } }),
        account("disk1", { in_pool: true, full: true }),
        account("disk2", { full: true }), // not in the pool: nothing to say
      ],
      "GET /api/providers": [google, folder, s3],
    });
    render(<Accounts query={new URLSearchParams()} />);
    const drive = await screen.findByRole("article", { name: "drive-1" });
    expect(within(drive).getByText("Sign-in refused")).toBeInTheDocument();
    expect(within(drive).getByText(/Google refuses this account's sign-in \(first refused 5 min ago\): Google refused the account's credentials\. New data goes to the other accounts/)).toBeInTheDocument();
    const key = screen.getByRole("article", { name: "s3-1" });
    expect(within(key).getByText("Key refused")).toBeInTheDocument();
    expect(within(key).getByText(/refuses this account's key .*InvalidAccessKeyId.*give TritonDrive the new one/)).toBeInTheDocument();
    const hung = screen.getByRole("article", { name: "s3-2" });
    expect(within(hung).getByText("Unreachable")).toBeInTheDocument();
    expect(within(hung).getByText(/Not answering \(first failed 5 min ago\): no answer within 20s\. New data goes to the other accounts, if there are enough of them, and reads use the other copies/)).toBeInTheDocument();
    const full = screen.getByRole("article", { name: "disk1" });
    expect(within(full).getByText("Full")).toBeInTheDocument();
    expect(within(full).getByText(/the provider refused a write for lack of space/)).toBeInTheDocument();
    const outside = screen.getByRole("article", { name: "disk2" });
    expect(within(outside).getByText("Not in pool")).toBeInTheDocument();
    expect(within(outside).queryByText(/lack of space/)).not.toBeInTheDocument();
  });

  it("signs a refused Drive account in again from its card, and says so on its return (ADR-0042)", async () => {
    const assign = vi.fn();
    vi.spyOn(window, "location", "get").mockReturnValue({ ...window.location, assign } as Location);
    const since = new Date(Date.now() - 5 * 60_000).toISOString();
    const calls = fakeServer({
      "GET /api/accounts": [
        account("drive-1", { provider: "gdrive", domain: "google/one@example.com", in_pool: true, healthy: false, problem: { kind: "refused", since, message: "invalid_grant" } }),
        account("disk1", { in_pool: true }),
      ],
      "GET /api/providers": [google, folder],
      "POST /api/accounts/drive-1/google": { url: "https://accounts.google.com/o?login_hint=one%40example.com" },
    });
    render(<Accounts query={new URLSearchParams()} />);
    const drive = await screen.findByRole("article", { name: "drive-1" });
    expect(within(drive).getByText(/Sign in again as the same Google account/)).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(within(drive).getByRole("button", { name: "Sign in again" }));
    await waitFor(() => expect(assign).toHaveBeenCalledWith("https://accounts.google.com/o?login_hint=one%40example.com"));
    expect(calls.some((c) => c.method === "POST" && c.path === "/api/accounts/drive-1/google")).toBe(true);
    // From the menu too, and only for Drive accounts.
    await pick(user, "Actions for drive-1", "Sign in again");
    await waitFor(() => expect(assign).toHaveBeenCalledTimes(2));
    await user.click(screen.getByRole("button", { name: "Actions for disk1" }));
    expect(within(screen.getByRole("menu")).queryByRole("menuitem", { name: /Sign in again|Change/ })).not.toBeInTheDocument();
  });

  it("signs a refused OneDrive account in again, and sends an expired app secret to Settings (ADR-0053)", async () => {
    const assign = vi.fn();
    vi.spyOn(window, "location", "get").mockReturnValue({ ...window.location, assign } as Location);
    const since = new Date(Date.now() - 5 * 60_000).toISOString();
    const calls = fakeServer({
      "GET /api/accounts": [
        account("od-1", {
          provider: "onedrive", domain: "microsoft/one@outlook.com", in_pool: true, healthy: false,
          problem: { kind: "refused", since, message: "Microsoft refused the account's sign-in: invalid_grant" },
        }),
        account("od-2", {
          provider: "onedrive", domain: "microsoft/two@outlook.com", in_pool: true, healthy: false,
          problem: { kind: "refused", since, message: "Microsoft refuses the app's client secret: invalid_client" },
        }),
        account("od-3", { provider: "onedrive", domain: "microsoft/three@outlook.com", in_pool: true, bin: 3 * GB }),
      ],
      "GET /api/providers": [onedrive],
      "POST /api/accounts/od-1/microsoft": { url: "https://login.microsoftonline.com/consumers/oauth2/v2.0/authorize?login_hint=one" },
    });
    render(<Accounts query={new URLSearchParams()} />);
    const one = await screen.findByRole("article", { name: "od-1" });
    expect(within(one).getByText("Sign-in refused")).toBeInTheDocument();
    expect(within(one).getByText(/Microsoft refuses this account's sign-in \(first refused 5 min ago\).*Sign in again as the same Microsoft account/)).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(within(one).getByRole("button", { name: "Sign in again" }));
    await waitFor(() => expect(assign).toHaveBeenCalledWith("https://login.microsoftonline.com/consumers/oauth2/v2.0/authorize?login_hint=one"));
    expect(calls.some((c) => c.method === "POST" && c.path === "/api/accounts/od-1/microsoft")).toBe(true);

    // A refused app secret is mended in Settings, not by signing in again.
    const two = screen.getByRole("article", { name: "od-2" });
    expect(within(two).getByText("App secret refused")).toBeInTheDocument();
    expect(within(two).getByText(/Microsoft refuses the app's client secret \(first refused 5 min ago\): it has expired, or was replaced\..*Settings, under OneDrive sign-in\. The account needs no new sign-in\./)).toBeInTheDocument();
    expect(within(two).queryByRole("button", { name: "Sign in again" })).not.toBeInTheDocument();
    await user.click(within(two).getByRole("button", { name: "Open Settings" }));
    expect(window.location.hash).toBe("#/settings");
    window.location.hash = "";

    // The recycle bin's part of the used space is shown.
    const three = screen.getByRole("article", { name: "od-3" });
    expect(within(three).getByText("3.00 GB of the used space is in the recycle bin. Microsoft empties it after 30 days.")).toBeInTheDocument();
    expect(within(one).queryByText(/recycle bin/)).not.toBeInTheDocument();
  });

  it("says a Drive account is signed in again once Google sends the browser back", async () => {
    fakeServer({ "GET /api/accounts": [account("drive-1", { provider: "gdrive", in_pool: true })], "GET /api/providers": [google] });
    render(<Accounts query={new URLSearchParams("signed_in=drive-1")} />);
    expect(await screen.findByText(/“drive-1” is signed in again/)).toBeInTheDocument();
  });

  it("gives an S3 account a new key, checked before it is saved (ADR-0042)", async () => {
    const s3keys: Provider = {
      ...s3,
      fields: [
        { key: "endpoint", label: "Endpoint", kind: "text", required: true },
        { key: "access_key", label: "Access key ID", kind: "text", required: true, credential: true },
        { key: "secret_key", label: "Secret access key", kind: "secret", required: true, credential: true },
      ],
    };
    const since = new Date(Date.now() - 5 * 60_000).toISOString();
    const refused = account("s3-1", {
      provider: "s3", domain: "s3/s3.example.com/b", in_pool: true, healthy: false, details: { endpoint: "s3.example.com", access_key: "OLDKEY" },
      problem: { kind: "refused", since, message: "InvalidAccessKeyId" },
    });
    let list = [refused];
    let tries = 0;
    const calls = fakeServer({
      "GET /api/accounts": () => list,
      "GET /api/providers": [s3keys],
      "PUT /api/accounts/s3-1/credentials": () => {
        if (++tries === 1) return apiError(400, "these settings name other storage", "invalid");
        list = [account("s3-1", { provider: "s3", domain: "s3/s3.example.com/b", in_pool: true, details: { endpoint: "s3.example.com", access_key: "NEWKEY" } })];
        return list[0];
      },
    });
    render(<Accounts query={new URLSearchParams()} />);
    const card = await screen.findByRole("article", { name: "s3-1" });
    const user = userEvent.setup();
    await user.click(within(card).getByRole("button", { name: "Change key" }));
    const dialog = screen.getByRole("dialog", { name: "New key for s3-1" });
    expect(within(dialog).queryByLabelText(/Endpoint/)).not.toBeInTheDocument(); // only the key
    const id = within(dialog).getByLabelText(/Access key ID/);
    expect(id).toHaveValue("OLDKEY");
    await user.clear(id);
    await user.type(id, "NEWKEY");
    await user.type(within(dialog).getByLabelText(/Secret access key/), "s3cr3t");
    await user.click(within(dialog).getByRole("button", { name: "Save" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("other storage");
    await user.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(calls.filter((c) => c.method === "PUT").map((c) => c.body)).toEqual([
      { settings: { access_key: "NEWKEY", secret_key: "s3cr3t" } },
      { settings: { access_key: "NEWKEY", secret_key: "s3cr3t" } },
    ]);
    await waitFor(() => expect(within(screen.getByRole("article", { name: "s3-1" })).queryByText("Key refused")).not.toBeInTheDocument());
  });
});

describe("Pool", () => {
  it("creates a pool from chosen accounts and finds existing pools", async () => {
    let exists = false;
    const calls = fakeServer({
      "GET /api/pool": () => (exists ? { exists: true, name: "home", id: "p1", health: "healthy", accounts: [], blocks: 0, logical_bytes: 0, stored_bytes: 0, degraded_blocks: 0, repair_queue: 0 } : { exists: false }),
      "GET /api/accounts": [account("a"), account("b"), account("c")],
      "GET /api/profiles": [profile("single", 1, true)],
      "POST /api/pool": () => {
        exists = true;
        return {};
      },
      "POST /api/pool/scan": [{ id: "old", name: "family", created: "", updated: "", accounts: ["a", "b"], keys: "slots", unlock: ["recovery"] }],
      "POST /api/pool/import": { name: "family", id: "old", volumes: 2, shares: 1, users: 3, orphans_deleted: 0, changes: { batches: 3, through: "2026-12-14T12:00:00Z" } },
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
    await user.type(screen.getByLabelText("Recovery key"), " TDRK1-ABCD ");
    await user.click(screen.getByRole("button", { name: "Import" }));
    expect(await screen.findByText(/2 volumes, 1 shares and 3 users restored\. Changes made after the last snapshot came back too/)).toBeInTheDocument();
    expect(calls.find((c) => c.path === "/api/pool/import")?.body).toEqual({ pool_id: "old", accounts: ["a", "b"], secret: "TDRK1-ABCD" });
    await user.click(screen.getByRole("button", { name: "Create pool" }));
    await waitFor(() => expect(onChange).toHaveBeenCalled());
    expect(calls.find((c) => c.path === "/api/pool" && c.method === "POST")?.body).toEqual({ name: "home", accounts: ["a", "b"] });
  });

  it("keeps accounts with no size out of a new pool and points to their limits", async () => {
    fakeServer({
      "GET /api/pool": { exists: false },
      "GET /api/accounts": [account("a"), account("s3", { provider: "s3", total: 0, free: -1, quota: 500 * GB }), account("g", { provider: "gdrive", total: 0, free: -1, needs_size: true })],
      "GET /api/profiles": [profile("single", 1, true)],
    });
    render(<Pool onChange={() => {}} />);
    expect(await screen.findByText("Create a new pool")).toBeInTheDocument();
    expect(screen.getByRole("checkbox", { name: /^a/ })).toBeChecked();
    expect(screen.getByRole("checkbox", { name: /^s3.*up to 500 GB/ })).toBeChecked();
    const g = screen.getByRole("checkbox", { name: /^g.*Reports no size: set one under Cloud accounts first/ });
    expect(g).not.toBeChecked();
    expect(g).toBeDisabled();
    expect(screen.getByText(/With 2 accounts volumes can use mirroring/)).toBeInTheDocument();
  });

  it("sends an account with no size to its limits instead of adding it to the pool", async () => {
    fakeServer({
      "GET /api/pool": { exists: true, name: "home", id: "p1", health: "healthy", accounts: [account("a", { in_pool: true })], blocks: 0, logical_bytes: 0, stored_bytes: 0, degraded_blocks: 0, repair_queue: 0 },
      "GET /api/accounts": [account("a", { in_pool: true }), account("g", { provider: "gdrive", total: 0, free: -1, needs_size: true })],
      "GET /api/profiles": [profile("single", 1, true)],
    });
    render(<Pool onChange={() => {}} />);
    expect(await screen.findByRole("link", { name: "g: set its size first" })).toHaveAttribute("href", "#/accounts");
    expect(screen.queryByRole("button", { name: "Add g to the pool" })).not.toBeInTheDocument();
  });

  it("renames the pool, and says why when it can't", async () => {
    let name = "home";
    let answered = false;
    const calls = fakeServer({
      "GET /api/pool": () => ({ exists: true, name, id: "p1", health: "healthy", accounts: [account("a", { in_pool: true })], blocks: 0, logical_bytes: 0, stored_bytes: 0, degraded_blocks: 0, repair_queue: 0 }),
      "GET /api/accounts": [account("a", { in_pool: true })],
      "GET /api/profiles": [profile("single", 1, true)],
      "PATCH /api/pool": (body: { name: string }) => {
        if (!answered) {
          answered = true;
          return apiError(502, "provider unavailable: too few of the pool's accounts answered, so it keeps the name home. Check the accounts, then try again", "unavailable");
        }
        name = body.name;
        return undefined;
      },
    });
    const onChange = vi.fn();
    render(<Pool onChange={onChange} />);
    expect(await screen.findByText(/“home”/)).toBeInTheDocument();
    const user = userEvent.setup();
    await pick(user, "More pool actions", "Rename");
    const dialog = screen.getByRole("dialog", { name: "Rename the storage pool" });
    expect(within(dialog).getByText(/Shares, their addresses and S3 buckets keep their own names/)).toBeInTheDocument();
    const field = within(dialog).getByLabelText(/New name/);
    expect(field).toHaveValue("home");
    expect(within(dialog).getByRole("button", { name: "Rename" })).toBeDisabled();
    await user.clear(field);
    expect(within(dialog).getByRole("button", { name: "Rename" })).toBeDisabled();
    await user.type(field, " abyss ");
    await user.click(within(dialog).getByRole("button", { name: "Rename" }));
    expect(await within(dialog).findByText(/too few of the pool's accounts answered/)).toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: "Rename" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(calls.filter((c) => c.method === "PATCH").map((c) => c.body)).toEqual([{ name: "abyss" }, { name: "abyss" }]);
    expect(await screen.findByText(/“abyss”/)).toBeInTheDocument();
    expect(onChange).toHaveBeenCalled();
  });

  it("shows a running pool, its work and profiles, and manages accounts", async () => {
    const calls = fakeServer({
      "GET /api/pool": {
        exists: true, name: "home", id: "p1", health: "degraded", created: "2026-11-26T10:00:00Z",
        accounts: [account("a", { in_pool: true, shards: 3, stored: GB }), account("b", { in_pool: true, draining: true, shards: 0 })],
        blocks: 3, logical_bytes: GB, stored_bytes: 2 * GB, degraded_blocks: 2, repair_queue: 2,
        jobs: [
          { name: "scrub:deep", running: false, started: "2026-11-26T10:00:00Z", finished: "2026-11-26T10:01:00Z", error: "boom" },
          { name: "drain:b", running: true, started: "2026-11-26T10:00:00Z" },
        ],
      },
      "GET /api/accounts": [account("a", { in_pool: true }), account("b", { in_pool: true, draining: true }), account("c")],
      "GET /api/profiles": [profile("single", 1, true), { ...profile("mirror", 2, true), free_data: 3.39 * 1024 ** 4 }, profile("parity", 3, false)],
      "POST /api/pool/accounts/a/drain": undefined,
      "POST /api/pool/accounts": undefined,
      "POST /api/pool/snapshot": undefined,
      "POST /api/pool/scrub": undefined,
      "DELETE /api/pool/accounts/b": undefined,
    });
    render(<Pool onChange={() => {}} />);
    expect(await screen.findByRole("heading", { level: 1, name: "Storage pool" })).toBeInTheDocument();
    expect(screen.getByText(/“home”/)).toBeInTheDocument();
    expect(screen.getByText("Repairing")).toBeInTheDocument();
    expect(screen.getByText(/2 blocks are missing a copy; 2 queued for repair/)).toBeInTheDocument();
    expect(screen.getByText("2.00× the data")).toBeInTheDocument();
    expect(screen.getByText(/failed: boom/)).toBeInTheDocument();
    expect(screen.getByText("Draining b")).toBeInTheDocument();
    expect(screen.getByText("Needs 3 accounts")).toBeInTheDocument();
    expect(screen.getByText("Room for any amount of data")).toBeInTheDocument(); // single: no known limit
    expect(screen.getByText("Room for 3.39 TB of data")).toBeInTheDocument(); // units stay upper case
    expect(screen.getByText("Drained")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Drain" }));
    await user.click(screen.getByRole("button", { name: "Add c to the pool" }));
    await user.click(screen.getByRole("button", { name: "Snapshot now" }));
    await user.click(screen.getByRole("button", { name: "Check" }));
    await pick(user, "More pool actions", "Deep check (reads everything)");
    await user.click(screen.getByRole("button", { name: "Remove" }));
    await user.click(screen.getByRole("button", { name: "Remove from pool" }));
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE")).toBe(true));
    expect(calls.find((c) => c.path === "/api/pool/accounts" && c.method === "POST")?.body).toEqual({ account: "c" });
    expect(calls.find((c) => c.path === "/api/pool/accounts/a/drain")?.body).toEqual({ draining: true });
    expect(calls.filter((c) => c.path === "/api/pool/scrub").map((c) => c.body)).toEqual([{ deep: false }, { deep: true }]);
  });

  it("says which volumes can't take new files while too few accounts take uploads (ADR-0065)", async () => {
    fakeServer({
      "GET /api/pool": {
        exists: true, name: "home", id: "p1", health: "attention",
        accounts: [account("a", { in_pool: true }), account("b", { in_pool: true }), account("c", { in_pool: true, rest: { reason: "daily-limit", until: "2026-12-15T00:00:00Z" } })],
        blocks: 3, logical_bytes: GB, stored_bytes: 2 * GB, degraded_blocks: 0, repair_queue: 0,
        blocked: [{ profile: "parity", label: "Parity", needs: 3, taking: 2, volumes: ["files", "photos"] }],
      },
      "GET /api/accounts": [account("a", { in_pool: true }), account("b", { in_pool: true }), account("c", { in_pool: true })],
      "GET /api/profiles": [profile("parity", 3, true)],
    });
    render(<Pool onChange={() => {}} />);
    expect(await screen.findByText("New files can't be saved to volumes files, photos.")).toBeInTheDocument();
    expect(screen.getByText(/Parity needs 3 accounts that take uploads, and 2 do now\. Copies to them fail until another account takes uploads again\./)).toBeInTheDocument();
    expect(screen.getByText("Too few accounts take uploads for some volumes")).toBeInTheDocument();
  });

  it("lists the files lost blocks leave unreadable (ADR-0040)", async () => {
    const calls = fakeServer({
      "GET /api/pool": {
        exists: true, name: "home", id: "p1", health: "lost", accounts: [account("a", { in_pool: true })],
        blocks: 9, logical_bytes: GB, stored_bytes: 2 * GB, degraded_blocks: 3, lost_blocks: 2, repair_queue: 0,
      },
      "GET /api/pool/lost": [
        { volume: "media", path: "/films/a.mkv" },
        { volume: "media", path: "/b.bin" },
      ],
      "GET /api/accounts": [account("a", { in_pool: true })],
      "GET /api/profiles": [],
    });
    render(<Pool onChange={() => {}} />);
    expect(await screen.findByText("2 blocks lost: the files using them can't be read")).toBeInTheDocument();
    expect(screen.getByText("Files lost")).toBeInTheDocument();
    const table = await screen.findByRole("table", { name: "Files that can't be read" });
    expect(within(table).getByRole("link", { name: "/films/a.mkv" })).toHaveAttribute("href", "#/files/media?path=%2Ffilms");
    expect(within(table).getByRole("link", { name: "/b.bin" })).toHaveAttribute("href", "#/files/media?path=%2F");
    expect(screen.getByText("2 files use the 2 lost blocks, as the volumes are now.")).toBeInTheDocument();
    expect(calls.filter((c) => c.path === "/api/pool/lost")).toHaveLength(1);
  });

  it("asks for no file list while nothing is lost, and names the accounts needing attention", async () => {
    const calls = fakeServer({
      "GET /api/pool": {
        exists: true, name: "home", id: "p1", health: "attention",
        accounts: [account("a", { in_pool: true }), account("s3-1", { provider: "s3", in_pool: true, full: true })],
        blocks: 1, logical_bytes: GB, stored_bytes: 2 * GB, degraded_blocks: 0, lost_blocks: 0, repair_queue: 0,
      },
      "GET /api/accounts": [account("a", { in_pool: true }), account("s3-1", { provider: "s3", in_pool: true, full: true })],
      "GET /api/profiles": [],
    });
    render(<Pool onChange={() => {}} />);
    expect(await screen.findByText("An account needs attention: s3-1 (full)")).toBeInTheDocument();
    expect(screen.getByText("Needs attention")).toBeInTheDocument();
    const row = screen.getByRole("row", { name: /s3-1/ });
    expect(within(row).getByText("Full")).toBeInTheDocument();
    expect(screen.queryByRole("table", { name: "Files that can't be read" })).not.toBeInTheDocument();
    expect(calls.some((c) => c.path === "/api/pool/lost")).toBe(false);
  });

  it("points to accounts when there are none", async () => {
    fakeServer({ "GET /api/pool": { exists: false }, "GET /api/accounts": [], "GET /api/profiles": [] });
    render(<Pool onChange={() => {}} />);
    expect(await screen.findByRole("link", { name: /Add your accounts/ })).toHaveAttribute("href", "#/accounts");
  });
});

describe("Volumes", () => {
  it("creates a volume with an available profile and deletes one", async () => {
    let vols = [{ name: "media", profile: "mirror", quota: 10 * GB, used: GB, free: 9 * GB, created: "" }];
    const calls = fakeServer({
      "GET /api/volumes": () => vols,
      "GET /api/profiles": [profile("single", 1, true), profile("mirror", 2, true), profile("parity", 3, false)],
      "GET /api/pool": { exists: true },
      "POST /api/volumes": (b: unknown) => {
        vols = [...vols, { ...(b as (typeof vols)[0]), used: 0, free: -1, created: "" }];
        return vols[1];
      },
      "DELETE /api/volumes/media": undefined,
    });
    render(<Volumes />);
    const card = await screen.findByRole("article", { name: "media" });
    expect(within(card).getByText("1.00 GB")).toBeInTheDocument();
    expect(within(card).getByText("of 10.0 GB limit")).toBeInTheDocument();
    expect(within(card).getByText(/Survives 1 account loss/)).toBeInTheDocument();
    expect(within(card).getByRole("link", { name: "Browse" })).toHaveAttribute("href", "#/files/media");
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Create volume" }));
    const dialog = screen.getByRole("dialog", { name: "Create a volume" });
    expect(within(dialog).getByRole("radio", { name: /Parity/ })).toBeDisabled();
    expect(within(dialog).getByRole("radio", { name: /Mirror/ })).toBeChecked();
    await user.click(within(dialog).getByRole("radio", { name: /Single/ }));
    await user.click(within(dialog).getByRole("radio", { name: /Mirror/ }));
    await user.type(within(dialog).getByLabelText(/^Name/), "photos");
    await user.type(within(dialog).getByLabelText(/Size limit/), "1 TB");
    await user.click(within(dialog).getByRole("button", { name: "Create volume" }));
    await screen.findByRole("article", { name: "photos" });
    expect(calls.find((c) => c.method === "POST")?.body).toEqual({ name: "photos", profile: "mirror", quota: 1024 ** 4 });

    await pick(user, "Actions for media", "Delete volume");
    await user.click(screen.getByRole("button", { name: /Delete volume and all its files/ }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Type the volume's name");
    await user.type(screen.getByLabelText(/Type the volume's name/), "media");
    await user.click(screen.getByRole("button", { name: /Delete volume and all its files/ }));
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE")).toBe(true));
  });

  it("sets a size limit", async () => {
    const calls = fakeServer({
      "GET /api/volumes": [{ name: "media", profile: "single", quota: 0, used: GB, free: -1, created: "" }],
      "GET /api/profiles": [profile("single", 1, true)],
      "GET /api/pool": { exists: true },
      "PATCH /api/volumes/media": undefined,
    });
    render(<Volumes />);
    await screen.findByText("no size limit");
    const user = userEvent.setup();
    await pick(user, "Actions for media", "Set size limit");
    await user.type(screen.getByLabelText("Size limit"), "big");
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Enter a size");
    await user.clear(screen.getByLabelText("Size limit"));
    await user.type(screen.getByLabelText("Size limit"), "2 GB");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls.find((c) => c.method === "PATCH")?.body).toEqual({ quota: 2 * GB }));
  });

  it("asks for a pool first", async () => {
    fakeServer({ "GET /api/volumes": [], "GET /api/profiles": [], "GET /api/pool": { exists: false } });
    render(<Volumes />);
    expect(await screen.findByRole("link", { name: "Create the pool" })).toHaveAttribute("href", "#/pool");
    expect(screen.getByRole("button", { name: "Create volume" })).toBeDisabled();
  });

  it("creates a private volume, locks and opens it", async () => {
    let vol = { name: "secret", profile: "single", quota: 0, used: 0, free: -1, created: "", private: true, locked: false };
    const calls = fakeServer({
      "GET /api/volumes": () => [vol],
      "GET /api/profiles": [profile("single", 1, true)],
      "GET /api/pool": { exists: true },
      "POST /api/volumes": (b: unknown) => ({ ...(b as object), used: 0, free: -1, created: "", locked: false }),
      "POST /api/volumes/secret/lock": () => (vol = { ...vol, locked: true }),
      "POST /api/volumes/secret/open": (b: unknown) => {
        if ((b as { password: string }).password !== "correct horse") return apiError(403, "wrong password", "denied");
        return (vol = { ...vol, locked: false });
      },
    });
    render(<Volumes />);
    const card = await screen.findByRole("article", { name: "secret" });
    expect(within(card).getByText("Private")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Create volume" }));
    const dialog = screen.getByRole("dialog", { name: "Create a volume" });
    await user.type(within(dialog).getByLabelText(/^Name/), "vault");
    await user.click(within(dialog).getByRole("checkbox", { name: /Private/ }));
    await user.click(within(dialog).getByRole("button", { name: "Create volume" }));
    await waitFor(() => expect(calls.find((c) => c.method === "POST")?.body).toEqual({ name: "vault", profile: "single", quota: 0, private: true }));

    await pick(user, "Actions for secret", "Lock");
    await user.click(screen.getByRole("button", { name: "Lock volume" }));
    await waitFor(() => expect(within(screen.getByRole("article", { name: "secret" })).getByText("Locked")).toBeInTheDocument());
    expect(within(screen.getByRole("article", { name: "secret" })).queryByRole("link", { name: "Browse" })).not.toBeInTheDocument();

    await user.click(within(screen.getByRole("article", { name: "secret" })).getByRole("button", { name: "Open" }));
    const open = screen.getByRole("dialog", { name: "Open secret" });
    await user.type(within(open).getByLabelText(/Your password/), "nope");
    await user.click(within(open).getByRole("button", { name: "Open volume" }));
    expect(await within(open).findByRole("alert")).toHaveTextContent("wrong password");
    await user.clear(within(open).getByLabelText(/Your password/));
    await user.type(within(open).getByLabelText(/Your password/), "correct horse");
    await user.click(within(open).getByRole("button", { name: "Open volume" }));
    await waitFor(() => expect(within(screen.getByRole("article", { name: "secret" })).getByRole("link", { name: "Browse" })).toBeInTheDocument());
    expect(calls.filter((c) => c.path === "/api/volumes/secret/open").map((c) => c.body)).toEqual([{ password: "nope" }, { password: "correct horse" }]);
  });
});

describe("Changing a volume", () => {
  const media = { name: "media", profile: "single", quota: 0, used: GB, free: -1, created: "" };

  it("changes its protection and shows its files moving", async () => {
    let vol: Record<string, unknown> = { ...media };
    const calls = fakeServer({
      "GET /api/volumes": () => [vol],
      "GET /api/profiles": [profile("single", 1, true), { ...profile("mirror", 2, true), free_data: 10 * GB }, profile("parity", 3, false)],
      "GET /api/pool": { exists: true },
      "PATCH /api/volumes/media": () => {
        vol = {
          ...media,
          profile: "mirror",
          moving: { from: "single", to: "mirror", started: "", done: GB / 4, total: GB, paused: "limits", paused_until: "2099-01-02T00:00:00Z" },
        };
      },
    });
    render(<Volumes />);
    await screen.findByRole("article", { name: "media" });
    const user = userEvent.setup();
    await pick(user, "Actions for media", "Change protection");
    const dialog = screen.getByRole("dialog", { name: "Protection for media" });
    expect(within(dialog).getByRole("radio", { name: /Single/ })).toBeChecked();
    expect(within(dialog).getByRole("radio", { name: /Parity/ })).toBeDisabled();
    expect(within(dialog).getByRole("radio", { name: /Mirror.*Survives 1 account loss/ })).toBeInTheDocument();
    expect(within(dialog).getByRole("button", { name: "Change protection" })).toBeDisabled();
    await user.click(within(dialog).getByRole("radio", { name: /Mirror/ }));
    expect(within(dialog).getByText(/needs room for 1.00 GB at Mirror; the pool has room for 10.0 GB/)).toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: "Change protection" }));
    await waitFor(() => expect(calls.find((c) => c.method === "PATCH")?.body).toEqual({ profile: "mirror" }));

    const card = await screen.findByRole("article", { name: "media" });
    await within(card).findByText(/Moving to Mirror: .* of 1.00 GB/);
    expect(within(card).getByRole("progressbar", { name: "Moving to Mirror" })).toHaveAttribute("aria-valuenow", String(GB / 4));
    expect(within(card).getByText(/Paused until .*: the accounts reached today's share of their daily limits/)).toBeInTheDocument();
    // Until the files have moved, they survive what single copies do.
    expect(within(card).getByText(/Survives 0 account losses/)).toBeInTheDocument();

    // Choosing the old protection again is how it stops.
    await pick(user, "Actions for media", "Change protection");
    const again = screen.getByRole("dialog", { name: "Protection for media" });
    expect(within(again).getByText(/To stop, choose Single again/)).toBeInTheDocument();
    await user.click(within(again).getByRole("radio", { name: /Single/ }));
    expect(within(again).getByText(/Files that have moved go back to Single/)).toBeInTheDocument();
    expect(within(again).getByText(/needs room for 256 MB at Single/)).toBeInTheDocument();
  });

  it("refuses a protection without room, and warns of less", async () => {
    fakeServer({
      "GET /api/volumes": [{ ...media, profile: "mirror", used: 5 * GB }],
      "GET /api/profiles": [{ ...profile("single", 1, true), free_data: 2 * GB }, profile("mirror", 2, true)],
      "GET /api/pool": { exists: true },
    });
    render(<Volumes />);
    await screen.findByRole("article", { name: "media" });
    const user = userEvent.setup();
    await pick(user, "Actions for media", "Change protection");
    const dialog = screen.getByRole("dialog", { name: "Protection for media" });
    await user.click(within(dialog).getByRole("radio", { name: /Single/ }));
    expect(within(dialog).getByText("There isn't enough room. Add an account, or give the accounts more room.")).toBeInTheDocument();
    expect(within(dialog).getByText("If an account is lost, files in this volume can be lost.")).toBeInTheDocument();
    expect(within(dialog).getByRole("button", { name: "Change protection" })).toBeDisabled();
  });

  it("renames a volume, but not a locked one", async () => {
    const calls = fakeServer({
      "GET /api/volumes": [media, { ...media, name: "vault", private: true, locked: true }],
      "GET /api/profiles": [profile("single", 1, true)],
      "GET /api/pool": { exists: true },
      "PATCH /api/volumes/media": undefined,
    });
    render(<Volumes />);
    await screen.findByRole("article", { name: "media" });
    const user = userEvent.setup();
    await pick(user, "Actions for vault", "Rename");
    const locked = screen.getByRole("dialog", { name: "Rename vault" });
    expect(within(locked).getByText("It's locked. Open it first, then rename it.")).toBeInTheDocument();
    expect(within(locked).getByRole("button", { name: "Rename" })).toBeDisabled();
    await user.click(within(locked).getByRole("button", { name: "Cancel" }));

    await pick(user, "Actions for media", "Rename");
    const dialog = screen.getByRole("dialog", { name: "Rename media" });
    expect(within(dialog).getByText(/Shares keep their own names/)).toBeInTheDocument();
    await user.clear(within(dialog).getByLabelText(/New name/));
    await user.type(within(dialog).getByLabelText(/New name/), "films");
    await user.click(within(dialog).getByRole("button", { name: "Rename" }));
    await waitFor(() => expect(calls.find((c) => c.method === "PATCH")?.body).toEqual({ name: "films" }));
  });

  it("makes a volume private, once", async () => {
    const calls = fakeServer({
      "GET /api/volumes": [media, { ...media, name: "vault", private: true }],
      "GET /api/profiles": [profile("single", 1, true)],
      "GET /api/pool": { exists: true },
      "POST /api/volumes/media/private": { ...media, private: true },
    });
    render(<Volumes />);
    await screen.findByRole("article", { name: "media" });
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Actions for vault" }));
    expect(within(screen.getByRole("menu")).queryByRole("menuitem", { name: "Make private" })).not.toBeInTheDocument();
    await user.keyboard("{Escape}");
    await pick(user, "Actions for media", "Make private");
    const dialog = screen.getByRole("dialog", { name: "Make media private?" });
    expect(within(dialog).getByText(/can still read the files in it now, until those files change/)).toBeInTheDocument();
    expect(within(dialog).getByText("A private volume can't be made normal again.")).toBeInTheDocument();
    await user.click(within(dialog).getByRole("button", { name: "Make private" }));
    await waitFor(() => expect(calls.some((c) => c.method === "POST" && c.path === "/api/volumes/media/private")).toBe(true));
  });

  it("describes a volume, and keeps the description short", async () => {
    let vol: Record<string, unknown> = { ...media, description: "Films and series.\nCopied from the NAS." };
    const calls = fakeServer({
      "GET /api/volumes": () => [vol, { ...media, name: "music" }],
      "GET /api/profiles": [profile("single", 1, true)],
      "GET /api/pool": { exists: true },
      "PATCH /api/volumes/media": (b: unknown) => {
        vol = { ...vol, ...(b as object) };
      },
      "PATCH /api/volumes/music": undefined,
      "POST /api/volumes": (b: unknown) => ({ ...(b as object), used: 0, free: -1, created: "" }),
    });
    render(<Volumes />);
    const card = await screen.findByRole("article", { name: "media" });
    expect(within(card).getByText(/Films and series\./)).toHaveClass("item-note");
    expect(screen.getByRole("article", { name: "music" }).querySelector(".item-note")).toBeNull();
    const user = userEvent.setup();

    await pick(user, "Actions for music", "Add description");
    const add = screen.getByRole("dialog", { name: "Description for music" });
    expect(within(add).getByText("A note about what it holds. Only administrators see it.")).toBeInTheDocument();
    expect(within(add).getByRole("button", { name: "Save" })).toBeDisabled();
    await user.click(within(add).getByLabelText("Description"));
    await user.paste("x".repeat(501));
    expect(within(add).getByText("501 of 500 characters. Shorten it to save it.")).toBeInTheDocument();
    expect(within(add).getByRole("button", { name: "Save" })).toBeDisabled();
    await user.clear(within(add).getByLabelText("Description"));
    await user.type(within(add).getByLabelText("Description"), "  Albums ");
    await user.click(within(add).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls.find((c) => c.path === "/api/volumes/music")?.body).toEqual({ description: "Albums" }));

    await pick(user, "Actions for media", "Edit description");
    const edit = screen.getByRole("dialog", { name: "Description for media" });
    expect(within(edit).getByLabelText("Description")).toHaveValue("Films and series.\nCopied from the NAS.");
    await user.clear(within(edit).getByLabelText("Description"));
    expect(within(edit).getByText("0 of 500 characters. Leave it empty to remove it.")).toBeInTheDocument();
    await user.click(within(edit).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(screen.getByRole("article", { name: "media" }).querySelector(".item-note")).toBeNull());
    expect(calls.find((c) => c.path === "/api/volumes/media")?.body).toEqual({ description: "" });

    await user.click(screen.getByRole("button", { name: "Create volume" }));
    const create = screen.getByRole("dialog", { name: "Create a volume" });
    await user.type(within(create).getByLabelText(/^Name/), "photos");
    await user.type(within(create).getByLabelText("Description"), "Off-site copy of photos.");
    await user.click(within(create).getByRole("button", { name: "Create volume" }));
    await waitFor(() =>
      expect(calls.find((c) => c.method === "POST")?.body).toEqual({ name: "photos", profile: "single", quota: 0, description: "Off-site copy of photos." }),
    );
  });
});

describe("Files", () => {
  const listing = [
    { name: "films", size: 0, dir: true, mode: "drwxr-xr-x", modified: "2026-11-20T10:00:00Z" },
    { name: "b.txt", size: 10, dir: false, mode: "-rw-r--r--", modified: "2026-11-25T10:00:00Z" },
    { name: "a.txt", size: 2048, dir: false, mode: "-rw-r--r--", modified: "2026-11-26T10:00:00Z" },
  ];

  it("offers to open a locked volume", async () => {
    let locked = true;
    fakeServer({
      "GET /api/files/media": () => (locked ? apiError(403, "volume is locked: permission denied", "volume_locked") : listing),
      "GET /api/volumes/media/snapshots": { snapshots: [] },
      "POST /api/volumes/media/open": () => {
        locked = false;
        return { name: "media", private: true, locked: false };
      },
    });
    render(<Files volume="media" path="/" />);
    expect(await screen.findByText("This volume is locked")).toBeInTheDocument();
    expect(screen.queryByText(/permission denied/)).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Upload files" })).toBeDisabled();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Open" }));
    const open = screen.getByRole("dialog", { name: "Open media" });
    await user.type(within(open).getByLabelText(/Your password/), "correct horse");
    await user.click(within(open).getByRole("button", { name: "Open volume" }));
    expect(await screen.findByRole("link", { name: "a.txt" })).toBeInTheDocument();
    expect(screen.queryByText("This volume is locked")).not.toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Upload files" })).toBeEnabled();
  });

  it("lists, sorts, creates folders, renames and deletes", async () => {
    const calls = fakeServer({
      "GET /api/files/media": listing,
      "POST /api/files/media/mkdir": undefined,
      "POST /api/files/media/move": () => apiError(409, 'something named "b.txt" already exists', "conflict"),
      "DELETE /api/files/media": undefined,
    });
    render(<Files volume="media" path="/docs" />);
    expect(await screen.findByRole("link", { name: "a.txt" })).toHaveAttribute("href", "/api/files/media/content?path=%2Fdocs%2Fa.txt");
    expect(screen.getByText("2.00 KB")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "films" })).toHaveAttribute("href", "#/files/media?path=%2Fdocs%2Ffilms");
    const crumbs = screen.getByRole("navigation", { name: "Breadcrumb" });
    expect(within(crumbs).getByRole("link", { name: "media" })).toHaveAttribute("href", "#/files/media?path=%2F");
    expect(within(crumbs).getByRole("link", { name: "docs" })).toHaveAttribute("aria-current", "page");
    expect(screen.getByRole("heading", { level: 1, name: "docs" })).toBeInTheDocument();

    // Folders first, then by name; sorting by size and reversing.
    const names = () => screen.getAllByRole("row").slice(1).map((r) => r.querySelector("a")?.textContent);
    expect(names()).toEqual(["films", "a.txt", "b.txt"]);
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Size" }));
    expect(names()).toEqual(["films", "b.txt", "a.txt"]);
    await user.click(screen.getByRole("button", { name: "Size" }));
    expect(names()).toEqual(["films", "a.txt", "b.txt"]);
    expect(screen.getByRole("columnheader", { name: /Size/ })).toHaveAttribute("aria-sort", "descending");
    await user.click(screen.getByRole("button", { name: "Modified" }));
    expect(names()).toEqual(["films", "b.txt", "a.txt"]);

    await user.click(screen.getByRole("button", { name: "New folder" }));
    await user.type(screen.getByLabelText(/Folder name/), "a/b");
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("without slashes");
    await user.clear(screen.getByLabelText(/Folder name/));
    await user.type(screen.getByLabelText(/Folder name/), "new");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls.find((c) => c.path.endsWith("/mkdir"))?.body).toEqual({ path: "/docs/new" }));

    await pick(user, "Actions for a.txt", "Rename");
    await user.clear(screen.getByLabelText(/New name/));
    await user.type(screen.getByLabelText(/New name/), "b.txt");
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("already exists");
    await user.click(screen.getByRole("button", { name: "Cancel" }));

    await user.click(screen.getByRole("button", { name: "Actions for films" }));
    expect(within(screen.getByRole("menu")).queryByRole("menuitem", { name: "Download" })).not.toBeInTheDocument();
    await user.click(screen.getByRole("menuitem", { name: "Delete" }));
    expect(screen.getByText(/everything in it go to the trash/)).toBeInTheDocument();
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Delete" }));
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE" && c.path.includes("films"))).toBe(true));
  });

  it("downloads from the menu", async () => {
    fakeServer({ "GET /api/files/media": listing });
    const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
    render(<Files volume="media" path="/" />);
    await screen.findByRole("link", { name: "a.txt" });
    expect(screen.getByRole("heading", { level: 1, name: "media" })).toBeInTheDocument();
    const user = userEvent.setup();
    await pick(user, "Actions for a.txt", "Download");
    expect(click).toHaveBeenCalled();
    expect((click.mock.contexts[0] as HTMLAnchorElement).getAttribute("href")).toBe("/api/files/media/content?path=%2Fa.txt");
  });

  it("uploads picked and dropped files", async () => {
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
    const { container } = render(<Files volume="media" path="/" />);
    expect(await screen.findByText("This folder is empty.")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.upload(screen.getByTestId("upload"), new File(["abc"], "up.bin"));
    await waitFor(() => expect(sent).toHaveLength(1));
    expect(sent[0].url).toBe("/api/files/media/content?path=%2Fup.bin&exists=fail");

    const zone = container.querySelector(".dropzone")!;
    const dropped = new File(["xyz"], "dropped.txt");
    const dataTransfer = { files: [dropped], types: ["Files"] };
    fireEvent.dragOver(zone, { dataTransfer });
    await waitFor(() => expect(zone).toHaveClass("over"));
    fireEvent.drop(zone, { dataTransfer });
    await waitFor(() => expect(sent).toHaveLength(2));
    expect(sent[1].url).toBe("/api/files/media/content?path=%2Fdropped.txt&exists=fail");
    expect(zone).not.toHaveClass("over");
    vi.unstubAllGlobals();
  });

  it("picks an icon by file type", () => {
    expect(fileIcon("a.JPG")).not.toBe(fileIcon("a.mp4"));
    expect(fileIcon("archive.tar.gz")).toBe(fileIcon("x.zip"));
    expect(fileIcon("unknown.xyz")).toBe(fileIcon("noext"));
  });

  it("says a file with hard links keeps its other names", async () => {
    fakeServer({
      "GET /api/files/media": [
        { name: "two.txt", size: 3, dir: false, mode: "-rw-r--r--", modified: "2026-11-20T10:00:00Z", names: 2 },
        { name: "three.txt", size: 3, dir: false, mode: "-rw-r--r--", modified: "2026-11-20T10:00:00Z", names: 3 },
      ],
      "DELETE /api/files/media": undefined,
    });
    render(<Files volume="media" path="/" />);
    await screen.findByRole("link", { name: "two.txt" });
    const user = userEvent.setup();
    await pick(user, "Actions for two.txt", "Delete");
    expect(screen.getByText("This name goes to the trash. The file has 1 other name, and stays under it.")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Cancel" }));
    await pick(user, "Actions for three.txt", "Delete");
    expect(screen.getByText("This name goes to the trash. The file has 2 other names, and stays under them.")).toBeInTheDocument();
  });

  it("shows symbolic links with their targets, and deletes the link", async () => {
    const calls = fakeServer({
      "GET /api/files/media": [
        ...listing,
        { name: "to-films", size: 5, dir: false, mode: "Lrwxrwxrwx", modified: "2026-11-20T10:00:00Z", link: "films", link_dir: true },
        { name: "to-a", size: 5, dir: false, mode: "Lrwxrwxrwx", modified: "2026-11-20T10:00:00Z", link: "a.txt" },
        { name: "nowhere", size: 9, dir: false, mode: "Lrwxrwxrwx", modified: "2026-11-20T10:00:00Z", link: "../outside", link_broken: true },
      ],
      "DELETE /api/files/media": undefined,
    });
    render(<Files volume="media" path="/" />);
    // A link to a folder opens as one, and sorts with the folders; a link to
    // a file downloads; one that leads nowhere is not a link at all.
    expect(await screen.findByRole("link", { name: "to-films" })).toHaveAttribute("href", "#/files/media?path=%2Fto-films");
    expect(screen.getByRole("link", { name: "to-a" })).toHaveAttribute("href", "/api/files/media/content?path=%2Fto-a");
    expect(screen.queryByRole("link", { name: "nowhere" })).not.toBeInTheDocument();
    expect(screen.getByText("nowhere")).toBeInTheDocument();
    expect(screen.getByText("→ films")).toBeInTheDocument();
    expect(screen.getByText("→ ../outside")).toBeInTheDocument();
    const names = screen.getAllByRole("row").slice(1).map((r) => r.querySelector(".file-name")?.textContent);
    expect(names).toEqual(["films", "to-films", "a.txt", "b.txt", "nowhere", "to-a"]);

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Actions for nowhere" }));
    expect(within(screen.getByRole("menu")).queryByRole("menuitem", { name: "Download" })).not.toBeInTheDocument();
    await user.click(screen.getByRole("menuitem", { name: "Delete" }));
    expect(screen.getByText(/what it leads to stays/)).toBeInTheDocument();
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Delete" }));
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE" && c.path.includes("nowhere"))).toBe(true));
  });
});

describe("Shares", () => {
  it("creates a share with per-user access and shows how to connect", async () => {
    let shares: object[] = [];
    const calls = fakeServer({
      "GET /api/groups": [],
      "GET /api/locks": [],
      "GET /api/shares": () => shares,
      "GET /api/users": [{ name: "admin", admin: true, created: "" }, { name: "alice", admin: false, created: "" }],
      "GET /api/volumes": [{ name: "media", profile: "single", quota: 0, used: 0, free: -1, created: "" }],
      "POST /api/shares": (b: unknown) => {
        shares = [{ ...(b as object), created: "", webdav: "/dav/films/" }];
        return shares[0];
      },
    });
    render(<Shares sftpPort={2222} />);
    expect(await screen.findByText("Share your first folder")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getAllByRole("button", { name: "Create share" })[0]);
    const dialog = screen.getByRole("dialog", { name: "Create a share" });
    await user.type(within(dialog).getByLabelText(/Share name/), "films");
    await user.clear(within(dialog).getByLabelText(/Folder/));
    await user.type(within(dialog).getByLabelText(/Folder/), "/films");
    await user.selectOptions(within(dialog).getByLabelText("Access for alice"), "rw");
    await user.selectOptions(within(dialog).getByLabelText("Access for admin"), "ro");
    await user.click(within(dialog).getByRole("checkbox", { name: /Let users make public links/ }));
    await user.click(within(dialog).getByRole("button", { name: "Create share" }));
    const card = await screen.findByRole("article", { name: "films" });
    expect(within(card).getByText(/alice · read & write/)).toBeInTheDocument();
    expect(within(card).getByText(`${window.location.origin}/dav/films/`)).toBeInTheDocument();
    expect(calls.find((c) => c.method === "POST")?.body).toEqual({
      name: "films", volume: "media", path: "/films",
      access: [{ user: "alice", writable: true }, { user: "admin", writable: false }],
      nfs_clients: [], smb_no_caching: true, // a new share: SMB caching off (ADR-0036)
      nfs_wait: false,
      links: true,
    });
    expect(screen.queryByText("NFS clients")).not.toBeInTheDocument();
    await user.click(within(card).getByRole("button", { name: "How to connect" }));
    const connect = screen.getByRole("dialog", { name: "Connect to films" });
    expect(within(connect).getByText(`${window.location.origin}/dav/films/`)).toBeInTheDocument();
    expect(within(connect).getByText(`sftp://${window.location.hostname}:2222/films`)).toBeInTheDocument();
    // Earlier versions, over every protocol (ADR-0029).
    expect(within(connect).getByText(`${window.location.origin}/dav/films/.tritondrive-snapshots/`)).toBeInTheDocument();
  });

  it("edits and deletes a share", async () => {
    const share = { name: "films", volume: "media", path: "/films", access: [{ user: "alice", writable: false }], created: "", webdav: "/dav/films/" };
    const calls = fakeServer({
      "GET /api/groups": [],
      "GET /api/locks": [],
      "GET /api/shares": [share],
      "GET /api/users": [{ name: "alice", admin: false, created: "" }],
      "GET /api/volumes": [{ name: "media", profile: "single", quota: 0, used: 0, free: -1, created: "" }],
      "PUT /api/shares/films": (b: unknown) => ({ ...share, ...(b as object) }),
      "DELETE /api/shares/films": undefined,
    });
    render(<Shares sftpPort={0} />);
    await screen.findByRole("article", { name: "films" });
    expect(screen.getAllByText("WebDAV")).toHaveLength(2); // the address's label, and the only protocol
    const user = userEvent.setup();
    await pick(user, "Actions for films", "Edit share");
    expect(screen.queryByLabelText(/Share name/)).not.toBeInTheDocument();
    await user.selectOptions(screen.getByLabelText("Access for alice"), "none");
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(screen.queryByText(/Edited over SMB/)).not.toBeInTheDocument(); // no SMB here
    await waitFor(() => expect(calls.find((c) => c.method === "PUT")?.body).toEqual({ volume: "media", path: "/films", access: [], nfs_clients: [], smb_no_caching: false, nfs_wait: false, links: false }));
    await pick(user, "Actions for films", "Delete share");
    await user.click(screen.getByRole("button", { name: "Delete share" }));
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE")).toBe(true));
  });

  it("manages users", async () => {
    const calls = fakeServer({
      "GET /api/groups": [],
      "GET /api/locks": [],
      "GET /api/shares": [],
      "GET /api/users": [{ name: "admin", admin: true, created: "" }],
      "GET /api/volumes": [],
      "POST /api/users": (b: unknown) => ({ ...(b as object), created: "" }),
      "PATCH /api/users/admin": undefined,
      "DELETE /api/users/admin": () => apiError(409, "admin is the last administrator", "conflict"),
    });
    render(<Shares sftpPort={0} />);
    expect(await screen.findByRole("link", { name: "Create a volume" })).toHaveAttribute("href", "#/volumes");
    expect(screen.getByText("Administrator")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Add user" }));
    await user.type(screen.getByLabelText(/User name/), "Bob");
    await user.type(screen.getByLabelText(/Password/), "password1");
    await user.click(screen.getByRole("checkbox", { name: /Administrator/ }));
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls.find((c) => c.method === "POST")?.body).toEqual({ name: "bob", password: "password1", admin: true }));
    await pick(user, "Actions for admin", "Set password");
    await user.type(screen.getByLabelText(/Password/), "password2");
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText(/Password changed/)).toBeInTheDocument();
    await user.click(screen.getAllByRole("button", { name: "Close" }).at(-1)!);
    await pick(user, "Actions for admin", "Make share user");
    await waitFor(() => expect(calls.filter((c) => c.method === "PATCH").map((c) => c.body)).toEqual([{ password: "password2" }, { admin: false }]));
    await pick(user, "Actions for admin", "Delete user");
    await user.click(screen.getByRole("button", { name: "Delete user" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("last administrator");
  });

  it("lets NFS networks in and shows SMB and NFS addresses", async () => {
    const share = {
      name: "films", volume: "media", path: "/films", access: [], created: "", webdav: "/dav/films/",
      smb: "smb://nas.example.com/films", nfs: "nfs://nas.example.com:2049/films", nfs_clients: [{ network: "192.168.1.0/24", writable: false }],
    };
    const calls = fakeServer({
      "GET /api/groups": [],
      "GET /api/locks": [],
      "GET /api/shares": [share],
      "GET /api/users": [],
      "GET /api/volumes": [{ name: "media", profile: "single", quota: 0, used: 0, free: -1, created: "" }],
      "PUT /api/shares/films": (b: unknown) => ({ ...share, ...(b as object) }),
    });
    render(<Shares sftpPort={0} nfsPort={2049} nfsLocks smb />);
    const card = await screen.findByRole("article", { name: "films" });
    expect(within(card).getByText("WebDAV · SMB · NFS")).toBeInTheDocument();
    expect(within(card).getByText(/192\.168\.1\.0\/24 · read only/)).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(within(card).getByRole("button", { name: "How to connect" }));
    const connect = screen.getByRole("dialog", { name: "Connect to films" });
    expect(within(connect).getAllByText("\\\\nas.example.com\\films").length).toBeGreaterThan(0);
    // Linux over NFSv4.2 (ADR-0031); NFSv3 without nolock, as the server
    // takes NFSv3 clients' locks (ADR-0030).
    expect(within(connect).getByText("sudo mount -t nfs -o vers=4.2,port=2049 nas.example.com:/films /mnt/films")).toBeInTheDocument();
    expect(within(connect).getByText("sudo mount -t nfs -o vers=3,proto=tcp,port=2049,mountport=2049 nas.example.com:/films /mnt/films")).toBeInTheDocument();
    await user.click(within(connect).getByRole("button", { name: "Close" }));

    await pick(user, "Actions for films", "Edit share");
    const dialog = screen.getByRole("dialog", { name: "Edit share films" });
    await user.selectOptions(within(dialog).getByLabelText("NFS access for 192.168.1.0/24"), "rw");
    await user.type(within(dialog).getByLabelText("Network"), "10.0.0.7");
    await user.click(within(dialog).getByRole("button", { name: "Add" }));
    await user.click(within(dialog).getByRole("checkbox", { name: /Edited over SMB and other protocols at once/ }));
    await user.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(calls.find((c) => c.method === "PUT")?.body).toEqual({
        volume: "media", path: "/films", access: [],
        nfs_clients: [{ network: "192.168.1.0/24", writable: true }, { network: "10.0.0.7", writable: false }],
        smb_no_caching: true,
        nfs_wait: false,
        links: false,
      }),
    );
    // A plain volume's share: no waiting while locked.
    expect(screen.queryByText(/Clients wait while the volume is locked/)).not.toBeInTheDocument();
  });

  it("lets a private volume's NFS clients wait while it is locked", async () => {
    const share = {
      name: "data", volume: "secret", path: "/data", access: [], created: "", webdav: "/dav/data/",
      nfs: "nfs://nas.example.com:2049/data", nfs_clients: [{ network: "10.0.0.0/8", writable: true, user: "k8s" }],
    };
    const calls = fakeServer({
      "GET /api/groups": [],
      "GET /api/locks": [],
      "GET /api/shares": [share],
      "GET /api/users": [{ name: "k8s", admin: false, created: "", sso: false, share_password: false, service: true }],
      "GET /api/volumes": [{ name: "secret", profile: "single", quota: 0, used: 0, free: -1, created: "", private: true, locked: false }],
      "PUT /api/shares/data": (b: unknown) => ({ ...share, ...(b as object) }),
    });
    render(<Shares sftpPort={0} nfsPort={2049} />);
    await screen.findByRole("article", { name: "data" });
    const user = userEvent.setup();
    await pick(user, "Actions for data", "Edit share");
    const dialog = screen.getByRole("dialog", { name: "Edit share data" });
    await user.click(within(dialog).getByRole("checkbox", { name: /Clients wait while the volume is locked/ }));
    await user.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls.find((c) => c.method === "PUT")?.body).toMatchObject({ nfs_wait: true }));
  });

  it("adds a service account, shows its token once, and makes a new one", async () => {
    let users: User[] = [{ name: "admin", admin: true, created: "", sso: false, share_password: true }];
    const calls = fakeServer({
      "GET /api/groups": [],
      "GET /api/locks": [],
      "GET /api/shares": [],
      "GET /api/users": () => users,
      "GET /api/volumes": [],
      "POST /api/service-accounts": (b: unknown) => {
        const u = { name: (b as { name: string }).name, admin: false, created: "", sso: false, share_password: false, service: true };
        users = [...users, u];
        return { user: u, token: "TDSA1-AAAAA-BBBBB" };
      },
      "POST /api/service-accounts/k8s/token": { token: "TDSA1-CCCCC-DDDDD" },
    });
    render(<Shares sftpPort={0} smb s3="https://s3.example.com" />);
    await screen.findByText("admin");
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Add service account" }));
    const add = screen.getByRole("dialog", { name: "Add a service account" });
    await user.type(within(add).getByLabelText(/Name/), "K8s");
    await user.click(within(add).getByRole("button", { name: "Add service account" }));
    const shown = await screen.findByRole("dialog", { name: "Token for k8s" });
    expect(within(shown).getByText("TDSA1-AAAAA-BBBBB")).toBeInTheDocument();
    expect(calls.find((c) => c.path === "/api/service-accounts")?.body).toEqual({ name: "k8s" });
    await user.click(within(shown).getByRole("button", { name: "Done" }));
    expect(screen.queryByText("TDSA1-AAAAA-BBBBB")).not.toBeInTheDocument();
    expect(await screen.findByText("Service account")).toBeInTheDocument();

    // No password, SMB password, S3 keys or role: a new token, or delete.
    await user.click(screen.getByRole("button", { name: "Actions for k8s" }));
    expect(screen.queryByRole("menuitem", { name: /password/i })).not.toBeInTheDocument();
    expect(screen.queryByRole("menuitem", { name: /S3/ })).not.toBeInTheDocument();
    expect(screen.queryByRole("menuitem", { name: /administrator/i })).not.toBeInTheDocument();
    await user.click(screen.getByRole("menuitem", { name: "Make a new token" }));
    await user.click(within(screen.getByRole("dialog", { name: "Make a new token for k8s?" })).getByRole("button", { name: "Make a new token" }));
    const again = await screen.findByRole("dialog", { name: "Token for k8s" });
    expect(within(again).getByText("TDSA1-CCCCC-DDDDD")).toBeInTheDocument();
  });

  it("makes and removes SMB passwords for users", async () => {
    const calls = fakeServer({
      "GET /api/groups": [],
      "GET /api/locks": [],
      "GET /api/shares": [],
      "GET /api/users": [{ name: "bob", admin: false, created: "", sso: false, share_password: true, smb_password: true }, { name: "cat", admin: false, created: "", sso: false, share_password: true }],
      "GET /api/volumes": [],
      "POST /api/users/cat/smb-password": { password: "abcde-fghij-kmnpq-rstuv" },
      "DELETE /api/users/bob/smb-password": undefined,
    });
    render(<Shares sftpPort={0} smb />);
    expect(await screen.findAllByTitle("Has an SMB password")).toHaveLength(1);
    const user = userEvent.setup();
    await pick(user, "Actions for cat", "Make an SMB password");
    const shown = await screen.findByRole("dialog", { name: "SMB password for cat" });
    expect(within(shown).getByText("abcde-fghij-kmnpq-rstuv")).toBeInTheDocument();
    await user.click(within(shown).getByRole("button", { name: "Done" }));
    await pick(user, "Actions for bob", "Remove SMB password");
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE" && c.path === "/api/users/bob/smb-password")).toBe(true));
  });

  it("leaves roles to the identity provider", async () => {
    const calls = fakeServer({
      "GET /api/groups": [],
      "GET /api/locks": [],
      "GET /api/shares": [],
      "GET /api/users": [ssoAdmin, { name: "bob", admin: false, created: "", sso: true, share_password: true }, { ...localAdmin, name: "scanner", admin: false }],
      "GET /api/volumes": [],
      "POST /api/users": (b: unknown) => ({ ...(b as object), created: "" }),
      "PATCH /api/users/bob": undefined,
    });
    render(<Shares sftpPort={0} signIn={authentik} />);
    expect(await screen.findByText(/members of/)).toHaveTextContent("tritondrive-admins");
    expect(screen.getAllByTitle("Signs in with authentik")).toHaveLength(2);
    expect(screen.getAllByText("No share password")).toHaveLength(1);
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Actions for bob" }));
    const menu = within(screen.getByRole("menu"));
    expect(menu.queryByRole("menuitem", { name: /administrator/i })).not.toBeInTheDocument();
    await user.click(menu.getByRole("menuitem", { name: "Set share password" }));
    await user.type(screen.getByLabelText(/Password/), "password2");
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText("Share password changed.")).toBeInTheDocument();
    await user.click(screen.getAllByRole("button", { name: "Close" }).at(-1)!);
    await user.click(screen.getByRole("button", { name: "Add user" }));
    expect(screen.queryByRole("checkbox", { name: /Administrator/ })).not.toBeInTheDocument();
    await user.type(screen.getByLabelText(/User name/), "printer");
    await user.type(screen.getByLabelText(/Password/), "password1");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls.find((c) => c.method === "POST")?.body).toEqual({ name: "printer", password: "password1", admin: false }));
  });
});

describe("My shares", () => {
  it("makes an SMB password, shown once, and shows SMB addresses", async () => {
    const calls = fakeServer({
      "GET /api/me/shares": [{ name: "films", volume: "", path: "", access: [{ user: "bob", writable: true }], created: "", webdav: "/dav/films/", smb: "smb://nas/films" }],
      "POST /api/me/smb-password": { password: "abcde-fghij-kmnpq-rstuv" },
      "DELETE /api/me/smb-password": undefined,
    });
    const bob: User = { name: "bob", admin: false, created: "", sso: false, share_password: true };
    render(<MyShares user={bob} sftpPort={0} smb />);
    const card = await screen.findByRole("article", { name: "films" });
    expect(within(card).getByText("\\\\nas\\films")).toBeInTheDocument();
    expect(screen.getByText("You don't have an SMB password yet.")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Make an SMB password" }));
    expect(await screen.findByText("abcde-fghij-kmnpq-rstuv")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Remove it" }));
    expect(await screen.findByText("You don't have an SMB password yet.")).toBeInTheDocument();
    expect(calls.map((c) => `${c.method} ${c.path}`)).toContain("DELETE /api/me/smb-password");
  });

  it("mounts NFSv3 with nolock when the server cannot take NFS clients' locks", async () => {
    fakeServer({
      "GET /api/me/shares": [{ name: "films", volume: "", path: "", access: [], created: "", webdav: "/dav/films/", nfs: "nfs://nas:2049/films" }],
    });
    const bob: User = { name: "bob", admin: false, created: "", sso: false, share_password: true };
    render(<MyShares user={bob} sftpPort={0} />);
    const card = await screen.findByRole("article", { name: "films" });
    const user = userEvent.setup();
    await user.click(within(card).getByRole("button", { name: "How to connect" }));
    const connect = screen.getByRole("dialog", { name: "Connect to films" });
    expect(within(connect).getByText("sudo mount -t nfs -o vers=3,proto=tcp,port=2049,mountport=2049,nolock nas:/films /mnt/films")).toBeInTheDocument();
    // NFSv4.2 locks in the protocol itself.
    expect(within(connect).getByText("sudo mount -t nfs -o vers=4.2,port=2049 nas:/films /mnt/films")).toBeInTheDocument();
    expect(within(connect).getByText(/lock only on their own computer/)).toBeInTheDocument();
  });

  it("hides SMB when it is off", async () => {
    fakeServer({ "GET /api/me/shares": [] });
    render(<MyShares user={localAdmin} sftpPort={0} />);
    expect(await screen.findByText("Nothing is shared with you yet")).toBeInTheDocument();
    expect(screen.queryByText("SMB password")).not.toBeInTheDocument();
  });
});

describe("Settings and Dashboard", () => {
  // Where you're signed in and sign-in protection (ADR-0057), and the
  // second step and app passwords (ADR-0058), quiet.
  const signIns = {
    "GET /api/me/sessions": [],
    "GET /api/me/activity": [],
    "GET /api/me/second-step": { on: false, recovery_left: 0, required: false },
    "GET /api/me/app-passwords": [],
    "GET /api/settings/second-step": { required: "off" },
    "GET /api/settings/links": { on: false },
    "GET /api/sign-in-protection": { blocked: [], protected: [], recent: [], limits: { tries: 10, window_minutes: 15, block_minutes: 60, protect_minutes: 15, place_days: 30 }, proxies: { trusted: [] } },
  };

  it("switches theme, saves the Google client and adds a recovery key", async () => {
    let slots: KeySlot[] = [nodeSlot];
    const calls = fakeServer({
      "GET /api/settings/google": { client_id: "old-id", configured: true, redirect_url: "https://nas/api/oauth/google/callback" },
      "GET /api/settings/microsoft": { client_id: "", configured: false, redirect_url: "https://nas/api/oauth/microsoft/callback" },
      "GET /api/tang": [],
      "GET /api/alerts": { channels: [], problems: [], log: [] },
      "GET /api/security": { level: "automatic", also: [], env: false },
      ...signIns,
      "PUT /api/settings/google": undefined,
      "GET /api/keys": () => ({ current: "local-1", older: [], legacy: true, slots, saved: true }),
      "POST /api/keys/recovery": (b: unknown) => {
        if ((b as { password: string }).password !== "pw") return apiError(403, "access denied", "denied");
        const slot: KeySlot = { id: "r1", kind: "recovery", label: "in the safe", created: new Date().toISOString() };
        slots = [...slots, slot];
        return { key: "TDRK1-ABCD-EFGH", slot, saved: true };
      },
    });
    URL.createObjectURL = vi.fn(() => "blob:key");
    URL.revokeObjectURL = vi.fn();
    const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
    const setTheme = vi.fn();
    render(<Settings user={localAdmin} onSignOut={() => {}} theme="system" setTheme={setTheme} />);
    expect(await screen.findByText("https://nas/api/oauth/google/callback")).toBeInTheDocument();
    expect(screen.getByText(/A client is configured \(old-id\)/)).toBeInTheDocument();
    const user = userEvent.setup();
    expect(screen.getByRole("button", { name: "System" })).toHaveAttribute("aria-pressed", "true");
    await user.click(screen.getByRole("button", { name: "Dark" }));
    expect(setTheme).toHaveBeenCalledWith("dark");
    const googleForm = screen.getByRole("button", { name: "Save Google client" }).closest("form")!;
    await user.type(within(googleForm).getByLabelText(/Client ID/), "id");
    await user.type(within(googleForm).getByLabelText(/Client secret/), "secret");
    await user.click(screen.getByRole("button", { name: "Save Google client" }));
    expect(await screen.findByText("Saved.")).toBeInTheDocument();
    expect(calls.find((c) => c.method === "PUT")?.body).toEqual({ client_id: "id", client_secret: "secret" });

    // Encryption keys: warnings, then a recovery key after the password.
    expect(await screen.findByText(/No recovery key yet/)).toBeInTheDocument();
    expect(screen.getByText(/The master key is from before key slots/)).toBeInTheDocument();
    expect(screen.getByText("This machine")).toBeInTheDocument();
    await user.type(screen.getByLabelText(/Password for admin/), "bad");
    await user.click(screen.getByRole("button", { name: "Add recovery key" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("access denied");
    await user.clear(screen.getByLabelText(/Password for admin/));
    await user.type(screen.getByLabelText(/Password for admin/), "pw");
    await user.type(screen.getByLabelText("Label"), "in the safe");
    await user.click(screen.getByRole("button", { name: "Add recovery key" }));
    expect(await screen.findByText("TDRK1-ABCD-EFGH")).toBeInTheDocument();
    expect(calls.filter((c) => c.path === "/api/keys/recovery").at(-1)?.body).toEqual({ label: "in the safe", password: "pw" });
    await waitFor(() => expect(screen.queryByText(/No recovery key yet/)).not.toBeInTheDocument());
    expect(screen.getByRole("table", { name: "Key slots" })).toHaveTextContent("in the safe");
    await user.click(screen.getByRole("button", { name: "Download" }));
    expect(click).toHaveBeenCalled();
    await user.click(screen.getByRole("button", { name: "I've kept it safe" }));
    expect(screen.queryByText("TDRK1-ABCD-EFGH")).not.toBeInTheDocument();
  });

  it("saves the Microsoft app with when its secret expires (ADR-0053)", async () => {
    const calls = fakeServer({
      "GET /api/settings/google": { client_id: "", configured: false, redirect_url: "" },
      "GET /api/settings/microsoft": { client_id: "app-id", configured: true, redirect_url: "http://nas.lan/api/oauth/microsoft/callback", expires: "2026-01-10T00:00:00Z" },
      "PUT /api/settings/microsoft": undefined,
      "GET /api/tang": [],
      "GET /api/alerts": { channels: [], problems: [], log: [] },
      "GET /api/security": { level: "automatic", also: [], env: false },
      ...signIns,
      "GET /api/keys": { current: "m", older: [], legacy: false, slots: [nodeSlot], saved: true },
    });
    render(<Settings user={localAdmin} onSignOut={() => {}} />);
    expect(await screen.findByText("http://nas.lan/api/oauth/microsoft/callback")).toBeInTheDocument();
    expect(screen.getByText(/Microsoft only returns to https addresses, apart from localhost/)).toBeInTheDocument();
    expect(screen.getByText(/The app's secret expired on .*2026\. Add a new secret in Microsoft Entra/)).toBeInTheDocument();
    const form = screen.getByRole("button", { name: "Save Microsoft app" }).closest("form")!;
    // The app's ID stays: a new secret is the usual change.
    await waitFor(() => expect(within(form).getByLabelText(/Application \(client\) ID/)).toHaveValue("app-id"));
    const user = userEvent.setup();
    await user.type(within(form).getByLabelText(/Client secret/), "new-secret");
    fireEvent.change(within(form).getByLabelText(/Secret expires/), { target: { value: "2028-03-20" } });
    await user.click(screen.getByRole("button", { name: "Save Microsoft app" }));
    expect(await within(form).findByText("Saved.")).toBeInTheDocument();
    expect(calls.find((c) => c.method === "PUT" && c.path === "/api/settings/microsoft")?.body).toEqual({
      client_id: "app-id", client_secret: "new-secret", expires: "2028-03-20T00:00:00Z",
    });
  });

  it("warns two weeks before the Microsoft app's secret expires (ADR-0053)", async () => {
    const soon = new Date(Date.now() + 10 * 24 * 60 * 60 * 1000).toISOString();
    fakeServer({
      "GET /api/settings/google": { client_id: "", configured: false, redirect_url: "" },
      "GET /api/settings/microsoft": { client_id: "app-id", configured: true, redirect_url: "https://nas.example.com/api/oauth/microsoft/callback", expires: soon },
      "GET /api/tang": [],
      "GET /api/alerts": { channels: [], problems: [], log: [] },
      "GET /api/security": { level: "automatic", also: [], env: false },
      ...signIns,
      "GET /api/keys": { current: "m", older: [], legacy: false, slots: [nodeSlot], saved: true },
    });
    render(<Settings user={localAdmin} onSignOut={() => {}} />);
    expect(await screen.findByText(/The app's secret expires on .*\. Then OneDrive accounts stop working/)).toBeInTheDocument();
    expect(screen.queryByText(/An app is set up/)).not.toBeInTheDocument();
  });

  it("adds a passphrase, and keeps the last way in", async () => {
    let slots: KeySlot[] = [nodeSlot, { id: "r1", kind: "recovery", label: "in the safe", created: "2026-12-01T00:00:00Z" }];
    const calls = fakeServer({
      "GET /api/settings/google": { client_id: "", configured: false, redirect_url: "" }, "GET /api/settings/microsoft": { client_id: "", configured: false, redirect_url: "" },
      "GET /api/tang": [],
      "GET /api/alerts": { channels: [], problems: [], log: [] },
      "GET /api/security": { level: "automatic", also: [], env: false },
      ...signIns,
      "GET /api/keys": () => ({ current: "local-1", older: [], legacy: false, slots, saved: false }),
      "POST /api/keys/passphrase": (b: unknown) => {
        const slot: KeySlot = { id: "p1", kind: "passphrase", label: (b as { label: string }).label, created: new Date().toISOString() };
        slots = [...slots, slot];
        return slot;
      },
      "DELETE /api/keys/slots/r1": () => {
        slots = slots.filter((s) => s.id !== "r1");
        return undefined;
      },
    });
    render(<Settings user={localAdmin} onSignOut={() => {}} />);
    const table = await screen.findByRole("table", { name: "Key slots" });
    expect(screen.getByText(/not up to date yet/)).toBeInTheDocument();
    expect(within(table).getByRole("button", { name: "Remove in the safe" })).toBeDisabled();
    const user = userEvent.setup();
    await user.type(screen.getByLabelText(/Password for admin/), "pw");
    await user.click(screen.getByRole("button", { name: "Add passphrase" }));
    const dialog = screen.getByRole("dialog", { name: "Add a passphrase" });
    await user.type(within(dialog).getByLabelText("Label"), "family");
    await user.type(within(dialog).getByLabelText(/^Passphrase \*?$/), "four unrelated words here");
    await user.type(within(dialog).getByLabelText(/Passphrase again/), "four unrelated words her");
    await user.click(within(dialog).getByRole("button", { name: "Add passphrase" }));
    expect(within(dialog).getByRole("alert")).toHaveTextContent("The passphrases differ.");
    await user.type(within(dialog).getByLabelText(/Passphrase again/), "e");
    await user.click(within(dialog).getByRole("button", { name: "Add passphrase" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(calls.find((c) => c.path === "/api/keys/passphrase")?.body).toEqual({ label: "family", passphrase: "four unrelated words here", password: "pw" });
    expect(await within(table).findByText("family")).toBeInTheDocument();
    await user.click(within(table).getByRole("button", { name: "Remove in the safe" }));
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Remove" }));
    await waitFor(() => expect(within(table).queryByText("in the safe")).not.toBeInTheDocument());
    expect(calls.find((c) => c.method === "DELETE")?.body).toEqual({ password: "pw" });
    expect(within(table).getByRole("button", { name: "Remove family" })).toBeDisabled();
  });

  it("rotates the master key, follows it, and goes on with one that stopped", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const then = new Date().toISOString();
    let rotation: KeyRotation = { running: false, stage: "rewrapping", started: then, finished: then, done: 2, of: 5, rewrapped: 2, resealed: 0, retired: 0, error: "the pool's clouds: timeout" };
    let gets = 0;
    const slots: KeySlot[] = [nodeSlot, { id: "r1", kind: "recovery", label: "in the safe", created: then }];
    const calls = fakeServer({
      "GET /api/settings/google": { client_id: "", configured: false, redirect_url: "" }, "GET /api/settings/microsoft": { client_id: "", configured: false, redirect_url: "" },
      "GET /api/tang": [],
      "GET /api/alerts": { channels: [], problems: [], log: [] },
      "GET /api/security": { level: "automatic", also: [], env: false },
      ...signIns,
      "GET /api/keys": () => {
        gets++;
        return { current: "m2", older: ["m1"], legacy: false, slots, saved: true, rotation };
      },
      "POST /api/keys/rotate": () => {
        rotation = { ...rotation, running: true, finished: undefined, error: undefined, done: 1, of: 3 };
        return rotation;
      },
    });
    render(<Settings user={localAdmin} onSignOut={() => {}} />);
    expect(await screen.findByText(/Wrapping file keys again: the pool's clouds: timeout/)).toBeInTheDocument();
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    await user.type(screen.getByLabelText(/Password for admin/), "pw");
    await user.click(screen.getByRole("button", { name: "Rotate again" }));
    const dialog = screen.getByRole("dialog", { name: "Rotate the master key?" });
    expect(dialog).toHaveTextContent(/Files aren't encrypted again/);
    await user.click(within(dialog).getByRole("button", { name: "Rotate" }));
    expect(await screen.findByRole("progressbar", { name: "Rotating the master key" })).toHaveAttribute("aria-valuenow", "1");
    expect(screen.getByText(/Rotating the master key: Wrapping file keys again \(1 of 3\)/)).toBeInTheDocument();
    expect(screen.queryByText("The master key rotation stopped")).not.toBeInTheDocument();
    expect(calls.find((c) => c.path === "/api/keys/rotate")?.body).toEqual({ password: "pw" });

    // Settings follows it until it is done, then stops asking.
    rotation = { ...rotation, stage: "snapshots", done: 2, of: 3 };
    await act(() => vi.advanceTimersByTimeAsync(2000));
    expect(screen.getByText(/Taking fresh metadata snapshots \(2 of 3\)/)).toBeInTheDocument();
    rotation = { ...rotation, running: false, stage: "done", finished: new Date().toISOString(), rewrapped: 3, resealed: 4, retired: 1, done: 0, of: 0 };
    await act(() => vi.advanceTimersByTimeAsync(2000));
    expect(screen.getByText(/the keys of 3 file versions and 4 stored secrets are wrapped by the new master key/)).toBeInTheDocument();
    expect(screen.queryByRole("progressbar")).not.toBeInTheDocument();
    const after = gets;
    await act(() => vi.advanceTimersByTimeAsync(6000));
    expect(gets).toBe(after);
    expect(screen.getByRole("button", { name: "Rotate master key" })).toBeInTheDocument();
    vi.useRealTimers();
  });

  it("confirms with the identity provider before changing key slots", async () => {
    let fresh = false;
    fakeServer({
      "GET /api/settings/google": { client_id: "", configured: false, redirect_url: "https://nas/api/oauth/google/callback" },
      "GET /api/settings/microsoft": { client_id: "", configured: false, redirect_url: "https://nas/api/oauth/microsoft/callback" },
      "GET /api/tang": [],
      "GET /api/alerts": { channels: [], problems: [], log: [] },
      "GET /api/security": { level: "automatic", also: [], env: false },
      ...signIns,
      "GET /api/keys": { current: "m", older: [], legacy: false, slots: [nodeSlot], saved: true },
      "POST /api/keys/recovery": (b: unknown) => {
        expect(b).toEqual({ label: "" });
        return fresh
          ? { key: "TDRK1-WXYZ", slot: { id: "r1", kind: "recovery", created: new Date().toISOString() }, saved: true }
          : apiError(403, "confirm it's you: sign in with authentik again", "reauth");
      },
    });
    const go = vi.spyOn(browser, "go").mockImplementation(() => {});
    const { unmount } = render(<Settings user={ssoAdmin} signIn={authentik} query={new URLSearchParams()} onSignOut={() => {}} />);
    expect(screen.queryByLabelText(/Password for/)).not.toBeInTheDocument();
    expect(screen.getByText(/authentik asks you to sign in again first/)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Make a share password" })).toBeInTheDocument();
    expect(screen.getByText(/Signed in as alice through authentik/)).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Add recovery key" }));
    await waitFor(() => expect(go).toHaveBeenCalledWith("/api/auth/oidc/start?reauth=1&return=settings"));
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
    unmount();

    // Back from signing in again: confirmed, and the change goes through.
    fresh = true;
    render(<Settings user={ssoAdmin} signIn={authentik} query={new URLSearchParams("confirmed=1")} onSignOut={() => {}} />);
    expect(screen.getByText(/Confirmed. You can change the key slots/)).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Add recovery key" }));
    expect(await screen.findByText("TDRK1-WXYZ")).toBeInTheDocument();
    go.mockRestore();
  });

  it("shows a failed confirmation, and hides administrator settings from share users", async () => {
    fakeServer({ "GET /api/settings/google": { client_id: "", configured: false, redirect_url: "" }, "GET /api/settings/microsoft": { client_id: "", configured: false, redirect_url: "" }, "GET /api/tang": [], "GET /api/alerts": { channels: [], problems: [], log: [] }, "GET /api/security": { level: "automatic", also: [], env: false }, ...signIns, "GET /api/keys": { current: "m", older: [], legacy: false, slots: [nodeSlot], saved: true } });
    const { unmount } = render(<Settings user={ssoAdmin} signIn={authentik} query={new URLSearchParams("error=authentik+did+not+ask+you")} onSignOut={() => {}} />);
    expect(screen.getByRole("alert")).toHaveTextContent("authentik did not ask you");
    unmount();
    render(<Settings user={{ ...ssoAdmin, admin: false }} signIn={authentik} onSignOut={() => {}} />);
    expect(screen.queryByText("Encryption keys")).not.toBeInTheDocument();
    expect(screen.queryByText("Google Drive sign-in")).not.toBeInTheDocument();
    expect(screen.getByText("Share password")).toBeInTheDocument();
  });

  it("warns when there is no public URL, and signs out", async () => {
    const calls = fakeServer({ "GET /api/settings/google": { client_id: "", configured: false, redirect_url: "" }, "GET /api/settings/microsoft": { client_id: "", configured: false, redirect_url: "" }, "GET /api/tang": [], "GET /api/alerts": { channels: [], problems: [], log: [] }, ...signIns, "POST /api/logout": undefined });
    const onSignOut = vi.fn();
    render(<Settings user={localAdmin} onSignOut={onSignOut} />);
    expect(await screen.findByText(/Set the server's public URL .*Google needs/)).toBeInTheDocument();
    expect(screen.getByText(/Set the server's public URL .*Microsoft needs/)).toBeInTheDocument();
    expect(screen.queryByText("Appearance")).not.toBeInTheDocument();
    await userEvent.setup().click(screen.getByRole("button", { name: "Sign out" }));
    await waitFor(() => expect(onSignOut).toHaveBeenCalled());
    expect(calls.some((c) => c.path === "/api/logout")).toBe(true);
  });

  it("summarises a working NAS", async () => {
    fakeServer({
      "GET /api/accounts": [account("a", { in_pool: true, stored: GB }), account("b", { in_pool: true, quota: 20 * GB, stored: 5 * GB }), account("c")],
      "GET /api/pool": { exists: true, name: "home", health: "healthy", degraded_blocks: 0, last_snapshot: "2026-11-26T10:00:00Z" },
      "GET /api/volumes": [{ name: "media", profile: "single", quota: 0, used: GB, free: 9 * GB, created: "" }],
      "GET /api/groups": [],
      "GET /api/shares": [{ name: "s" }],
    });
    render(<Dashboard />);
    expect(await screen.findByText("Healthy")).toBeInTheDocument();
    expect(screen.queryByText("Getting started")).not.toBeInTheDocument();
    expect(screen.getByText("75.0 GB")).toBeInTheDocument(); // 60 GB free in a, plus b's 15 GB left under its limit
    expect(screen.getByText(/Pool “home” · 2 accounts · 1 volume/)).toBeInTheDocument();
    expect(screen.getByText(/Last check never/)).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "media" })).toHaveAttribute("href", "#/files/media");
    expect(screen.getByRole("link", { name: "Browse files" })).toHaveAttribute("href", "#/files/media");
  });

  it("guides a new NAS through setup", async () => {
    fakeServer({ "GET /api/accounts": [account("a")], "GET /api/pool": { exists: false }, "GET /api/volumes": [], "GET /api/groups": [],
      "GET /api/shares": [] });
    render(<Dashboard />);
    expect(await screen.findByText("Getting started")).toBeInTheDocument();
    expect(screen.getByText("1 of 4 steps done")).toBeInTheDocument();
    expect(screen.getByRole("link", { name: "Create pool" })).toHaveAttribute("href", "#/pool");
    expect(screen.getByLabelText("Done")).toBeInTheDocument();
  });
});

describe("All shares in one place (ADR-0064)", () => {
  it("gives one WebDAV address for all of someone's shares", async () => {
    fakeServer({
      "GET /api/me/shares": [
        { name: "films", volume: "", path: "", access: [{ user: "bob", writable: true }], created: "", webdav: "https://nas.example.com/dav/films/" },
        { name: "photos", volume: "", path: "", access: [{ user: "bob", writable: false }], created: "", webdav: "https://nas.example.com/dav/photos/" },
      ],
    });
    const bob: User = { name: "bob", admin: false, created: "", sso: false, share_password: true };
    render(<MyShares user={bob} sftpPort={0} />);
    expect(await screen.findByText("https://nas.example.com/dav/")).toBeInTheDocument();
    expect(screen.getByText("Map this address once as a network drive. Each of your shares is a folder in it.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Copy WebDAV address for all shares" })).toBeInTheDocument();
  });

  it("shows administrators the address on Shares, and nothing with no shares", async () => {
    let shares: object[] = [];
    fakeServer({
      "GET /api/groups": [],
      "GET /api/locks": [],
      "GET /api/shares": () => shares,
      "GET /api/users": [],
      "GET /api/volumes": [{ name: "media", profile: "single", quota: 0, used: 0, free: -1, created: "" }],
    });
    const { unmount } = render(<Shares sftpPort={2222} />);
    expect(await screen.findByText("Share your first folder")).toBeInTheDocument();
    expect(screen.queryByText("All shares in one place")).not.toBeInTheDocument();
    unmount();
    shares = [{ name: "films", volume: "media", path: "/films", access: [], created: "", webdav: "/dav/films/" }];
    render(<Shares sftpPort={2222} />);
    expect(await screen.findByText(`${window.location.origin}/dav/`)).toBeInTheDocument();
    expect(screen.getByText(/Whoever signs in sees each share they can use/)).toBeInTheDocument();
  });
});
