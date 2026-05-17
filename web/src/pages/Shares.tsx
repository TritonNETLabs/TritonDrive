import { type FormEvent, useState } from "react";
import { Apple, Database, FolderOpen, KeyRound, Link2, Monitor, Pencil, Plug, Plus, Share2, ShieldCheck, ShieldOff, Terminal, Trash2, UserPlus, Users } from "lucide-react";
import { api, type Access, type Share, type SignIn, type User, type Volume } from "../api";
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

/** absolute turns a server-relative address into one for this browser. */
export function absolute(addr: string) {
  return addr.startsWith("/") ? window.location.origin + addr : addr;
}

/** Shares manages share users and the shares they can reach. */
export function Shares({ sftpPort, signIn = { password: true } }: { sftpPort: number; signIn?: SignIn }) {
  const shares = useLoad(() => api.shares());
  const users = useLoad(() => api.users());
  const volumes = useLoad(() => api.volumes());
  const [editing, setEditing] = useState<Share | "new" | null>(null);
  const [deleting, setDeleting] = useState<Share | null>(null);
  const [connecting, setConnecting] = useState<Share | null>(null);
  const toast = useToast();

  const create = (
    <Button variant="primary" icon={Plus} onClick={() => setEditing("new")} disabled={!volumes.data?.length}>
      Create share
    </Button>
  );
  return (
    <>
      <PageHeader title="Shares" subtitle="A share exposes a folder of a volume to chosen users. Map it as a network drive over WebDAV, or connect with any SFTP client." actions={create} />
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
                </div>
                <Menu
                  label={`Actions for ${s.name}`}
                  items={[
                    { label: "Edit share", icon: Pencil, onSelect: () => setEditing(s) },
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
                </div>
              </div>
              <div>
                <div className="copy-label">WebDAV</div>
                <CopyField value={absolute(s.webdav)} label="WebDAV address" />
              </div>
              <div className="spread">
                <span className="faint small">{s.sftp || sftpPort ? "Also over SFTP" : "WebDAV only"}</span>
                <Button size="sm" variant="ghost" icon={Plug} onClick={() => setConnecting(s)}>
                  How to connect
                </Button>
              </div>
            </article>
          ))}
        </div>
      )}
      <div style={{ marginTop: 24 }}>
        <UsersSection users={users} signIn={signIn} />
      </div>
      {editing && volumes.data && users.data && (
        <ShareDialog
          share={editing === "new" ? null : editing}
          volumes={volumes.data}
          users={users.data}
          onClose={() => setEditing(null)}
          onSaved={(name, created) => {
            setEditing(null);
            toast("ok", created ? `Share “${name}” created` : `Share “${name}” saved`);
            shares.reload();
          }}
        />
      )}
      {connecting && <Connect share={connecting} sftpPort={sftpPort} onClose={() => setConnecting(null)} />}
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
    </>
  );
}

export function Connect({ share, sftpPort, onClose }: { share: Share; sftpPort: number; onClose: () => void }) {
  const dav = absolute(share.webdav);
  const host = window.location.hostname;
  const sftp = share.sftp ?? (sftpPort > 0 ? `sftp://${host}:${sftpPort}/${share.name}` : "");
  const os = [
    { icon: Monitor, name: "Windows", text: <>File Explorer → This PC → <em>Map network drive</em>, paste the address, and tick <em>Connect using different credentials</em>.</> },
    { icon: Apple, name: "macOS", text: <>Finder → Go → <em>Connect to Server</em> (⌘K), and paste the address.</> },
    { icon: Terminal, name: "Linux", text: <>In Files use <code>{dav.replace(/^http/, "dav")}</code>, or mount it with davfs2.</> },
  ];
  return (
    <Modal title={`Connect to ${share.name}`} description="Sign in with your share user's name and password." icon={Plug} onClose={onClose}>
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
        {sftp && (
          <div>
            <div className="copy-label">SFTP</div>
            <CopyField value={sftp} label="SFTP address" />
            <p className="muted small" style={{ marginTop: 8 }}>
              Use FileZilla, WinSCP, Cyberduck, or <code>sftp -P {sftpPort} user@{host}</code>. The share is the folder <code>/{share.name}</code>.
            </p>
          </div>
        )}
      </div>
    </Modal>
  );
}

function ShareDialog(props: { share: Share | null; volumes: Volume[]; users: User[]; onClose: () => void; onSaved: (name: string, created: boolean) => void }) {
  const s = props.share;
  const [name, setName] = useState(s?.name ?? "");
  const [volume, setVolume] = useState(s?.volume ?? props.volumes[0]?.name ?? "");
  const [path, setPath] = useState(s?.path ?? "/");
  const [access, setAccess] = useState<Access[]>(s?.access ?? []);
  const act = useAction();
  const level = (u: string) => access.find((a) => a.user === u);
  const setLevel = (u: string, v: "none" | "ro" | "rw") =>
    setAccess((list) => [...list.filter((a) => a.user !== u), ...(v === "none" ? [] : [{ user: u, writable: v === "rw" }])]);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const body = { volume, path, access };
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

function UsersSection({ users, signIn }: { users: ReturnType<typeof useLoad<User[]>>; signIn: SignIn }) {
  const sso = signIn.sso;
  const [adding, setAdding] = useState(false);
  const [password, setPassword] = useState<User | null>(null);
  const [deleting, setDeleting] = useState<User | null>(null);
  const act = useAction();
  const toast = useToast();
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
        <Button icon={UserPlus} onClick={() => setAdding(true)}>
          Add user
        </Button>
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
                  {u.admin ? <Badge tone="accent">Administrator</Badge> : <Badge>Share user</Badge>}
                  {u.sso && !u.share_password && <Badge tone="warn">No share password</Badge>}
                </span>
              </td>
              <td className="actions-cell">
                <Menu
                  label={`Actions for ${u.name}`}
                  items={[
                    { label: sso ? "Set share password" : "Set password", icon: KeyRound, onSelect: () => setPassword(u) },
                    !sso && { label: u.admin ? "Make share user" : "Make administrator", icon: u.admin ? ShieldOff : ShieldCheck, onSelect: () => setRole(u) },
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
          They lose access to every share. Their files stay.
        </Confirm>
      )}
    </Card>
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
