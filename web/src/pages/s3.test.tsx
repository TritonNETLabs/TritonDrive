import { describe, expect, it } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { BucketPlace, ObjectLock, S3Key, Share, User, Volume } from "../api";
import { ToastProvider } from "../components";
import { fakeServer } from "../test/fakeServer";
import { MyShares } from "./MyShares";
import { BucketsSetting, PublicBucketsSetting } from "./S3Keys";
import { Shares, strictBucketName } from "./Shares";

const bob: User = { name: "bob", admin: false, created: "", sso: false, share_password: true };
const endpoint = "https://nas.example.com:9000";

describe("S3 (ADR-0032)", () => {
  it("makes a key whose secret is shown once, lists keys, and deletes one after asking", async () => {
    let keys: S3Key[] = [{ access_key: "TDOLDKEY", user: "bob", name: "laptop", created: "", last_used: new Date().toISOString() }];
    const calls = fakeServer({
      "GET /api/me/shares": [],
      "GET /api/me/s3-keys": () => keys,
      "POST /api/me/s3-keys": (b: unknown) => {
        const made = { access_key: "TDNEWKEY", user: "bob", name: (b as { name: string }).name, created: "", secret: "the-secret-shown-once" };
        keys = [...keys, made];
        return made;
      },
      "DELETE /api/me/s3-keys/TDOLDKEY": () => {
        keys = keys.filter((k) => k.access_key !== "TDOLDKEY");
        return undefined;
      },
    });
    render(<MyShares user={bob} sftpPort={0} s3={endpoint} />);
    const table = await screen.findByRole("table", { name: "S3 access keys" });
    expect(within(table).getByText("TDOLDKEY")).toBeInTheDocument();
    expect(within(table).getByText(/^Used /)).toBeInTheDocument();
    expect(screen.getByText(endpoint)).toBeInTheDocument();

    const user = userEvent.setup();
    const make = screen.getByRole("button", { name: "Make a key" });
    expect(make).toBeDisabled();
    await user.type(screen.getByLabelText("Key name"), "backups");
    await user.click(make);
    expect(await screen.findByText("the-secret-shown-once")).toBeInTheDocument();
    expect(screen.getByText("New key: backups")).toBeInTheDocument();
    expect(calls.find((c) => c.method === "POST")?.body).toEqual({ name: "backups" });
    expect(await within(screen.getByRole("table", { name: "S3 access keys" })).findByText("Never used")).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Delete key laptop" }));
    const confirm = screen.getByRole("dialog", { name: "Delete the key laptop?" });
    expect(within(confirm).getByText(/stop working at once/)).toBeInTheDocument();
    await user.click(within(confirm).getByRole("button", { name: "Delete key" }));
    await waitFor(() => expect(screen.queryByText("TDOLDKEY")).not.toBeInTheDocument());
    expect(calls.map((c) => `${c.method} ${c.path}`)).toContain("DELETE /api/me/s3-keys/TDOLDKEY");
  });

  it("hides S3 keys when S3 is off", async () => {
    fakeServer({ "GET /api/me/shares": [] });
    render(<MyShares user={bob} sftpPort={0} />);
    expect(await screen.findByText("Nothing is shared with you yet")).toBeInTheDocument();
    expect(screen.queryByText("S3 access keys")).not.toBeInTheDocument();
  });

  it("shows the endpoint and bucket in How to connect, and warns of names strict tools refuse", async () => {
    fakeServer({
      "GET /api/me/shares": [
        { name: "films", volume: "", path: "", access: [], created: "", webdav: "/dav/films/", s3: endpoint },
        { name: "Old_Photos", volume: "", path: "", access: [], created: "", webdav: "/dav/Old_Photos/", s3: endpoint },
      ],
      "GET /api/me/s3-keys": [],
    });
    render(<MyShares user={bob} sftpPort={0} s3={endpoint} />);
    const user = userEvent.setup();
    await user.click(within(await screen.findByRole("article", { name: "films" })).getByRole("button", { name: "How to connect" }));
    let connect = screen.getByRole("dialog", { name: "Connect to films" });
    expect(within(connect).getByText(`aws --endpoint-url ${endpoint} s3 ls s3://films/`)).toBeInTheDocument();
    expect(within(connect).queryByText(/Some tools refuse/)).not.toBeInTheDocument();
    await user.click(within(connect).getByRole("button", { name: "Close" }));
    await user.click(within(screen.getByRole("article", { name: "Old_Photos" })).getByRole("button", { name: "How to connect" }));
    connect = screen.getByRole("dialog", { name: "Connect to Old_Photos" });
    expect(within(connect).getByText(/Some tools refuse/)).toBeInTheDocument();
  });

  it("lets an administrator manage a user's keys", async () => {
    const calls = fakeServer({
      "GET /api/shares": [],
      "GET /api/users": [bob],
      "GET /api/volumes": [],
      "GET /api/groups": [],
      "GET /api/locks": [],
      "GET /api/users/bob/s3-keys": [],
      "POST /api/users/bob/s3-keys": { access_key: "TDBOBKEY", user: "bob", name: "nas-backup", created: "", secret: "bobs-secret" },
    });
    render(<Shares sftpPort={0} s3={endpoint} />);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "Actions for bob" }));
    await user.click(screen.getByRole("menuitem", { name: "S3 access keys" }));
    const dialog = screen.getByRole("dialog", { name: "S3 access keys of bob" });
    await user.type(within(dialog).getByLabelText("Key name"), "nas-backup");
    await user.click(within(dialog).getByRole("button", { name: "Make a key" }));
    expect(await within(dialog).findByText("bobs-secret")).toBeInTheDocument();
    expect(calls.find((c) => c.method === "POST")?.path).toBe("/api/users/bob/s3-keys");
  });

  it("knows which share names strict S3 tools accept as buckets", () => {
    for (const ok of ["films", "my-photos", "a.b.c", "abc"]) expect(strictBucketName(ok)).toBe(true);
    for (const bad of ["ab", "Films", "old_photos", "-x-", "x".repeat(64)]) expect(strictBucketName(bad)).toBe(false);
  });
});

