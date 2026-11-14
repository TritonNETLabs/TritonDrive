import { describe, expect, it } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { Disk, DiskMachine, Volume } from "../api";
import { apiError, fakeServer } from "../test/fakeServer";
import { Disks, diskSize, shortHost } from "./Disks";

const host = "nqn.2014-08.org.nvmexpress:uuid:6f1c2a9e-0d4b-4c41-9b1e-1a2b3c4d5e6f";
const nqn = "nqn.2014-08.org.nvmexpress:uuid:0e7d4f1a-8b2c-4d3e-a5f6-778899aabbcc";
const family = { name: "family", profile: "mirror", quota: 0, used: 0, free: -1, created: "" } as unknown as Volume;
const secret = { ...family, name: "secret", private: true } as Volume;
const vm: Disk = {
  name: "vm",
  volume: "family",
  size: 64 * 1024 ** 3,
  nqn,
  machines: [{ host, network: "192.168.1.20/32" }],
  created: new Date().toISOString(),
  user: { host, address: "192.168.1.20", since: new Date().toISOString(), queues: 4 },
  connect: `nvme connect -t tcp -a nas.example.com -s 4420 -n ${nqn}`,
};

describe("Disks (ADR-0056)", () => {
  it("lists disks with their machines, who uses each and how to connect", async () => {
    fakeServer({ "GET /api/disks": [vm, { ...vm, name: "db", machines: [], user: undefined }], "GET /api/volumes": [family] });
    render(<Disks nvmePort={4420} />);
    const card = await screen.findByRole("article", { name: "vm" });
    expect(within(card).getByText("64.0 GB in family")).toBeInTheDocument();
    expect(within(card).getByText("In use by 192.168.1.20")).toBeInTheDocument();
    expect(within(card).getByText(/192\.168\.1\.20\/32 · 6f1c2a9e…4d5e6f/)).toBeInTheDocument();
    expect(within(card).getByText(`sudo ${vm.connect}`)).toBeInTheDocument();
    const db = screen.getByRole("article", { name: "db" });
    expect(within(db).getByText("Not in use")).toBeInTheDocument();
    expect(within(db).getByText(/no machine can connect/)).toBeInTheDocument();
    expect(screen.queryByText("Disks are off on this TritonDrive.")).not.toBeInTheDocument();

    const user = userEvent.setup();
    await user.click(within(card).getByRole("button", { name: "How to connect" }));
    const how = screen.getByRole("dialog", { name: "Connect to vm" });
    expect(within(how).getByText(`sudo nvme disconnect -n ${nqn}`)).toBeInTheDocument();
    expect(within(how).getByText("cat /etc/nvme/hostnqn")).toBeInTheDocument();
  });

  it("makes a disk of a size rounded to whole MiB, for the machines listed", async () => {
    let made: unknown;
    const calls = fakeServer({
      "GET /api/disks": () => (made ? [vm] : []),
      "GET /api/volumes": [family, secret],
      "POST /api/disks": (b: unknown) => {
        made = b;
        return vm;
      },
    });
    render(<Disks nvmePort={4420} />);
    const user = userEvent.setup();
    await screen.findByText("Make your first disk");
    await user.click(screen.getAllByRole("button", { name: "Make a disk" })[0]);
    const dialog = screen.getByRole("dialog", { name: "Make a disk" });
    await user.type(within(dialog).getByLabelText(/Disk name/), "vm");
    const size = within(dialog).getByLabelText("Size");
    await user.clear(size);
    await user.type(size, "lots");
    expect(within(dialog).getByRole("button", { name: "Make disk" })).toBeDisabled();
    await user.clear(size);
    await user.type(size, "1.0001 GB");
    expect(within(dialog).getByText(/1\.00 GB\. It can't change later\./)).toBeInTheDocument();
    await user.selectOptions(within(dialog).getByLabelText("Volume"), "secret");
    expect(within(dialog).getByText(/This volume is private/)).toBeInTheDocument();
    await user.selectOptions(within(dialog).getByLabelText("Volume"), "family");
    await user.type(within(dialog).getByLabelText("Machine's NVMe name"), host);
    await user.type(within(dialog).getByLabelText("Address"), "192.168.1.20");
    await user.click(within(dialog).getByRole("button", { name: "Add" }));
    await user.type(within(dialog).getByLabelText("Address"), "10.0.0.0/8");
    await user.click(within(dialog).getByRole("button", { name: "Add" }));
    await user.click(within(dialog).getByRole("button", { name: "Remove 10.0.0.0/8 any machine" }));
    await user.click(within(dialog).getByRole("button", { name: "Make disk" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    const machines: DiskMachine[] = [{ host, network: "192.168.1.20" }];
    expect(calls.find((c) => c.method === "POST")?.body).toEqual({ name: "vm", volume: "family", size: 1025 * 1024 ** 2, machines });
    expect(await screen.findByRole("article", { name: "vm" })).toBeInTheDocument();
  });

  it("changes a disk's machines, and shows why a disk in use is not deleted", async () => {
    const calls = fakeServer({
      "GET /api/disks": [vm],
      "GET /api/volumes": [family],
      "PUT /api/disks/vm": (b: unknown) => ({ ...vm, machines: (b as { machines: DiskMachine[] }).machines }),
      "DELETE /api/disks/vm": () => apiError(409, "disk vm is in use by a machine at 192.168.1.20; disconnect it there first", "conflict"),
    });
    render(<Disks nvmePort={4420} />);
    const user = userEvent.setup();
    const card = await screen.findByRole("article", { name: "vm" });
    await user.click(within(card).getByRole("button", { name: "Actions for vm" }));
    await user.click(screen.getByRole("menuitem", { name: "Change machines" }));
    const dialog = screen.getByRole("dialog", { name: "Machines for vm" });
    await user.click(within(dialog).getByRole("button", { name: `Remove 192.168.1.20/32 ${host}` }));
    await user.type(within(dialog).getByLabelText("Address"), "192.168.1.21");
    await user.click(within(dialog).getByRole("button", { name: "Add" }));
    await user.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(calls.find((c) => c.method === "PUT")?.body).toEqual({ machines: [{ host: "", network: "192.168.1.21" }] });

    await user.click(within(card).getByRole("button", { name: "Actions for vm" }));
    await user.click(screen.getByRole("menuitem", { name: "Delete disk" }));
    const confirm = screen.getByRole("dialog", { name: "Delete disk vm?" });
    expect(within(confirm).getByText(/can't be undone/)).toBeInTheDocument();
    await user.click(within(confirm).getByRole("button", { name: "Delete disk" }));
    expect(await within(confirm).findByText(/disconnect it there first/)).toBeInTheDocument();
  });

  it("says when disks are off, and asks for a volume first", async () => {
    fakeServer({ "GET /api/disks": [], "GET /api/volumes": [] });
    render(<Disks />);
    expect(await screen.findByText("Disks are off on this TritonDrive.")).toBeInTheDocument();
    expect(await screen.findByText("Create a volume first")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Make a disk" })).toBeDisabled();
  });

  it("reads sizes and shortens machine names", () => {
    expect(diskSize("100 GB")).toBe(100 * 1024 ** 3);
    expect(diskSize("1.5 MB")).toBe(2 * 1024 ** 2);
    expect(diskSize("")).toBeNull();
    expect(diskSize("big")).toBeNull();
    expect(shortHost("")).toBe("any machine");
    expect(shortHost(host)).toBe("6f1c2a9e…4d5e6f");
    expect(shortHost("nqn.2020-01.lan:web1")).toBe("web1");
  });
});
