import { type FormEvent, useState } from "react";
import { Apple, Bot, Database, FileLock, FolderOpen, KeyRound, Link2, LogOut, Monitor, Network, Package, Pencil, Plug, Plus, RefreshCw, Share2, ShieldCheck, ShieldOff, Terminal, Trash2, Unlock, UserPlus, Users, UsersRound } from "lucide-react";
import { api, type Access, type Group, type HeldLock, type NFSAccess, type ObjectLock, type Share, type SignIn, type User, type Volume } from "../api";
import { formatAgo } from "../format";
import {
  Alert,
  Avatar,
  Badge,
  Button,
  Card,
  Checkbox,
  Confirm,
  CopyField,
  Empty,
  ErrorBanner,
  LinkButton,
  Loading,
  Menu,
  Modal,
  PageHeader,
  SelectField,
  TextField,
  useAction,
  useLoad,
  useToast,
} from "../components";
import { S3Keys } from "./S3Keys";
import { PasswordPrompt } from "./SecondStep";

/** absolute turns a server-relative address into one for this browser. */
export function absolute(addr: string) {
  return addr.startsWith("/") ? window.location.origin + addr : addr;
}

/** uncPath turns smb://host/share into \\host\share, as Windows writes it. */
export function uncPath(smb: string) {
  const m = /^smb:\/\/([^/]+)\/(.+)$/.exec(smb);
  return m ? `\\\\${m[1]}\\${m[2]}` : smb;
}

/** nfsParts splits nfs://host:port/share. */
export function nfsParts(nfs: string) {
  const m = /^nfs:\/\/(.+):(\d+)\/(.+)$/.exec(nfs);
  return m ? { host: m[1], port: Number(m[2]), share: m[3] } : null;
}

/** objectLockText says what a bucket's S3 Object Lock does to new files (ADR-0074). */
export function objectLockText(l: ObjectLock) {
  if (!l.mode) return "S3 can lock its files";
  const n = l.years ? `${l.years} ${l.years === 1 ? "year" : "years"}` : `${l.days} ${l.days === 1 ? "day" : "days"}`;
  return `S3 locks new files for ${n}, in ${l.mode === "COMPLIANCE" ? "compliance" : "governance"} mode`;
}

/** protocols names the ways a share can be reached. */
function protocols(s: Share, sftpPort: number) {
  return ["WebDAV", (s.sftp || sftpPort) && "SFTP", s.smb && (s.smb_no_caching ? "SMB (no client caching)" : "SMB"), s.nfs && "NFS"].filter(Boolean).join(" · ");
}

