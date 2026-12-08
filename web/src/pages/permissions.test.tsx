import { describe, expect, it } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { fakeServer } from "../test/fakeServer";
import { Files } from "./Files";
import { Shares } from "./Shares";
import { appliesOf, rightsLabel, rights } from "./Permissions";

async function pick(user: ReturnType<typeof userEvent.setup>, menu: string, item: string) {
  await user.click(screen.getByRole("button", { name: menu }));
  await user.click(within(screen.getByRole("menu")).getByRole("menuitem", { name: item }));
}

const users = [
  { name: "admin", admin: true, created: "", sso: false, share_password: true, uid: 100001 },
  { name: "bob", admin: false, created: "", sso: false, share_password: true, uid: 100002 },
];

describe("Permissions (ADR-0026)", () => {
  it("names rights and where entries apply as Windows does", () => {
    expect(rightsLabel(rights.full)).toBe("Full control");
    expect(rightsLabel(rights.readExecute)).toBe("Read & execute");
    expect(rightsLabel(0x80000)).toBe("Special (0x80000)");
    expect(appliesOf({ type: "allow", kind: "everyone", rights: 1, files: true, folders: true })).toBe("all");
    expect(appliesOf({ type: "allow", kind: "everyone", rights: 1, files: true, inherit_only: true })).toBe("files");
    expect(appliesOf({ type: "allow", kind: "everyone", rights: 1 })).toBe("this");
  });

  it("shows owners in the file browser and edits a folder's permissions", async () => {
    const calls = fakeServer({
      "GET /api/files/media": [
        { name: "docs", size: 0, dir: true, mode: "drwxr-x---", modified: "2026-11-20T10:00:00Z", owner: "bob", group: "staff", acl: true },
        { name: "free.txt", size: 3, dir: false, mode: "-rw-r--r--", modified: "2026-11-20T10:00:00Z" },
      ],
      "GET /api/files/media/permissions": {
        owner: { id: 100002, name: "bob" },
        group: { id: 200001, name: "staff" },
        acl: {
          protected: false,
          entries: [
            { type: "allow", kind: "user", id: 100002, name: "bob", rights: rights.full, files: true, folders: true },
            { type: "allow", kind: "group", id: 200001, name: "staff", rights: rights.readExecute, files: true, folders: true, inherited: true },
            { type: "allow", kind: "user", id: 100077, rights: rights.read },
          ],
        },
      },
      "GET /api/users": users,
      "GET /api/groups": [{ name: "staff", gid: 200001, members: ["bob"], created: "" }],
      "PUT /api/files/media/permissions": undefined,
    });
    render(<Files volume="media" path="/" />);
    await screen.findByRole("link", { name: "docs" });
    const row = screen.getByRole("link", { name: "docs" }).closest("tr")!;
    expect(within(row).getByText("bob")).toBeInTheDocument();
    expect(within(row).getByLabelText("Has permissions of its own")).toBeInTheDocument();
    const user = userEvent.setup();
    await pick(user, "Actions for docs", "Permissions");
    const dialog = await screen.findByRole("dialog", { name: "Permissions of docs" });
    await within(dialog).findByRole("table", { name: "Permission entries" });
    expect(within(dialog).getByText("Deleted user #100077")).toBeInTheDocument();
    expect(within(dialog).getByText("inherited")).toBeInTheDocument();
    // Staff may modify now, the deleted user's entry goes, everyone may
    // read files only, and the owner becomes admin.
    await user.selectOptions(within(dialog).getByLabelText("Rights of entry 2"), String(rights.modify));
    await user.click(within(dialog).getByRole("button", { name: "Remove entry 3" }));
    await user.click(within(dialog).getByRole("button", { name: "Add entry" }));
    await user.selectOptions(within(dialog).getByLabelText("Rights of entry 3"), String(rights.read));
    await user.selectOptions(within(dialog).getByLabelText("Where entry 3 applies"), "files");
    await user.selectOptions(within(dialog).getByLabelText("Owner"), "admin");
    await user.click(within(dialog).getByRole("checkbox", { name: /Replace the permissions of everything inside/ }));
    await user.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(calls.find((c) => c.method === "PUT")?.body).toEqual({
        owner: "admin",
        group: "staff",
        acl: {
          protected: false,
          entries: [
            { type: "allow", kind: "user", id: 100002, name: "bob", rights: rights.full, files: true, folders: true },
            { type: "allow", kind: "group", id: 200001, name: "staff", rights: rights.modify, files: true, folders: true, inherited: false },
            { type: "allow", kind: "everyone", rights: rights.read, files: true, folders: false, inherit_only: true, inherited: false },
          ],
        },
        replace_below: true,
      }),
    );
    expect(calls.find((c) => c.method === "PUT")?.path).toBe("/api/files/media/permissions?path=%2Fdocs");
  });

  it("gives a file without permissions some, and takes them away", async () => {
    const calls = fakeServer({
      "GET /api/files/media": [{ name: "free.txt", size: 3, dir: false, mode: "-rw-r--r--", modified: "2026-11-20T10:00:00Z" }],
      "GET /api/files/media/permissions": { owner: null, group: null, acl: null },
      "GET /api/users": users,
      "GET /api/groups": [],
      "PUT /api/files/media/permissions": undefined,
    });
    render(<Files volume="media" path="/" />);
    await screen.findByRole("link", { name: "free.txt" });
    const user = userEvent.setup();
    await pick(user, "Actions for free.txt", "Permissions");
    const dialog = await screen.findByRole("dialog", { name: "Permissions of free.txt" });
    expect(await within(dialog).findByText("No permissions of its own")).toBeInTheDocument();
    expect(within(dialog).queryByLabelText(/Replace the permissions/)).toBeNull();
    await user.click(within(dialog).getByRole("button", { name: "Add permissions" }));
    await user.selectOptions(within(dialog).getByLabelText("Who entry 1 is for"), "user:bob");
    await user.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(calls.find((c) => c.method === "PUT")?.body).toEqual({
        owner: "",
        group: "",
        acl: { protected: false, entries: [{ type: "allow", kind: "user", name: "bob", rights: rights.readExecute, files: false, folders: false, inherited: false }] },
        replace_below: false,
      }),
    );
  });

  it("manages groups, and NFS clients acting as a user", async () => {
    let groups = [{ name: "staff", gid: 200001, members: ["bob"], created: "" }];
    const share = {
      name: "films", volume: "media", path: "/films", access: [], created: "", webdav: "/dav/films/",
      nfs: "nfs://nas:2049/films", nfs_clients: [{ network: "192.168.1.0/24", writable: false, user: "bob" }],
    };
    const calls = fakeServer({
      "GET /api/groups": () => groups,
      "GET /api/shares": [share],
      "GET /api/users": users,
      "GET /api/volumes": [{ name: "media", profile: "single", quota: 0, used: 0, free: -1, created: "" }],
      "POST /api/groups": (b: unknown) => {
        const g = { ...(b as { name: string; members: string[] }), gid: 200002, created: "" };
        groups = [...groups, g];
        return g;
      },
      "PUT /api/groups/staff": (b: unknown) => ({ ...groups[0], ...(b as object) }),
      "DELETE /api/groups/staff": undefined,
      "PUT /api/shares/films": (b: unknown) => ({ ...share, ...(b as object) }),
    });
    render(<Shares sftpPort={0} nfsPort={2049} />);
    const card = await screen.findByRole("article", { name: "films" });
    expect(within(card).getByText(/192\.168\.1\.0\/24 · read only · as bob/)).toBeInTheDocument();
    expect(await screen.findByText("staff")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Add group" }));
    const add = screen.getByRole("dialog", { name: "Add group" });
    await user.type(within(add).getByLabelText(/Name/), "ops");
    await user.click(within(add).getByRole("checkbox", { name: "admin" }));
    await user.click(within(add).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls.find((c) => c.method === "POST")?.body).toEqual({ name: "ops", members: ["admin"] }));
    await pick(user, "Actions for group staff", "Edit members");
    const edit = screen.getByRole("dialog", { name: "Members of staff" });
    await user.click(within(edit).getByRole("checkbox", { name: "bob" }));
    await user.click(within(edit).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(calls.find((c) => c.method === "PUT" && c.path === "/api/groups/staff")?.body).toEqual({ members: [] }));
    await pick(user, "Actions for group staff", "Delete group");
    await user.click(screen.getByRole("button", { name: "Delete group" }));
    await waitFor(() => expect(calls.some((c) => c.method === "DELETE" && c.path === "/api/groups/staff")).toBe(true));

    await pick(user, "Actions for films", "Edit share");
    const dialog = screen.getByRole("dialog", { name: "Edit share films" });
    await user.selectOptions(within(dialog).getByLabelText("User NFS clients in 192.168.1.0/24 act as"), "");
    await user.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(calls.find((c) => c.method === "PUT" && c.path === "/api/shares/films")?.body).toEqual({
        volume: "media", path: "/films", access: [], nfs_clients: [{ network: "192.168.1.0/24", writable: false }], smb_no_caching: false, nfs_wait: false, links: false,
      }),
    );
  });
});
