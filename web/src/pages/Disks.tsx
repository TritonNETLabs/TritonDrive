import { type FormEvent, useState } from "react";
import { Database, HardDrive, Network, Pencil, Plug, Plus, Terminal, Trash2 } from "lucide-react";
import { api, type Disk, type DiskMachine, type Volume } from "../api";
import { formatAgo, formatBytes, parseSize } from "../format";
import { Alert, Badge, Button, CopyField, Confirm, Empty, ErrorBanner, LinkButton, Loading, Menu, Modal, PageHeader, SelectField, TextField, useAction, useLoad, useToast } from "../components";

const MiB = 1 << 20;

/** shortHost shortens a host NQN for a badge: its last part. */
export function shortHost(host: string) {
  if (!host) return "any machine";
  const tail = host.split(":").pop() ?? host;
  return tail.length > 18 ? tail.slice(0, 8) + "…" + tail.slice(-6) : tail;
}

/** diskSize reads a disk size as typed, rounded up to whole MiB: null if it
 * is not a size. */
export function diskSize(text: string): number | null {
  const n = parseSize(text);
  if (n === null || n <= 0) return null;
  return Math.ceil(n / MiB) * MiB;
}

/** Disks manages disks: space in a volume that one machine uses as a disk
 * of its own, over NVMe/TCP (ADR-0056). */
export function Disks({ nvmePort = 0 }: { nvmePort?: number }) {
  const disks = useLoad(() => api.disks());
  const volumes = useLoad(() => api.volumes());
  const [making, setMaking] = useState(false);
  const [editing, setEditing] = useState<Disk | null>(null);
  const [deleting, setDeleting] = useState<Disk | null>(null);
  const [connecting, setConnecting] = useState<Disk | null>(null);
  const toast = useToast();

  const create = (
    <Button variant="primary" icon={Plus} onClick={() => setMaking(true)} disabled={!volumes.data?.length}>
      Make a disk
    </Button>
  );
  return (
    <>
      <PageHeader
        title="Disks"
        subtitle="A disk is space in a volume that one machine uses as a disk of its own, over NVMe/TCP. The machine makes its own file system on it, like on a new disk. Use it for databases and virtual machines that need a real disk."
        actions={create}
      />
      {nvmePort === 0 && (
        <Alert tone="warn" title="Disks are off on this TritonDrive.">
          Machines can't connect to disks until it serves NVMe/TCP. The operations guide says how to turn it on.
        </Alert>
      )}
      <ErrorBanner error={disks.error} />
      {!disks.data && !disks.error && <Loading rows={2} />}
      {volumes.data?.length === 0 && (
        <Empty icon={Database} title="Create a volume first" action={<LinkButton href="#/volumes" variant="primary">Create a volume</LinkButton>}>
          Disks are kept in volumes.
        </Empty>
      )}
      {!!volumes.data?.length && disks.data?.length === 0 && (
        <Empty icon={HardDrive} title="Make your first disk" action={create}>
          Give a Linux server a disk that lives in your storage pool.
        </Empty>
      )}
      {!!disks.data?.length && (
        <div className="grid-auto">
          {disks.data.map((d) => (
            <article key={d.name} className="card item-card" aria-label={d.name}>
              <div className="item-head">
                <div className="tile-icon">
                  <HardDrive size={18} aria-hidden />
                </div>
                <div style={{ flex: 1, minWidth: 0 }}>
                  <div className="item-title truncate">{d.name}</div>
                  <div className="faint small truncate">
                    {formatBytes(d.size)} in {d.volume}
                  </div>
                </div>
                {d.user ? (
                  <Badge tone="ok" dot title={`${d.user.host}, connected ${formatAgo(d.user.since)}`}>
                    In use by {d.user.address}
                  </Badge>
                ) : (
                  <Badge>Not in use</Badge>
                )}
                <Menu
                  label={`Actions for ${d.name}`}
                  items={[
                    { label: "Change machines", icon: Pencil, onSelect: () => setEditing(d) },
                    { label: "Delete disk", icon: Trash2, danger: true, onSelect: () => setDeleting(d) },
                  ]}
                />
              </div>
              <div>
                <div className="fact-label" style={{ marginBottom: 6 }}>
                  Machines that may use it
                </div>
                <div className="row" style={{ flexWrap: "wrap", gap: 6 }}>
                  {d.machines.length === 0 && <span className="muted small">None yet: no machine can connect.</span>}
                  {d.machines.map((m) => (
                    <span key={m.host + " " + m.network} className="badge mono" style={{ height: 26 }} title={m.host || "Any machine in this network"}>
                      <Network size={12} aria-hidden />
                      {m.network} · {shortHost(m.host)}
                    </span>
                  ))}
                </div>
              </div>
              {d.connect && (
                <div>
                  <div className="copy-label">Connect a Linux machine</div>
                  <CopyField value={`sudo ${d.connect}`} label="connect command" />
                </div>
              )}
              <div className="spread">
                <span className="faint small">Made {formatAgo(d.created)}</span>
                <Button size="sm" variant="ghost" icon={Plug} onClick={() => setConnecting(d)}>
                  How to connect
                </Button>
              </div>
            </article>
          ))}
        </div>
      )}
      {making && volumes.data && (
        <DiskDialog
          volumes={volumes.data}
          onClose={() => setMaking(false)}
          onSaved={(name) => {
            setMaking(false);
            toast("ok", `Disk “${name}” made`);
            disks.reload();
          }}
        />
      )}
      {editing && (
        <MachinesDialog
          disk={editing}
          onClose={() => setEditing(null)}
          onSaved={(name) => {
            setEditing(null);
            toast("ok", `Disk “${name}” saved`);
            disks.reload();
          }}
        />
      )}
      {connecting && <ConnectDisk disk={connecting} onClose={() => setConnecting(null)} />}
      {deleting && (
        <Confirm
          title={`Delete disk ${deleting.name}?`}
          confirmLabel="Delete disk"
          onClose={() => setDeleting(null)}
          onConfirm={async () => {
            await api.deleteDisk(deleting.name);
            toast("ok", `Disk “${deleting.name}” deleted`);
            disks.reload();
          }}
        >
          Everything on the disk is deleted. This can't be undone. A disk in use can't be deleted: disconnect it on its machine first.
        </Confirm>
      )}
    </>
  );
}