/** Shares manages share users and the shares they can reach. */
export function Shares({ sftpPort, nfsPort = 0, nfsLocks = false, smb = false, s3, signIn = { password: true } }: { sftpPort: number; nfsPort?: number; nfsLocks?: boolean; smb?: boolean; s3?: string; signIn?: SignIn }) {
  const shares = useLoad(() => api.shares());
  const users = useLoad(() => api.users());
  const volumes = useLoad(() => api.volumes());
  const [editing, setEditing] = useState<Share | "new" | null>(null);
  const [deleting, setDeleting] = useState<Share | null>(null);
  const [lifting, setLifting] = useState<Share | null>(null);
  const [connecting, setConnecting] = useState<Share | null>(null);
  const toast = useToast();

  const create = (
    <Button variant="primary" icon={Plus} onClick={() => setEditing("new")} disabled={!volumes.data?.length}>
      Create share
    </Button>
  );
  return (
    <>
      <PageHeader
        title="Shares"
        subtitle={`A share exposes a folder of a volume to chosen users. Map it as a network drive over ${smb ? "SMB or " : ""}WebDAV, or connect with any SFTP client${nfsPort ? "; computers on your network can also mount it over NFS" : ""}.`}
        actions={create}
      />
      <ErrorBanner error={shares.error} />
      {!shares.data && !shares.error && <Loading rows={2} />}
      {volumes.data?.length === 0 && (
        <Empty icon={Database} title="Create a volume first" action={<LinkButton href="#/volumes" variant="primary">Create a volume</LinkButton>}>
          Shares expose folders of volumes.
        </Empty>
      )}
      {!!volumes.data?.length && shares.data?.length === 0 && (
        <Empty icon={Share2} title="Share your first folder" action={create}>
          Give people read-write or read-only access to a folder, over WebDAV and SFTP.
        </Empty>
      )}
      {!!shares.data?.length && (
        <div style={{ marginBottom: 16 }}>
          <AllShares address={absolute(webdavTop(shares.data[0].webdav))} admin />
        </div>
      )}
      {!!shares.data?.length && (
        <div className="grid-auto">
          {shares.data.map((s) => (
            <article key={s.name} className="card item-card" aria-label={s.name}>
              <div className="item-head">
                <div className="tile-icon">
                  <FolderOpen size={18} aria-hidden />
                </div>
                <div style={{ flex: 1, minWidth: 0 }}>
                  <div className="item-title truncate">{s.name}</div>
                  <div className="faint small truncate mono">
                    {s.volume}:{s.path}
                  </div>
                  {s.maker && <div className="faint small truncate">Bucket made by {s.maker} with S3</div>}
                  {s.versioning && (
                    <div className="faint small truncate">
                      {s.versioning === "Enabled" ? "S3 keeps earlier versions" : "S3 versions paused: the ones kept stay"}
                    </div>
                  )}
                  {s.object_lock && <div className="faint small truncate">{objectLockText(s.object_lock)}</div>}
                  {s.policy && (
                    <div className="faint small truncate">
                      {s.public ? "Its S3 policy lets anyone read it without a key, while public buckets are on" : "Its S3 policy limits what can be done in it"}
                    </div>
                  )}
                  {!!s.lifecycle_rules && (
                    <div className="faint small truncate">
                      S3 clears out old files by {s.lifecycle_rules} {s.lifecycle_rules === 1 ? "rule" : "rules"}
                    </div>
                  )}
                </div>
                <Menu
                  label={`Actions for ${s.name}`}
                  items={[
                    { label: "Edit share", icon: Pencil, onSelect: () => setEditing(s) },
                    ...(s.object_lock ? [{ label: "Lift governance locks", icon: Unlock, onSelect: () => setLifting(s) }] : []),
                    { label: "Delete share", icon: Trash2, danger: true, onSelect: () => setDeleting(s) },
                  ]}
                />
              </div>
              <div>
                <div className="fact-label" style={{ marginBottom: 6 }}>
                  Access
                </div>
                <div className="row" style={{ flexWrap: "wrap", gap: 6 }}>
                  {s.access.length === 0 && <span className="muted small">Nobody has access yet.</span>}
                  {s.access.map((a) => (
                    <span key={a.user} className="badge" style={{ height: 26, paddingLeft: 3 }}>
                      <Avatar name={a.user} size="sm" />
                      {a.user} · {a.writable ? "read & write" : "read only"}
                    </span>
                  ))}
                  {(s.nfs_clients ?? []).map((n) => (
                    <span key={n.network} className="badge mono" style={{ height: 26 }} title="NFS clients in this network">
                      <Network size={12} aria-hidden />
                      {n.network} · {n.writable ? "read & write" : "read only"}
                      {n.user ? ` · as ${n.user}` : ""}
                    </span>
                  ))}
                </div>
              </div>
              <div>
                <div className="copy-label">WebDAV</div>
                <CopyField value={absolute(s.webdav)} label="WebDAV address" />
              </div>
              <div className="spread">
                <span className="faint small">{protocols(s, sftpPort)}</span>
                <Button size="sm" variant="ghost" icon={Plug} onClick={() => setConnecting(s)}>
                  How to connect
                </Button>
              </div>
            </article>
          ))}
        </div>
      )}
      <div style={{ marginTop: 24 }}>
        <UsersSection users={users} signIn={signIn} smb={smb} s3={s3} />
        <GroupsSection users={users.data ?? []} />
        <FilesInUse />
      </div>
      {editing && volumes.data && users.data && (
        <ShareDialog
          share={editing === "new" ? null : editing}
          volumes={volumes.data}
          users={users.data}
          nfs={nfsPort > 0}
          smb={smb}
          onClose={() => setEditing(null)}
          onSaved={(name, created) => {
            setEditing(null);
            toast("ok", created ? `Share “${name}” created` : `Share “${name}” saved`);
            shares.reload();
          }}
        />
      )}
      {connecting && <Connect share={connecting} sftpPort={sftpPort} nfsLocks={nfsLocks} onClose={() => setConnecting(null)} />}
      {deleting && (
        <Confirm
          title={`Delete share ${deleting.name}?`}
          confirmLabel="Delete share"
          onClose={() => setDeleting(null)}
          onConfirm={async () => {
            await api.deleteShare(deleting.name);
            toast("ok", `Share “${deleting.name}” deleted`);
            shares.reload();
          }}
        >
          Users lose access through this share. The folder and its files stay in the volume.
        </Confirm>
      )}
      {lifting && (
        <Confirm
          title={`Lift governance locks in ${lifting.name}?`}
          confirmLabel="Lift locks"
          onClose={() => setLifting(null)}
          onConfirm={async () => {
            const { lifted } = await api.liftGovernance(lifting.name);
            toast("ok", lifted ? `Unlocked ${lifted} ${lifted === 1 ? "file" : "files"} in “${lifting.name}”` : `No files in “${lifting.name}” were locked in governance mode`);
          }}
        >
          Files that S3 locked in governance mode can be changed and deleted again. Files in compliance mode, and files on legal hold, stay locked.
        </Confirm>
      )}
    </>
  );
}

/** SNAPSHOT_DIR is the hidden folder at the top of every share that holds its snapshots (ADR-0029). */
export const SNAPSHOT_DIR = ".tritondrive-snapshots";

/** Connect shows how to reach a share. Linux mounts over NFSv4.2, which
 * carries locks, extended attributes and ACLs (ADR-0031); macOS and older
 * systems over NFSv3, with nolock when the server cannot take their locks
 * (nfsLocks false, ADR-0030). */
