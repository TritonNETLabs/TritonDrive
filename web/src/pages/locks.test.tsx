import { describe, expect, it } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { HeldLock } from "../api";
import { apiError, fakeServer } from "../test/fakeServer";
import { Shares, lockKind, lockedRange } from "./Shares";

// Files in use: administrators see every protocol's locks and release a
// WebDAV or NFS client's (ADR-0030).

const nfsLock: HeldLock = {
  volume: "media", path: "/films/a.mkv", file: 12, protocol: "nfs", owner: "9223372036854775808", holder: "laptop over NFS",
  kind: "exclusive", start: 0, end: 99, since: new Date(Date.now() - 5 * 60000).toISOString(), releasable: true,
};
const smbLock: HeldLock = {
  volume: "media", path: "/docs/b.docx", file: 13, protocol: "smb", owner: "7", holder: "",
  kind: "shared", start: 0, end: -1, since: new Date().toISOString(), releasable: false,
};

const routes = { "GET /api/groups": [], "GET /api/shares": [], "GET /api/users": [], "GET /api/volumes": [] };

describe("Files in use", () => {
  it("describes locks", () => {
    expect(lockedRange({ start: 0, end: -1 })).toBe("Whole file");
    expect(lockedRange({ start: 4096, end: -1 })).toBe(`From byte ${(4096).toLocaleString()} on`);
    expect(lockedRange({ start: 3, end: 3 })).toBe("Byte 3");
    expect(lockedRange({ start: 0, end: 99 })).toBe("Bytes 0–99");
    expect(lockKind("shared")).toBe("Shared");
    expect(lockKind("write")).toBe("Write lock");
    expect(lockKind("other")).toBe("other");
  });

  it("lists locks and releases a client's", async () => {
    let held = [nfsLock, smbLock];
    const calls = fakeServer({
      ...routes,
      "GET /api/locks": () => held,
      "POST /api/locks/release": () => {
        held = [smbLock];
      },
    });
    render(<Shares sftpPort={0} nfsPort={2049} smb />);
    const table = await screen.findByRole("table", { name: "Locks" });
    const [, nfs, smb] = within(table).getAllByRole("row");
    expect(within(nfs).getByText("media:/films/a.mkv")).toBeInTheDocument();
    expect(within(nfs).getByText("laptop over NFS")).toBeInTheDocument();
    expect(within(nfs).getByText("Exclusive · Bytes 0–99")).toBeInTheDocument();
    expect(within(nfs).getByText("5 min ago")).toBeInTheDocument();
    expect(within(smb).getByText("A client over SMB")).toBeInTheDocument();
    expect(within(smb).getByText("Shared · Whole file")).toBeInTheDocument();
    // SMB clients' locks are Samba's: no release.
    expect(within(smb).queryByRole("button")).toBeNull();

    const user = userEvent.setup();
    await user.click(within(nfs).getByRole("button", { name: "Release the lock on /films/a.mkv" }));
    const confirm = screen.getByRole("dialog", { name: "Release the lock on /films/a.mkv?" });
    expect(within(confirm).getByText(/laptop over NFS loses its lock/)).toBeInTheDocument();
    await user.click(within(confirm).getByRole("button", { name: "Release lock" }));
    await waitFor(() => expect(screen.queryByText("media:/films/a.mkv")).toBeNull());
    expect(calls.find((c) => c.method === "POST")?.body).toEqual({ file: 12, protocol: "nfs", owner: "9223372036854775808" });
  });

  it("says when nothing is locked, and shows a failed release", async () => {
    let held: HeldLock[] = [];
    fakeServer({
      ...routes,
      "GET /api/locks": () => held,
      "POST /api/locks/release": () => apiError(404, "nfs: no lock", "not_found"),
    });
    render(<Shares sftpPort={0} />);
    expect(await screen.findByText("No files are locked right now.")).toBeInTheDocument();
    held = [nfsLock];
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Refresh" }));
    await user.click(await screen.findByRole("button", { name: "Release the lock on /films/a.mkv" }));
    const confirm = screen.getByRole("dialog", { name: "Release the lock on /films/a.mkv?" });
    await user.click(within(confirm).getByRole("button", { name: "Release lock" }));
    expect(await within(confirm).findByText("nfs: no lock")).toBeInTheDocument();
  });
});