/** ConnectDisk shows how a Linux machine connects to a disk, and gets off
 * it again. */
function ConnectDisk({ disk, onClose }: { disk: Disk; onClose: () => void }) {
  return (
    <Modal title={`Connect to ${disk.name}`} description="On a Linux machine with nvme-cli installed. Other systems need an NVMe/TCP client of their own." icon={Plug} onClose={onClose}>
      <div className="modal-body stack" style={{ gap: 18, paddingBottom: 20 }}>
        <div>
          <div className="copy-label">1. Find the machine's name</div>
          <CopyField value="cat /etc/nvme/hostnqn" label="host NQN command" />
          <p className="muted small" style={{ marginTop: 8 }}>
            Add it, with the machine's address, to the disk's machines. Only those machines can connect.
          </p>
        </div>
        <div>
          <div className="copy-label">2. Connect</div>
          <CopyField value="sudo modprobe nvme-tcp" label="load command" />
          {disk.connect ? (
            <div style={{ marginTop: 8 }}>
              <CopyField value={`sudo ${disk.connect}`} label="connect command" />
            </div>
          ) : (
            <Alert tone="warn">This TritonDrive doesn't serve NVMe/TCP yet, so there is no address to connect to.</Alert>
          )}
          <p className="muted small" style={{ marginTop: 8 }}>
            The disk shows as a new disk, such as <code>/dev/nvme1n1</code>: <code>sudo nvme list</code> shows which.
          </p>
        </div>
        <div>
          <div className="copy-label">3. The first time only: make a file system</div>
          <CopyField value="sudo mkfs.ext4 /dev/nvme1n1" label="file system command" />
          <p className="muted small" style={{ marginTop: 8 }}>
            Check the disk's name first: this erases the disk you name. Then mount it as usual.
          </p>
        </div>
        <div>
          <div className="copy-label">To stop using it</div>
          <CopyField value={`sudo nvme disconnect -n ${disk.nqn}`} label="disconnect command" />
          <p className="muted small" style={{ marginTop: 8 }}>
            Unmount it first. One machine uses a disk at a time; another can connect once this one has disconnected.
          </p>
        </div>
        <Alert tone="info" title="No passwords.">
          NVMe/TCP has no sign-in and no encryption here. Serve it only on your own network, and list only your own machines.
        </Alert>
      </div>
    </Modal>
  );
}