export function Connect({ share, sftpPort, nfsLocks = false, onClose }: { share: Share; sftpPort: number; nfsLocks?: boolean; onClose: () => void }) {
  const dav = absolute(share.webdav);
  const host = window.location.hostname;
  const sftp = share.sftp ?? (sftpPort > 0 ? `sftp://${host}:${sftpPort}/${share.name}` : "");
  const nfs = share.nfs ? nfsParts(share.nfs) : null;
  const os = [
    { icon: Monitor, name: "Windows", text: <>File Explorer → This PC → <em>Map network drive</em>, paste the address, and tick <em>Connect using different credentials</em>.</> },
    { icon: Apple, name: "macOS", text: <>Finder → Go → <em>Connect to Server</em> (⌘K), and paste the address.</> },
    { icon: Terminal, name: "Linux", text: <>In Files use <code>{dav.replace(/^http/, "dav")}</code>, or mount it with davfs2.</> },
  ];
  return (
    <Modal title={`Connect to ${share.name}`} description="Sign in with your share user's name and password, or an app password." icon={Plug} onClose={onClose}>
      <div className="modal-body stack" style={{ gap: 18, paddingBottom: 20 }}>
        <div>
          <div className="copy-label">WebDAV — map a network drive</div>
          <CopyField value={dav} label="WebDAV address" />
          <div className="stack" style={{ gap: 10, marginTop: 12 }}>
            {os.map((o) => (
              <div key={o.name} className="row" style={{ alignItems: "flex-start" }}>
                <o.icon size={16} className="faint" style={{ marginTop: 2, flex: "none" }} aria-hidden />
                <div className="small">
                  <strong>{o.name}:</strong> <span className="muted">{o.text}</span>
                </div>
              </div>
            ))}
          </div>
          <Alert tone="warn">Windows only signs in to WebDAV over HTTPS unless reconfigured.</Alert>
        </div>
        {share.smb && (
          <div>
            <div className="copy-label">SMB — Windows and Mac network drives</div>
            <CopyField value={uncPath(share.smb)} label="SMB address" />
            <div className="stack" style={{ gap: 10, marginTop: 12 }}>
              {[
                { icon: Monitor, name: "Windows", text: <>File Explorer → This PC → <em>Map network drive</em>, and paste <code>{uncPath(share.smb)}</code>.</> },
                { icon: Apple, name: "macOS", text: <>Finder → Go → <em>Connect to Server</em> (⌘K), and paste <code>{share.smb}</code>.</> },
                { icon: Terminal, name: "Linux", text: <><code>sudo mount -t cifs //{share.smb.slice(6)} /mnt/{share.name} -o username=you,seal</code></> },
              ].map((o) => (
                <div key={o.name} className="row" style={{ alignItems: "flex-start" }}>
                  <o.icon size={16} className="faint" style={{ marginTop: 2, flex: "none" }} aria-hidden />
                  <div className="small">
                    <strong>{o.name}:</strong> <span className="muted">{o.text}</span>
                  </div>
                </div>
              ))}
            </div>
            <Alert tone="info">SMB signs in with your SMB password, not your share password: make one on your My shares or Settings page.</Alert>
          </div>
        )}
        {sftp && (
          <div>
            <div className="copy-label">SFTP</div>
            <CopyField value={sftp} label="SFTP address" />
            <p className="muted small" style={{ marginTop: 8 }}>
              Use FileZilla, WinSCP, Cyberduck, or <code>sftp -P {sftpPort} user@{host}</code>. The share is the folder <code>/{share.name}</code>.
            </p>
          </div>
        )}
        {nfs && (
          <div>
            <div className="copy-label">NFS — Linux, on your own network</div>
            <CopyField value={`sudo mount -t nfs -o vers=4.2,port=${nfs.port} ${nfs.host}:/${nfs.share} /mnt/${nfs.share}`} label="NFS mount command" />
            <p className="muted small" style={{ marginTop: 8 }}>
              NFSv4.2 locks files against every other protocol, and keeps extended attributes and ACLs (<code>getfattr</code>, <code>nfs4_getfacl</code>). NFS has no passwords: only computers in the networks listed on the share can mount it.
            </p>
            <div className="copy-label" style={{ marginTop: 12 }}>NFSv3 — macOS, and systems without NFSv4.2</div>
            <CopyField value={`sudo mount -t nfs -o vers=3,proto=tcp,port=${nfs.port},mountport=${nfs.port}${nfsLocks ? "" : ",nolock"} ${nfs.host}:/${nfs.share} /mnt/${nfs.share}`} label="NFSv3 mount command" />
            <p className="muted small" style={{ marginTop: 8 }}>
              On macOS use <code>-o vers=3,tcp,port={nfs.port},mountport={nfs.port}{nfsLocks ? "" : ",nolocks"}</code>.
              {nfsLocks ? " Locks taken over NFSv3 hold against every other protocol too." : " The server cannot take NFSv3 clients' locks: they lock only on their own computer."}
            </p>
          </div>
        )}
        {share.s3 && (
          <div>
            <div className="copy-label">S3 — backup tools, rclone, the AWS CLI</div>
            <CopyField value={share.s3} label="S3 endpoint" />
            <p className="muted small" style={{ marginTop: 8 }}>
              The bucket is <code>{share.name}</code>, with path-style addressing. Tools sign in with an S3 access key, not your password: make one on your My shares or Settings page. In rclone choose S3, provider <em>Other</em>, and this endpoint.
              {!strictBucketName(share.name) && " Some tools refuse this share's name as a bucket name: theirs are 3 to 63 lowercase letters, digits, dots and hyphens."}
            </p>
            <CopyField value={`aws --endpoint-url ${share.s3} s3 ls s3://${share.name}/`} label="AWS CLI command" />
          </div>
        )}
        <div>
          <div className="copy-label">Earlier versions</div>
          <CopyField value={`${dav.replace(/\/?$/, "/")}${SNAPSHOT_DIR}/`} label="Snapshots address" />
          <p className="muted small" style={{ marginTop: 8 }}>
            Snapshots of the share are in the hidden folder <code>{SNAPSHOT_DIR}</code> at its top, over every protocol: one read-only folder per snapshot, named after its time (UTC). It isn't listed, so type its name after the share's address{share.smb ? ", or use Previous Versions in Windows" : ""}. Copy a file out of it to get the file back.
          </p>
        </div>
      </div>
    </Modal>
  );
}

/** strictBucketName reports whether S3 tools that check bucket names
 * strictly accept a share's name. */
export function strictBucketName(name: string): boolean {
  return /^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$/.test(name);
}

function ShareDialog(props: { share: Share | null; volumes: Volume[]; users: User[]; nfs?: boolean; smb?: boolean; onClose: () => void; onSaved: (name: string, created: boolean) => void }) {
  const s = props.share;
  const [name, setName] = useState(s?.name ?? "");
  const [volume, setVolume] = useState(s?.volume ?? props.volumes[0]?.name ?? "");
  const [path, setPath] = useState(s?.path ?? "/");
  const [access, setAccess] = useState<Access[]>(s?.access ?? []);
  const [clients, setClients] = useState<NFSAccess[]>(s?.nfs_clients ?? []);
  // New shares let SMB clients cache nothing unless asked (ADR-0036).
  const [noCaching, setNoCaching] = useState(s ? !!s.smb_no_caching : true);
  const [wait, setWait] = useState(!!s?.nfs_wait);
  const [links, setLinks] = useState(!!s?.links);
  const [network, setNetwork] = useState("");
  const act = useAction();
  const level = (u: string) => access.find((a) => a.user === u);
  const setLevel = (u: string, v: "none" | "ro" | "rw") =>
    setAccess((list) => [...list.filter((a) => a.user !== u), ...(v === "none" ? [] : [{ user: u, writable: v === "rw" }])]);
  const addNetwork = () => {
    const n = network.trim();
    if (n && !clients.some((c) => c.network === n)) setClients([...clients, { network: n, writable: false }]);
    setNetwork("");
  };
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const body = { volume, path, access, nfs_clients: clients, smb_no_caching: noCaching, nfs_wait: wait, links };
    const n = s ? s.name : name.trim();
    if (await act.run(() => (s ? api.updateShare(s.name, body) : api.createShare({ name: n, ...body })))) props.onSaved(n, !s);
  };
  return (
    <Modal title={s ? `Edit share ${s.name}` : "Create a share"} description="Share a folder of a volume with chosen users." icon={Share2} onClose={props.onClose}>
      <form onSubmit={submit}>
        <div className="modal-body">
          {!s && <TextField label="Share name" value={name} onChange={setName} required autoFocus placeholder="family-photos" help="Part of the address people connect to." />}
          <div className="grid-2" style={{ gap: 12 }}>
            <SelectField label="Volume" value={volume} onChange={setVolume} options={props.volumes.map((v) => ({ value: v.name, label: v.name }))} />
            <TextField label="Folder" value={path} onChange={setPath} help="Created if missing. / shares the whole volume." mono />
          </div>
          <fieldset>
            <legend>Who has access</legend>
            {props.users.length === 0 && <p className="muted small">Add users below first.</p>}
            <div className="card" style={{ boxShadow: "none" }}>
              {props.users.map((u, i) => {
                const l = level(u.name);
                const value = l ? (l.writable ? "rw" : "ro") : "none";
                return (
                  <div key={u.name} className="spread" style={{ padding: "8px 12px", borderTop: i ? "1px solid var(--border)" : undefined }}>
                    <span className="row">
                      <Avatar name={u.name} size="sm" />
                      <span style={{ fontWeight: 550 }}>{u.name}</span>
                    </span>
                    <select className="input" style={{ width: 160, height: 32 }} aria-label={`Access for ${u.name}`} value={value} onChange={(e) => setLevel(u.name, e.target.value as "none" | "ro" | "rw")}>
                      <option value="none">No access</option>
                      <option value="ro">Read only</option>
                      <option value="rw">Read & write</option>
                    </select>
                  </div>
                );
              })}
            </div>
          </fieldset>
          {props.nfs && (
            <fieldset>
              <legend>NFS clients</legend>
              <p className="muted small" style={{ marginTop: 0 }}>
                NFS has no passwords and no encryption: any computer in these networks can mount the share. List only your own network or VPN.
              </p>
              {clients.length > 0 && (
                <div className="card" style={{ boxShadow: "none", marginBottom: 10 }}>
                  {clients.map((c, i) => (
                    <div key={c.network} className="spread" style={{ padding: "8px 12px", borderTop: i ? "1px solid var(--border)" : undefined }}>
                      <span className="mono">{c.network}</span>
                      <span className="row" style={{ gap: 6 }}>
                        <select
                          className="input"
                          style={{ width: 150, height: 32 }}
                          aria-label={`NFS access for ${c.network}`}
                          value={c.writable ? "rw" : "ro"}
                          onChange={(e) => setClients(clients.map((x) => (x.network === c.network ? { ...x, writable: e.target.value === "rw" } : x)))}
                        >
                          <option value="ro">Read only</option>
                          <option value="rw">Read & write</option>
                        </select>
                        <select
                          className="input"
                          style={{ width: 150, height: 32 }}
                          aria-label={`User NFS clients in ${c.network} act as`}
                          title="Who the clients act as: whose permissions apply, and who owns what they make"
                          value={c.user ?? ""}
                          onChange={(e) => setClients(clients.map((x) => (x.network === c.network ? { ...x, user: e.target.value || undefined } : x)))}
                        >
                          <option value="">As nobody</option>
                          {props.users.map((u) => (
                            <option key={u.name} value={u.name}>
                              As {u.name}
                            </option>
                          ))}
                        </select>
                        <Button type="button" size="sm" variant="ghost" icon={Trash2} aria-label={`Remove ${c.network}`} onClick={() => setClients(clients.filter((x) => x.network !== c.network))} />
                      </span>
                    </div>
                  ))}
                </div>
              )}
              <div className="row field-row">
                <div style={{ flex: 1 }}>
                  <TextField label="Network" value={network} onChange={setNetwork} placeholder="192.168.1.0/24 or 192.168.1.20" mono />
                </div>
                <Button type="button" icon={Plus} onClick={addNetwork} disabled={!network.trim()}>
                  Add
                </Button>
              </div>
              {(wait || props.volumes.find((v) => v.name === volume)?.private) && (
                <Checkbox
                  label="Clients wait while the volume is locked"
                  checked={wait}
                  onChange={setWait}
                  help="They are told to try again later rather than refused, and carry on once someone opens the volume: for clients that mount at start, such as a Kubernetes cluster's."
                />
              )}
            </fieldset>
          )}
          <Checkbox
            label="Let users make public links"
            checked={links}
            onChange={setLinks}
            help="They can share a file or folder of this share with anyone, read-only, by link. Public links must be on in Settings too."
          />
          {props.smb && (
            <Checkbox
              label="Edited over SMB and other protocols at once"
              checked={noCaching}
              onChange={setNoCaching}
              help="SMB clients cache nothing from this share, so they see changes made over WebDAV, SFTP, NFS, S3 or here at once. SMB is slower for it: untick it for a share edited over SMB alone."
            />
          )}
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={props.onClose}>
            Cancel
          </Button>
          <Button variant="primary" loading={act.busy}>
            {s ? "Save" : "Create share"}
          </Button>
        </div>
      </form>
    </Modal>
  );
}