describe("Buckets made over S3 (ADR-0072)", () => {
  const family = { name: "family", profile: "standard", quota: 0, used: 0, free: 0, created: "", snapshots: {} } as unknown as Volume;

  it("lets an administrator choose where new buckets go, or stop them", async () => {
    let place: BucketPlace = { volume: "", folder: "/" };
    const calls = fakeServer({
      "GET /api/settings/buckets": () => place,
      "GET /api/volumes": [family],
      "PUT /api/settings/buckets": (b: unknown) => {
        place = b as BucketPlace;
        return place;
      },
    });
    render(<BucketsSetting />);
    const user = userEvent.setup();
    const save = await screen.findByRole("button", { name: "Save" });
    expect(save).toBeDisabled();
    expect(screen.queryByLabelText("Folder")).not.toBeInTheDocument();
    await user.selectOptions(screen.getByLabelText("Volume"), "family");
    const folder = screen.getByLabelText("Folder");
    await user.clear(folder);
    await user.type(folder, "/s3");
    await user.click(save);
    await waitFor(() => expect(calls.find((c) => c.method === "PUT")?.body).toEqual({ volume: "family", folder: "/s3" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Save" })).toBeDisabled());

    await user.selectOptions(screen.getByLabelText("Volume"), "");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls.filter((c) => c.method === "PUT").at(-1)?.body).toEqual({ volume: "", folder: "/" }));
  });

  it("lets an administrator allow a user to make buckets, and shows who made one", async () => {
    let users: User[] = [bob];
    const photos: Share = { name: "photos", volume: "family", path: "/s3/photos", access: [{ user: "bob", writable: true }], created: "", webdav: "/dav/photos", maker: "bob" };
    const calls = fakeServer({
      "GET /api/shares": [photos],
      "GET /api/users": () => users,
      "GET /api/volumes": [family],
      "GET /api/groups": [],
      "GET /api/locks": [],
      "PATCH /api/users/bob": (b: unknown) => {
        users = [{ ...bob, ...(b as Partial<User>) }];
        return undefined;
      },
    });
    render(<Shares sftpPort={0} s3={endpoint} />);
    expect(await screen.findByText("Bucket made by bob with S3")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Actions for bob" }));
    await user.click(screen.getByRole("menuitem", { name: "Let make buckets over S3" }));
    await waitFor(() => expect(calls.find((c) => c.method === "PATCH")?.body).toEqual({ buckets: true }));
    expect(await screen.findByText("Makes buckets")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Actions for bob" }));
    expect(screen.getByRole("menuitem", { name: "Stop making buckets over S3" })).toBeInTheDocument();
  });

  it("says which shares keep versions over S3", async () => {
    const share = (name: string, versioning?: "Enabled" | "Suspended"): Share => ({
      name, volume: "family", path: "/" + name, access: [], created: "", webdav: "/dav/" + name, versioning,
    });
    fakeServer({
      "GET /api/shares": [share("kept", "Enabled"), share("paused", "Suspended"), share("plain")],
      "GET /api/users": [],
      "GET /api/volumes": [family],
      "GET /api/groups": [],
      "GET /api/locks": [],
    });
    render(<Shares sftpPort={0} s3={endpoint} />);
    expect(await screen.findByText("S3 keeps earlier versions")).toBeInTheDocument();
    expect(screen.getByText("S3 versions paused: the ones kept stay")).toBeInTheDocument();
    expect(screen.getAllByText(/S3 keeps|S3 versions/)).toHaveLength(2);
  });

  it("lets an administrator turn public buckets on and off", async () => {
    let on = false;
    const calls = fakeServer({
      "GET /api/settings/public-buckets": () => ({ on }),
      "PUT /api/settings/public-buckets": (b: unknown) => {
        on = (b as { on: boolean }).on;
        return { on };
      },
    });
    render(
      <ToastProvider>
        <PublicBucketsSetting />
      </ToastProvider>,
    );
    const user = userEvent.setup();
    const box = await screen.findByRole("checkbox", { name: /Let a bucket be read by anyone, without a key/ });
    expect(box).not.toBeChecked();
    await user.click(box);
    await waitFor(() => expect(calls.find((c) => c.method === "PUT")?.body).toEqual({ on: true }));
    expect(await screen.findByText("Public buckets are on")).toBeInTheDocument();
    await waitFor(() => expect(box).toBeChecked());
  });

  it("says which buckets have a policy, and which anyone can read", async () => {
    const share = (name: string, policy?: boolean, pub?: boolean): Share => ({
      name, volume: "family", path: "/" + name, access: [], created: "", webdav: "/dav/" + name, policy, public: pub,
    });
    fakeServer({
      "GET /api/shares": [share("site", true, true), share("closed", true), share("plain")],
      "GET /api/users": [],
      "GET /api/volumes": [family],
      "GET /api/groups": [],
      "GET /api/locks": [],
    });
    render(<Shares sftpPort={0} s3={endpoint} />);
    expect(await screen.findByText("Its S3 policy lets anyone read it without a key, while public buckets are on")).toBeInTheDocument();
    expect(screen.getByText("Its S3 policy limits what can be done in it")).toBeInTheDocument();
    expect(screen.getAllByText(/Its S3 policy/)).toHaveLength(2);
  });

  it("says which buckets clear out old files by lifecycle rules", async () => {
    const share = (name: string, lifecycle_rules?: number): Share => ({
      name, volume: "family", path: "/" + name, access: [], created: "", webdav: "/dav/" + name, lifecycle_rules,
    });
    fakeServer({
      "GET /api/shares": [share("logs", 1), share("backups", 3), share("plain")],
      "GET /api/users": [],
      "GET /api/volumes": [family],
      "GET /api/groups": [],
      "GET /api/locks": [],
    });
    render(<Shares sftpPort={0} s3={endpoint} />);
    expect(await screen.findByText("S3 clears out old files by 1 rule")).toBeInTheDocument();
    expect(screen.getByText("S3 clears out old files by 3 rules")).toBeInTheDocument();
    expect(screen.getAllByText(/S3 clears out/)).toHaveLength(2);
  });

  it("says which buckets lock files, and lets an administrator lift governance locks", async () => {
    const share = (name: string, object_lock?: ObjectLock): Share => ({
      name, volume: "family", path: "/" + name, access: [], created: "", webdav: "/dav/" + name, versioning: object_lock && "Enabled", object_lock,
    });
    const calls = fakeServer({
      "GET /api/shares": [share("vault", {}), share("month", { mode: "COMPLIANCE", days: 30 }), share("year", { mode: "GOVERNANCE", years: 1 }), share("plain")],
      "GET /api/users": [],
      "GET /api/volumes": [family],
      "GET /api/groups": [],
      "GET /api/locks": [],
      "POST /api/shares/year/lift-governance": { lifted: 3 },
    });
    render(
      <ToastProvider>
        <Shares sftpPort={0} s3={endpoint} />
      </ToastProvider>,
    );
    expect(await screen.findByText("S3 can lock its files")).toBeInTheDocument();
    expect(screen.getByText("S3 locks new files for 30 days, in compliance mode")).toBeInTheDocument();
    expect(screen.getByText("S3 locks new files for 1 year, in governance mode")).toBeInTheDocument();

    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Actions for year" }));
    await user.click(screen.getByRole("menuitem", { name: "Lift governance locks" }));
    expect(screen.getByText(/Files in compliance mode, and files on legal hold, stay locked/)).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Lift locks" }));
    await waitFor(() => expect(calls.some((c) => c.method === "POST" && c.path === "/api/shares/year/lift-governance")).toBe(true));
    expect(await screen.findByText("Unlocked 3 files in “year”")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Actions for plain" }));
    expect(screen.getByRole("menuitem", { name: "Delete share" })).toBeInTheDocument();
    expect(screen.queryByRole("menuitem", { name: "Lift governance locks" })).not.toBeInTheDocument();
  });

  it("tells a user who may make buckets that they can", async () => {
    fakeServer({ "GET /api/me/shares": [], "GET /api/me/s3-keys": [] });
    render(<MyShares user={{ ...bob, buckets: true }} sftpPort={0} s3={endpoint} />);
    expect(await screen.findByText(/You can also make buckets with these tools/)).toBeInTheDocument();
  });
});