/** MachinesEditor edits a disk's list of machines. */
function MachinesEditor({ machines, onChange }: { machines: DiskMachine[]; onChange: (m: DiskMachine[]) => void }) {
  const [host, setHost] = useState("");
  const [network, setNetwork] = useState("");
  const add = () => {
    const m = { host: host.trim(), network: network.trim() };
    if (m.network && !machines.some((x) => x.host === m.host && x.network === m.network)) onChange([...machines, m]);
    setHost("");
    setNetwork("");
  };
  return (
    <fieldset>
      <legend>Machines that may use it</legend>
      <p className="muted small" style={{ margin: "0 0 12px" }}>
        A machine is its NVMe name, from <code>/etc/nvme/hostnqn</code>, and its address. Leave the name empty to let any machine at that address in.
      </p>
      {machines.length > 0 && (
        <div className="card" style={{ boxShadow: "none", marginBottom: 10 }}>
          {machines.map((m, i) => (
            <div key={m.host + " " + m.network} className="spread" style={{ padding: "8px 12px", borderTop: i ? "1px solid var(--border)" : undefined }}>
              <span className="stack" style={{ gap: 2, minWidth: 0 }}>
                <span className="mono">{m.network}</span>
                <span className="mono faint small truncate" title={m.host}>
                  {m.host || "any machine"}
                </span>
              </span>
              <Button type="button" size="sm" variant="ghost" icon={Trash2} aria-label={`Remove ${m.network} ${m.host || "any machine"}`} onClick={() => onChange(machines.filter((x) => x !== m))} />
            </div>
          ))}
        </div>
      )}
      <TextField label="Machine's NVMe name" value={host} onChange={setHost} placeholder="nqn.2014-08.org.nvmexpress:uuid:…" mono />
      <div className="row" style={{ gap: 8, alignItems: "flex-end" }}>
        <div style={{ flex: 1 }}>
          <TextField label="Address" value={network} onChange={setNetwork} placeholder="192.168.1.20 or 192.168.1.0/24" mono />
        </div>
        <div style={{ marginBottom: 16 }}>
          <Button type="button" icon={Plus} onClick={add} disabled={!network.trim()}>
            Add
          </Button>
        </div>
      </div>
    </fieldset>
  );
}

/** DiskDialog makes a disk. */
function DiskDialog({ volumes, onClose, onSaved }: { volumes: Volume[]; onClose: () => void; onSaved: (name: string) => void }) {
  const [name, setName] = useState("");
  const [volume, setVolume] = useState(volumes[0]?.name ?? "");
  const [size, setSize] = useState("100 GB");
  const [machines, setMachines] = useState<DiskMachine[]>([]);
  const act = useAction();
  const bytes = diskSize(size);
  const vol = volumes.find((v) => v.name === volume);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const n = name.trim();
    if (bytes === null) return;
    if (await act.run(() => api.createDisk({ name: n, volume, size: bytes, machines }))) onSaved(n);
  };
  return (
    <Modal title="Make a disk" description="Space in a volume that one machine uses as a disk of its own." icon={HardDrive} onClose={onClose}>
      <form onSubmit={submit}>
        <div className="modal-body">
          <TextField label="Disk name" value={name} onChange={setName} required autoFocus placeholder="database" />
          <div className="grid-2" style={{ gap: 12 }}>
            <SelectField label="Volume" value={volume} onChange={setVolume} options={volumes.map((v) => ({ value: v.name, label: v.name }))} />
            <TextField
              label="Size"
              value={size}
              onChange={setSize}
              help={bytes === null ? "Type a size such as 100 GB." : `${formatBytes(bytes)}. It can't change later.`}
            />
          </div>
          <p className="muted small" style={{ margin: "0 0 16px" }}>
            The disk uses space only as the machine writes to it, up to its size. Space the machine frees, with <code>fstrim</code>, comes back.
          </p>
          {vol?.private && (
            <Alert tone="info">
              This volume is private. Machines can't use the disk while the volume is locked, and they wait until someone opens it. Small writes are slower here than in other volumes.
            </Alert>
          )}
          <MachinesEditor machines={machines} onChange={setMachines} />
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" loading={act.busy} disabled={bytes === null}>
            Make disk
          </Button>
        </div>
      </form>
    </Modal>
  );
}

/** MachinesDialog changes which machines may use a disk. */
function MachinesDialog({ disk, onClose, onSaved }: { disk: Disk; onClose: () => void; onSaved: (name: string) => void }) {
  const [machines, setMachines] = useState<DiskMachine[]>(disk.machines);
  const act = useAction();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (await act.run(() => api.updateDisk(disk.name, machines))) onSaved(disk.name);
  };
  return (
    <Modal title={`Machines for ${disk.name}`} description="A machine taken off the list is disconnected at once." icon={Terminal} onClose={onClose}>
      <form onSubmit={submit}>
        <div className="modal-body">
          <MachinesEditor machines={machines} onChange={setMachines} />
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" loading={act.busy}>
            Save
          </Button>
        </div>
      </form>
    </Modal>
  );
}