/** GroupsSection lists groups, which permissions can name (ADR-0026). */
function GroupsSection({ users }: { users: User[] }) {
  const groups = useLoad(() => api.groups());
  const [editing, setEditing] = useState<Group | "new" | null>(null);
  const [deleting, setDeleting] = useState<Group | null>(null);
  const toast = useToast();
  return (
    <Card
      title={
        <span className="row" style={{ gap: 8 }}>
          <UsersRound size={16} aria-hidden />
          Groups
        </span>
      }
      subtitle="Permissions on files and folders can name a group instead of each of its members."
      actions={
        <Button icon={Plus} onClick={() => setEditing("new")}>
          Add group
        </Button>
      }
    >
      <div style={{ padding: groups.error ? "12px 18px 0" : 0 }}>
        <ErrorBanner error={groups.error} />
      </div>
      <table>
        <tbody>
          {(groups.data ?? []).map((g) => (
            <tr key={g.name}>
              <td style={{ width: "35%", fontWeight: 600 }}>{g.name}</td>
              <td className="muted">{g.members.length ? g.members.join(", ") : "No members"}</td>
              <td className="actions-cell">
                <Menu
                  label={`Actions for group ${g.name}`}
                  items={[
                    { label: "Edit members", icon: Pencil, onSelect: () => setEditing(g) },
                    { label: "Delete group", icon: Trash2, danger: true, onSelect: () => setDeleting(g) },
                  ]}
                />
              </td>
            </tr>
          ))}
        </tbody>
      </table>
      {editing && (
        <GroupDialog
          group={editing === "new" ? null : editing}
          users={users}
          onClose={() => setEditing(null)}
          onSaved={(name) => {
            setEditing(null);
            toast("ok", `Group ${name} saved`);
            groups.reload();
          }}
        />
      )}
      {deleting && (
        <Confirm
          title={`Delete group ${deleting.name}?`}
          confirmLabel="Delete group"
          onClose={() => setDeleting(null)}
          onConfirm={async () => {
            await api.deleteGroup(deleting.name);
            toast("ok", `Group ${deleting.name} deleted`);
            groups.reload();
          }}
        >
          Permissions that name it stop giving its members anything. Its members and their files stay.
        </Confirm>
      )}
    </Card>
  );
}

