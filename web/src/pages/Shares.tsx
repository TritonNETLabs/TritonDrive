import { type FormEvent, useState } from "react";
import { api, type Access, type Share, type User, type Volume } from "../api";
import { Checkbox, Confirm, Empty, ErrorBanner, Modal, Notice, PageHeader, TextField, useAction, useLoad } from "../components";

/** absolute turns a server-relative address into one for this browser. */
function absolute(addr: string) {
  return addr.startsWith("/") ? window.location.origin + addr : addr;
}

/** Shares manages share users and the shares they can reach. */
export function Shares({ sftpPort }: { sftpPort: number }) {
  const shares = useLoad(() => api.shares());
  const users = useLoad(() => api.users());
  const volumes = useLoad(() => api.volumes());
  const [editing, setEditing] = useState<Share | "new" | null>(null);
  const [deleting, setDeleting] = useState<Share | null>(null);
  const [connecting, setConnecting] = useState<Share | null>(null);

  return (
    <>
      <PageHeader
        title="Shares"
        subtitle="A share exposes a folder of a volume to chosen users. Map it as a network drive over WebDAV, or connect with any SFTP client."
        actions={
          <button className="primary" onClick={() => setEditing("new")} disabled={!volumes.data?.length}>
            Create share
          </button>
        }
      />
      <ErrorBanner error={shares.error} />
      {volumes.data?.length === 0 && (
        <Empty>
          Shares expose folders of volumes. <a href="#/volumes">Create a volume</a> first.
        </Empty>
      )}
      <div className="list">
        {(shares.data ?? []).map((s) => (
          <div key={s.name} className="card row">
            <div className="grow">
              <div className="title">
                <strong>{s.name}</strong>
                <span className="muted">
                  {s.volume}:{s.path}
                </span>
              </div>
              <div className="facts">
                {s.access.length === 0 && <span className="muted">Nobody has access yet.</span>}
                {s.access.map((a) => (
                  <span key={a.user} className={`pill ${a.writable ? "healthy" : "neutral"}`}>
                    {a.user} · {a.writable ? "read & write" : "read only"}
                  </span>
                ))}
              </div>
              <code className="address">{absolute(s.webdav)}</code>
            </div>
            <div className="actions">
              <button onClick={() => setConnecting(s)}>How to connect</button>
              <button onClick={() => setEditing(s)}>Edit</button>
              <button className="danger" onClick={() => setDeleting(s)}>
                Delete
              </button>
            </div>
          </div>
        ))}
      </div>
      <UsersSection users={users} />
      {editing && volumes.data && users.data && (
        <ShareDialog
          share={editing === "new" ? null : editing}
          volumes={volumes.data}
          users={users.data}
          onClose={() => setEditing(null)}
          onSaved={() => {
            setEditing(null);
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
  return (
    <Modal title={`Connect to ${share.name}`} onClose={onClose}>
      <div className="modal-body connect">
        <h3>WebDAV — map a network drive</h3>
        <code className="address">{dav}</code>
        <ul>
          <li>
            <strong>Windows:</strong> File Explorer → This PC → <em>Map network drive</em>, folder <code>{dav}</code>, tick <em>Connect using different credentials</em>.
          </li>
          <li>
            <strong>macOS:</strong> Finder → Go → <em>Connect to Server</em> (⌘K), enter <code>{dav}</code>.
          </li>
          <li>
            <strong>Linux:</strong> in Files use <code>{dav.replace(/^http/, "dav")}</code>, or mount with davfs2.
          </li>
        </ul>
        <p className="muted">Sign in with your share user's name and password. Windows requires HTTPS for WebDAV sign-in unless reconfigured.</p>
        {sftp && (
          <>
            <h3>SFTP</h3>
            <code className="address">{sftp}</code>
            <p className="muted">
              Use FileZilla, WinSCP, Cyberduck or <code>sftp -P {sftpPort} user@{host}</code>; the share is the folder <code>/{share.name}</code>.
            </p>
          </>
        )}
      </div>
    </Modal>
  );
}

function ShareDialog(props: { share: Share | null; volumes: Volume[]; users: User[]; onClose: () => void; onSaved: () => void }) {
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
    if (await act.run(() => (s ? api.updateShare(s.name, body) : api.createShare({ name: name.trim(), ...body })))) props.onSaved();
  };
  return (
    <Modal title={s ? `Edit share ${s.name}` : "Create a share"} onClose={props.onClose}>
      <form onSubmit={submit}>
        <div className="modal-body">
          {!s && <TextField label="Share name" value={name} onChange={setName} required autoFocus placeholder="e.g. family-photos" help="Part of the address people connect to." />}
          <label className="field">
            <span>Volume</span>
            <select value={volume} onChange={(e) => setVolume(e.target.value)}>
              {props.volumes.map((v) => (
                <option key={v.name}>{v.name}</option>
              ))}
            </select>
          </label>
          <TextField label="Folder" value={path} onChange={setPath} help="The folder inside the volume to share; created if missing. / shares the whole volume." />
          <fieldset>
            <legend>Who has access</legend>
            {props.users.length === 0 && <p className="muted">Create users below first.</p>}
            {props.users.map((u) => {
              const l = level(u.name);
              const value = l ? (l.writable ? "rw" : "ro") : "none";
              return (
                <label key={u.name} className="access">
                  <span>{u.name}</span>
                  <select aria-label={`Access for ${u.name}`} value={value} onChange={(e) => setLevel(u.name, e.target.value as "none" | "ro" | "rw")}>
                    <option value="none">No access</option>
                    <option value="ro">Read only</option>
                    <option value="rw">Read & write</option>
                  </select>
                </label>
              );
            })}
          </fieldset>
        </div>
        <ErrorBanner error={act.error} />
        <div className="modal-foot">
          <button type="button" onClick={props.onClose}>
            Cancel
          </button>
          <button className="primary" disabled={act.busy}>
            {s ? "Save" : "Create share"}
          </button>
        </div>
      </form>
    </Modal>
  );
}

function UsersSection({ users }: { users: ReturnType<typeof useLoad<User[]>> }) {
  const [adding, setAdding] = useState(false);
  const [password, setPassword] = useState<User | null>(null);
  const [deleting, setDeleting] = useState<User | null>(null);
  const act = useAction();
  return (
    <section className="card">
      <div className="section-head">
        <h2>Users</h2>
        <button onClick={() => setAdding(true)}>Add user</button>
      </div>
      <p className="muted">People who sign in to shares. Administrators can also sign in here to manage the NAS.</p>
      <ErrorBanner error={act.error ?? users.error} />
      <table>
        <tbody>
          {(users.data ?? []).map((u) => (
            <tr key={u.name}>
              <td>
                <strong>{u.name}</strong>
              </td>
              <td>{u.admin ? <span className="pill healthy">Administrator</span> : <span className="pill neutral">Share user</span>}</td>
              <td className="actions">
                <button onClick={() => setPassword(u)}>Set password</button>
                <button onClick={() => act.run(() => api.updateUser(u.name, { admin: !u.admin })).then(users.reload)}>{u.admin ? "Make share user" : "Make administrator"}</button>
                <button className="danger" onClick={() => setDeleting(u)}>
                  Delete
                </button>
              </td>
            </tr>
          ))}
        </tbody>
      </table>
      {adding && <UserDialog onClose={() => setAdding(false)} onSaved={users.reload} />}
      {password && <UserDialog user={password} onClose={() => setPassword(null)} onSaved={users.reload} />}
      {deleting && (
        <Confirm
          title={`Delete ${deleting.name}?`}
          confirmLabel="Delete user"
          onClose={() => setDeleting(null)}
          onConfirm={async () => {
            await api.deleteUser(deleting.name);
            users.reload();
          }}
        >
          They lose access to every share. Their files stay.
        </Confirm>
      )}
    </section>
  );
}

function UserDialog({ user, onClose, onSaved }: { user?: User; onClose: () => void; onSaved: () => void }) {
  const [name, setName] = useState("");
  const [pw, setPw] = useState("");
  const [admin, setAdmin] = useState(false);
  const [done, setDone] = useState(false);
  const act = useAction();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const ok = await act.run(() => (user ? api.updateUser(user.name, { password: pw }) : api.createUser(name.trim().toLowerCase(), pw, admin)));
    if (ok) {
      onSaved();
      if (user) setDone(true);
      else onClose();
    }
  };
  return (
    <Modal title={user ? `New password for ${user.name}` : "Add a user"} onClose={onClose}>
      <form onSubmit={submit}>
        <div className="modal-body">
          {!user && <TextField label="User name" value={name} onChange={setName} required autoFocus help="Lower-case letters, digits, dots, hyphens and underscores." />}
          <TextField label="Password" type="password" value={pw} onChange={setPw} required autoComplete="new-password" help="At least 8 characters." />
          {!user && <Checkbox label="Administrator" checked={admin} onChange={setAdmin} help="can sign in here and manage everything" />}
          {done && <Notice kind="ok">Password changed. The user's existing sessions were signed out.</Notice>}
        </div>
        <ErrorBanner error={act.error} />
        <div className="modal-foot">
          <button type="button" onClick={onClose}>
            {done ? "Close" : "Cancel"}
          </button>
          {!done && (
            <button className="primary" disabled={act.busy}>
              Save
            </button>
          )}
        </div>
      </form>
    </Modal>
  );
}