const PROTOCOL_NAMES: Record<string, string> = { smb: "SMB", nfs: "NFS", webdav: "WebDAV" };

/** lockedRange says which bytes of the file a lock covers. */
export function lockedRange(l: Pick<HeldLock, "start" | "end">) {
  if (l.end < 0) return l.start === 0 ? "Whole file" : `From byte ${l.start.toLocaleString()} on`;
  return l.start === l.end ? `Byte ${l.start.toLocaleString()}` : `Bytes ${l.start.toLocaleString()}–${l.end.toLocaleString()}`;
}

/** lockKind names a lock's kind as people read it. */
export function lockKind(kind: string) {
  return ({ shared: "Shared", exclusive: "Exclusive", write: "Write lock" } as Record<string, string>)[kind] ?? kind;
}

/** FilesInUse lists the locks clients hold on files, over every protocol,
 * and releases one a WebDAV or NFS client left behind (ADR-0030). */
function FilesInUse() {
  const locks = useLoad(() => api.locks());
  const [releasing, setReleasing] = useState<HeldLock | null>(null);
  const toast = useToast();
  return (
    <Card
      title={
        <span className="row" style={{ gap: 8 }}>
          <FileLock size={16} aria-hidden />
          Files in use
        </span>
      }
      subtitle="Locks clients hold on files, over every protocol. Release one a WebDAV or NFS client left behind; an SMB client's locks go when it closes the file."
      actions={
        <Button icon={RefreshCw} onClick={() => locks.reload()}>
          Refresh
        </Button>
      }
    >
      <div style={{ padding: locks.error ? "12px 18px 0" : 0 }}>
        <ErrorBanner error={locks.error} />
      </div>
      {locks.data?.length === 0 && <p className="muted small" style={{ padding: "0 18px 14px" }}>No files are locked right now.</p>}
      {!!locks.data?.length && (
        <table aria-label="Locks">
          <thead>
            <tr>
              <th>File</th>
              <th>Held by</th>
              <th>Lock</th>
              <th>Since</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {locks.data.map((l) => (
              <tr key={`${l.file}:${l.protocol}:${l.owner}:${l.start}`}>
                <td className="mono small" style={{ wordBreak: "break-all" }}>
                  {l.volume}:{l.path}
                </td>
                <td>
                  {l.holder || `A client over ${PROTOCOL_NAMES[l.protocol] ?? l.protocol}`}
                </td>
                <td>
                  <span className="row" style={{ gap: 6, flexWrap: "wrap" }}>
                    <Badge>{PROTOCOL_NAMES[l.protocol] ?? l.protocol}</Badge>
                    <span className="small">
                      {lockKind(l.kind)} · {lockedRange(l)}
                    </span>
                  </span>
                </td>
                <td className="muted small" title={new Date(l.since).toLocaleString()}>
                  {formatAgo(l.since)}
                </td>
                <td className="actions-cell">
                  {l.releasable && (
                    <Button size="sm" variant="ghost" icon={Unlock} onClick={() => setReleasing(l)} aria-label={`Release the lock on ${l.path}`}>
                      Release
                    </Button>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {releasing && (
        <Confirm
          title={`Release the lock on ${releasing.path}?`}
          confirmLabel="Release lock"
          onClose={() => setReleasing(null)}
          onConfirm={async () => {
            await api.releaseLock(releasing);
            toast("ok", `Lock on ${releasing.path} released`);
            locks.reload();
          }}
        >
          {releasing.holder || "The client"} loses its lock: others can change the file, and changes it then saves may overwrite theirs. Release a lock only when its client is gone.
        </Confirm>
      )}
    </Card>
  );
}

function GroupDialog({ group, users, onClose, onSaved }: { group: Group | null; users: User[]; onClose: () => void; onSaved: (name: string) => void }) {
  const [name, setName] = useState(group?.name ?? "");
  const [members, setMembers] = useState<string[]>(group?.members ?? []);
  const act = useAction();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const n = name.trim();
    const ok = await act.run(() => (group ? api.setGroupMembers(group.name, members) : api.createGroup(n, members)));
    if (ok) onSaved(group?.name ?? n);
  };
  return (
    <Modal title={group ? `Members of ${group.name}` : "Add group"} icon={UsersRound} onClose={onClose}>
      <form onSubmit={submit}>
        <div className="modal-body">
          {!group && <TextField label="Name" value={name} onChange={setName} required autoFocus />}
          <div className="field">
            <label>Members</label>
            {users.map((u) => (
              <Checkbox
                key={u.name}
                label={u.name}
                checked={members.includes(u.name)}
                onChange={(v) => setMembers(v ? [...members, u.name] : members.filter((m) => m !== u.name))}
              />
            ))}
          </div>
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

function UsersSection({ users, signIn, smb = false, s3 }: { users: ReturnType<typeof useLoad<User[]>>; signIn: SignIn; smb?: boolean; s3?: string }) {
  const sso = signIn.sso;
  const [adding, setAdding] = useState(false);
  const [s3For, setS3For] = useState<User | null>(null);
  const [password, setPassword] = useState<User | null>(null);
  const [deleting, setDeleting] = useState<User | null>(null);
  const [smbMade, setSMBMade] = useState<{ user: string; password: string } | null>(null);
  const [addingService, setAddingService] = useState(false);
  const [retoken, setRetoken] = useState<User | null>(null);
  const [tokenMade, setTokenMade] = useState<{ user: string; token: string; created: boolean } | null>(null);
  const [secondOff, setSecondOff] = useState<User | null>(null);
  const act = useAction();
  const toast = useToast();
  const makeSMB = (u: User) =>
    act
      .run(async () => {
        const r = await api.userSMBPassword(u.name);
        setSMBMade({ user: u.name, password: r.password });
      })
      .then(users.reload);
  const clearSMB = (u: User) =>
    act
      .run(async () => {
        await api.clearUserSMBPassword(u.name);
        toast("ok", `${u.name} has no SMB password now`);
      })
      .then(users.reload);
  const signOutEverywhere = (u: User) =>
    act.run(async () => {
      const r = await api.signOutUser(u.name);
      toast("ok", r.signed_out === 0 ? `${u.name} wasn't signed in anywhere` : `${u.name} is signed out of ${r.signed_out === 1 ? "1 browser" : `${r.signed_out} browsers`}`);
    });
  const setBuckets = (u: User) =>
    act
      .run(async () => {
        await api.updateUser(u.name, { buckets: !u.buckets });
        toast("ok", u.buckets ? `${u.name} can no longer make buckets` : `${u.name} can make buckets over S3`);
      })
      .then(users.reload);
  const setRole = (u: User) =>
    act
      .run(async () => {
        await api.updateUser(u.name, { admin: !u.admin });
        toast("ok", u.admin ? `${u.name} is now a share user` : `${u.name} is now an administrator`);
      })
      .then(users.reload);
  return (
    <Card
      title={
        <span className="row" style={{ gap: 8 }}>
          <Users size={16} aria-hidden />
          Users
        </span>
      }
      subtitle={
        sso ? (
          <>
            People appear here when they first sign in with {sso}; members of <strong>{signIn.admin_group}</strong> are administrators. Each makes their own share password. Add local users for devices and services that only use shares.
          </>
        ) : (
          "People who sign in to shares. Administrators can also sign in here to manage the NAS."
        )
      }
      actions={
        <span className="row" style={{ gap: 8 }}>
          <Button icon={Bot} onClick={() => setAddingService(true)}>
            Add service account
          </Button>
          <Button icon={UserPlus} onClick={() => setAdding(true)}>
            Add user
          </Button>
        </span>
      }
    >
      <div style={{ padding: act.error || users.error ? "12px 18px 0" : 0 }}>
        <ErrorBanner error={act.error ?? users.error} />
      </div>
      <table>
        <tbody>
          {(users.data ?? []).map((u) => (
            <tr key={u.name}>
              <td style={{ width: "55%" }}>
                <span className="row">
                  <Avatar name={u.name} />
                  <span style={{ fontWeight: 600 }}>{u.name}</span>
                  {u.sso && sso && (
                    <Badge title={`Signs in with ${sso}`}>
                      <Link2 size={12} aria-hidden />
                      {sso}
                    </Badge>
                  )}
                </span>
              </td>
              <td>
                <span className="row" style={{ gap: 6, flexWrap: "wrap" }}>
                  {u.service ? (
                    <Badge title="No password: its token opens its shares' private volumes">
                      <Bot size={12} aria-hidden />
                      Service account
                    </Badge>
                  ) : u.admin ? (
                    <Badge tone="accent">Administrator</Badge>
                  ) : (
                    <Badge>Share user</Badge>
                  )}
                  {u.sso && !u.share_password && <Badge tone="warn">No share password</Badge>}
                  {smb && u.smb_password && <Badge title="Has an SMB password">SMB</Badge>}
                  {u.second_step && <Badge title="Signs in with a code from an app too">Second step</Badge>}
                  {!!s3 && !u.admin && u.buckets && <Badge title="Can make buckets with S3 tools">Makes buckets</Badge>}
                </span>
              </td>
              <td className="actions-cell">
                <Menu
                  label={`Actions for ${u.name}`}
                  items={u.service ? [
                    { label: "Make a new token", icon: KeyRound, onSelect: () => setRetoken(u) },
                    { label: "Delete service account", icon: Trash2, danger: true, onSelect: () => setDeleting(u) },
                  ] : [
                    { label: sso ? "Set share password" : "Set password", icon: KeyRound, onSelect: () => setPassword(u) },
                    smb && { label: u.smb_password ? "Make a new SMB password" : "Make an SMB password", icon: KeyRound, onSelect: () => makeSMB(u) },
                    smb && u.smb_password && { label: "Remove SMB password", icon: KeyRound, onSelect: () => clearSMB(u) },
                    !!s3 && { label: "S3 access keys", icon: KeyRound, onSelect: () => setS3For(u) },
                    !!s3 && !u.admin && { label: u.buckets ? "Stop making buckets over S3" : "Let make buckets over S3", icon: Package, onSelect: () => setBuckets(u) },
                    !sso && { label: u.admin ? "Make share user" : "Make administrator", icon: u.admin ? ShieldOff : ShieldCheck, onSelect: () => setRole(u) },
                    !sso && u.second_step && { label: "Turn off second step", icon: ShieldOff, onSelect: () => setSecondOff(u) },
                    { label: "Sign out everywhere", icon: LogOut, onSelect: () => signOutEverywhere(u) },
                    { label: "Delete user", icon: Trash2, danger: true, onSelect: () => setDeleting(u) },
                  ]}
                />
              </td>
            </tr>
          ))}
        </tbody>
      </table>
      {adding && (
        <UserDialog
          allowAdmin={!sso}
          onClose={() => setAdding(false)}
          onSaved={(name) => {
            toast("ok", `User ${name} added`);
            users.reload();
          }}
        />
      )}
      {password && <UserDialog user={password} onClose={() => setPassword(null)} onSaved={users.reload} />}
      {secondOff && (
        <PasswordPrompt
          title={`Turn off ${secondOff.name}'s second step?`}
          description={`For someone who lost their phone and recovery codes. ${secondOff.name} signs in with only their password until they turn it on again, or must add it again if you require one.`}
          label="Turn off"
          danger
          onClose={() => setSecondOff(null)}
          onSubmit={async (pw) => {
            await api.turnOffSecondStepFor(secondOff.name, pw);
            toast("ok", `${secondOff.name}'s second step is off`);
            users.reload();
          }}
        />
      )}
      {addingService && (
        <ServiceAccountDialog
          onClose={() => setAddingService(false)}
          onSaved={(user, token) => {
            setAddingService(false);
            setTokenMade({ user, token, created: true });
            users.reload();
          }}
        />
      )}
      {retoken && (
        <Confirm
          title={`Make a new token for ${retoken.name}?`}
          confirmLabel="Make a new token"
          onClose={() => setRetoken(null)}
          onConfirm={async () => {
            const r = await api.newServiceToken(retoken.name);
            setTokenMade({ user: retoken.name, token: r.token, created: false });
          }}
        >
          The old token stops working at once. Each private volume {retoken.name} holds gets a new key the next time it is open, and the new token opens it from then.
        </Confirm>
      )}
      {tokenMade && (
        <Modal title={`Token for ${tokenMade.user}`} icon={KeyRound} onClose={() => setTokenMade(null)}>
          <div className="modal-body">
            <Alert tone="ok" title="Copy it now: it won't be shown again">
              {tokenMade.created
                ? `Give it to the client that runs as ${tokenMade.user}, such as the TritonDrive CSI driver. Give ${tokenMade.user} access to shares, or have their NFS clients act as it: it holds their private volumes' keys from the volumes' next opening.`
                : `Give it to the client that runs as ${tokenMade.user}. The old token has stopped working.`}
            </Alert>
            <CopyField value={tokenMade.token} label="Token" />
          </div>
          <div className="modal-foot">
            <Button variant="primary" onClick={() => setTokenMade(null)}>
              Done
            </Button>
          </div>
        </Modal>
      )}
      {s3For && s3 && (
        <Modal title={`S3 access keys of ${s3For.name}`} icon={KeyRound} wide onClose={() => setS3For(null)}>
          <div className="modal-body">
            <S3Keys endpoint={s3} forUser={s3For.name} />
          </div>
        </Modal>
      )}
      {smbMade && (
        <Modal title={`SMB password for ${smbMade.user}`} icon={KeyRound} onClose={() => setSMBMade(null)}>
          <div className="modal-body">
            <Alert tone="ok" title="Copy it now: it won't be shown again">
              Give it to {smbMade.user} to sign in to SMB shares as <strong>{smbMade.user}</strong>. Any older SMB password has stopped working.
            </Alert>
            <CopyField value={smbMade.password} label="SMB password" />
          </div>
          <div className="modal-foot">
            <Button variant="primary" onClick={() => setSMBMade(null)}>
              Done
            </Button>
          </div>
        </Modal>
      )}
      {deleting && (
        <Confirm
          title={`Delete ${deleting.name}?`}
          confirmLabel="Delete user"
          onClose={() => setDeleting(null)}
          onConfirm={async () => {
            await api.deleteUser(deleting.name);
            toast("ok", `User ${deleting.name} deleted`);
            users.reload();
          }}
        >
          {deleting.service
            ? "Its token stops working, and each private volume it held gets a new key the next time it is open. Its files stay."
            : "They lose access to every share. Their files stay."}
        </Confirm>
      )}
    </Card>
  );
}

function ServiceAccountDialog({ onClose, onSaved }: { onClose: () => void; onSaved: (name: string, token: string) => void }) {
  const [name, setName] = useState("");
  const act = useAction();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    await act.run(async () => {
      const r = await api.createServiceAccount(name.trim().toLowerCase());
      onSaved(r.user.name, r.token);
    });
  };
  return (
    <Modal
      title="Add a service account"
      description="For clients that run with nobody signing in, such as a Kubernetes cluster's NFS mounts. It has no password: its token opens the private volumes of its shares."
      icon={Bot}
      onClose={onClose}
    >
      <form onSubmit={submit}>
        <div className="modal-body">
          <TextField label="Name" value={name} onChange={setName} required autoFocus placeholder="k8s-prod" help="Lower-case letters, digits, dots, hyphens, and underscores." />
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" loading={act.busy}>
            Add service account
          </Button>
        </div>
      </form>
    </Modal>
  );
}

function UserDialog({ user, allowAdmin = true, onClose, onSaved }: { user?: User; allowAdmin?: boolean; onClose: () => void; onSaved: (name: string) => void }) {
  const [name, setName] = useState("");
  const [pw, setPw] = useState("");
  const [admin, setAdmin] = useState(false);
  const [done, setDone] = useState(false);
  const act = useAction();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const n = user ? user.name : name.trim().toLowerCase();
    const ok = await act.run(() => (user ? api.updateUser(user.name, { password: pw }) : api.createUser(n, pw, admin)));
    if (ok) {
      onSaved(n);
      if (user) setDone(true);
      else onClose();
    }
  };
  return (
    <Modal title={user ? `New password for ${user.name}` : "Add a user"} icon={user ? KeyRound : UserPlus} onClose={onClose}>
      <form onSubmit={submit}>
        <div className="modal-body">
          {!user && <TextField label="User name" value={name} onChange={setName} required autoFocus help="Lower-case letters, digits, dots, hyphens, and underscores." />}
          <TextField label="Password" type="password" value={pw} onChange={setPw} required autoComplete="new-password" help="At least 8 characters." />
          {!user && allowAdmin && <Checkbox label="Administrator" checked={admin} onChange={setAdmin} help="can sign in here and manage everything" />}
          {done && <Alert tone="ok">{user?.sso ? "Share password changed." : "Password changed. The user's existing sessions were signed out."}</Alert>}
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            {done ? "Close" : "Cancel"}
          </Button>
          {!done && (
            <Button variant="primary" loading={act.busy}>
              Save
            </Button>
          )}
        </div>
      </form>
    </Modal>
  );
}

/** webdavTop is the WebDAV top level above a share's WebDAV address: one
 * address that lists all of a person's shares as folders (ADR-0064). */
export function webdavTop(webdav: string) {
  const i = webdav.indexOf("/dav/");
  return i < 0 ? webdav : webdav.slice(0, i + "/dav/".length);
}

/** AllShares gives the one WebDAV address for all of a person's shares: a
 * network drive mapped to it shows each share they can use as a folder. */
export function AllShares({ address, admin = false }: { address: string; admin?: boolean }) {
  return (
    <Card
      title={
        <span className="row" style={{ gap: 8 }}>
          <FolderOpen size={16} aria-hidden />
          All shares in one place
        </span>
      }
      subtitle={
        admin
          ? "Map this address once as a network drive. Whoever signs in sees each share they can use as a folder in it."
          : "Map this address once as a network drive. Each of your shares is a folder in it."
      }
    >
      <div className="card-body">
        <CopyField value={address} label="WebDAV address for all shares" />
        <p className="faint small" style={{ marginBottom: 0 }}>
          Windows: File Explorer → This PC → <em>Map network drive</em>, paste the address, and tick <em>Connect using different credentials</em>.
        </p>
      </div>
    </Card>
  );
}
