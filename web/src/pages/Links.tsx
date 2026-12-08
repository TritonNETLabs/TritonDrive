import { type FormEvent, useState } from "react";
import { File as FileIcon, Folder, Link2, Lock, Pencil, Trash2 } from "lucide-react";
import { api, type LinkRequest, type Place, type PublicLink } from "../api";
import { Alert, Badge, Button, Card, Checkbox, Confirm, CopyField, ErrorBanner, Modal, PageHeader, SelectField, Skeleton, TextField, useAction, useLoad, useToast } from "../components";
import { formatAgo, formatTime } from "../format";

// Public links (ADR-0061): a file or a folder anyone with the address may
// see and download, read-only, as the person who made the link sees it.
// Off until an administrator turns them on.

/** linkAddress is a link's whole address: a relative one is on this page's host. */
export function linkAddress(l: PublicLink): string {
  if (!l.url) return "";
  return l.url.startsWith("/") ? window.location.origin + l.url : l.url;
}

const states: Record<Exclude<PublicLink["state"], "open">, { tone: "warn" | "bad" | "neutral"; label: string; title: string }> = {
  expired: { tone: "warn", label: "Expired", title: "Change its expiry to use it again." },
  gone: { tone: "bad", label: "Doesn't work", title: "What it opens was deleted or moved out of the share, or its maker can no longer read it." },
  off: { tone: "neutral", label: "Off", title: "Public links are off for this node or this share." },
  unavailable: { tone: "warn", label: "Not available now", title: "Its private volume is locked." },
};

function LinkState({ l }: { l: PublicLink }) {
  if (l.state === "open") return null;
  const s = states[l.state];
  return (
    <Badge tone={s.tone} title={s.title}>
      {s.label}
    </Badge>
  );
}

/** linkWhere is where what a link opens is now. */
function linkWhere(l: PublicLink): string {
  const top = l.share ? `share ${l.share}` : `volume ${l.volume}`;
  return l.path ? `${top}, ${l.path}` : top;
}

/** expiresText says when a link stops working. */
function expiresText(l: PublicLink): string {
  if (!l.expires) return "Never expires";
  return new Date(l.expires).getTime() < Date.now() ? `Expired ${formatAgo(l.expires)}` : `Expires ${formatTime(l.expires)}`;
}

/** expiryChoices are how long a link works, from now. */
const expiryChoices = [
  { value: "1", label: "1 day" },
  { value: "7", label: "7 days" },
  { value: "30", label: "30 days" },
  { value: "90", label: "90 days" },
  { value: "365", label: "1 year" },
  { value: "never", label: "Never expires" },
];

function expiry(choice: string): Pick<LinkRequest, "expires" | "never"> {
  if (choice === "never") return { never: true };
  return { expires: new Date(Date.now() + Number(choice) * 24 * 3600 * 1000).toISOString() };
}

/** LinksSetting turns public links on or off for the node. */
export function LinksSetting() {
  const setting = useLoad(() => api.linksSetting());
  const act = useAction();
  const toast = useToast();
  const set = (on: boolean) =>
    act.run(async () => {
      setting.setData(await api.setLinksSetting(on));
      toast("ok", on ? "Public links are on" : "Public links are off", on ? undefined : "No link works until they're on again.");
    });
  if (!setting.data) return setting.error ? <ErrorBanner error={setting.error} /> : <Skeleton height={14} width="50%" />;
  return (
    <div className="stack" style={{ gap: 10 }}>
      <Checkbox
        label="Let people share files and folders with a link"
        checked={setting.data.on}
        onChange={set}
        help="Anyone with a link can see and download what it opens, without an account. Administrators can make links anywhere; users only in shares that allow it. Off, every link stops working, and comes back when turned on."
      />
      <ErrorBanner error={act.error} />
      <a href="#/links" className="small">
        See every link
      </a>
    </div>
  );
}

/** LinksTable lists links, with their address for their maker, and removes them. */
function LinksTable({ links, everyone, onRemoved }: { links: PublicLink[]; everyone?: boolean; onRemoved: () => void }) {
  const [removing, setRemoving] = useState<PublicLink | null>(null);
  return (
    <>
      <div className="table-wrap">
        <table aria-label="Public links">
          <thead>
            <tr>
              <th>Opens</th>
              {everyone && <th className="hide-sm">Made by</th>}
              <th className="hide-sm">Downloads</th>
              <th className="hide-sm">Last used</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {links.map((l) => (
              <tr key={l.id}>
                <td style={{ maxWidth: 0, width: "55%" }}>
                  <div className="file-name">
                    {l.dir ? <Folder size={18} aria-hidden /> : <FileIcon size={18} aria-hidden />}
                    <span className="truncate">{l.name}</span>
                    {l.password && <Lock size={12} aria-label="Has a password" />}
                    <LinkState l={l} />
                  </div>
                  <div className="muted small truncate" style={{ paddingLeft: 28 }}>
                    {linkWhere(l)} · {expiresText(l)}
                  </div>
                  <div className="muted small show-sm" style={{ marginLeft: 28 }}>
                    {everyone && `By ${l.by} · `}
                    {l.downloads === 1 ? "1 download" : `${l.downloads} downloads`}
                  </div>
                  {l.url && (
                    <div style={{ paddingLeft: 28, marginTop: 6 }}>
                      <CopyField value={linkAddress(l)} label="link" />
                    </div>
                  )}
                </td>
                {everyone && <td className="muted hide-sm">{l.by}</td>}
                <td className="muted nowrap hide-sm">{l.downloads}</td>
                <td className="muted nowrap hide-sm">{l.last_used ? formatAgo(l.last_used) : "Never"}</td>
                <td className="actions-cell">
                  <Button size="sm" variant="ghost" icon={Trash2} aria-label={`Remove the link to ${l.name}`} onClick={() => setRemoving(l)} />
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      {removing && (
        <Confirm
          title={`Remove the link to ${removing.name}?`}
          confirmLabel="Remove link"
          onClose={() => setRemoving(null)}
          onConfirm={async () => {
            await (everyone ? api.deleteLink(removing.id) : api.deleteMyLink(removing.id));
            onRemoved();
          }}
        >
          It stops working at once for everyone who has it. {removing.dir ? "The folder" : "The file"} stays.
        </Confirm>
      )}
    </>
  );
}

/** PublicLinks is the administrators' page of every link. */
export function PublicLinks() {
  const links = useLoad(() => api.allLinks());
  const setting = useLoad(() => api.linksSetting());
  return (
    <>
      <PageHeader title="Public links" subtitle="Files and folders anyone with the address can see and download, without an account." />
      {setting.data && !setting.data.on && (
        <Alert
          tone="info"
          title="Public links are off"
          action={
            <a href="#/settings" className="btn sm">
              Settings
            </a>
          }
        >
          No link works, and none can be made. Turn them on in Settings.
        </Alert>
      )}
      <Card>
        <ErrorBanner error={links.error} />
        {!links.data && !links.error && (
          <div className="card-body">
            <Skeleton height={14} width="60%" />
          </div>
        )}
        {links.data?.length === 0 && (
          <div className="empty">
            <div className="tile-icon">
              <Link2 size={22} aria-hidden />
            </div>
            <h3>No links yet.</h3>
            <p>Make one from a file's or folder's menu: Share link.</p>
          </div>
        )}
        {!!links.data?.length && <LinksTable links={links.data} everyone onRemoved={links.reload} />}
      </Card>
    </>
  );
}

/** MyLinks lists the signed-in user's own links. */
export function MyLinks() {
  const links = useLoad(() => api.myLinks());
  if (!links.data?.length) return null;
  return (
    <Card
      title={
        <span className="row" style={{ gap: 8 }}>
          <Link2 size={16} aria-hidden />
          Your public links
        </span>
      }
      subtitle="Anyone with one of these addresses can see and download what it opens."
    >
      <LinksTable links={links.data} onRemoved={links.reload} />
    </Card>
  );
}

/** ShareLinkDialog makes a link to a file or folder at path in place,
 * and shows and changes the links already made to it. */
export function ShareLinkDialog({ place, path, name, dir, onClose }: { place: Place; path: string; name: string; dir: boolean; onClose: () => void }) {
  const at = typeof place === "string" ? { volume: place } : "share" in place ? { share: place.share } : "volume" in place ? { volume: place.volume } : {};
  const links = useLoad(async () => (await api.myLinks()).filter((l) => l.path === path && (at.share ? l.share === at.share : !l.share && l.volume === at.volume)), [path]);
  const [made, setMade] = useState<number | null>(null);
  const [editing, setEditing] = useState<PublicLink | null>(null);
  const [password, setPassword] = useState("");
  const [usePassword, setUsePassword] = useState(false);
  const [lasts, setLasts] = useState("30");
  const act = useAction();
  const toast = useToast();
  const make = (e: FormEvent) => {
    e.preventDefault();
    act.run(async () => {
      const l = await api.createLink({ ...at, path, ...expiry(lasts), ...(usePassword ? { password } : {}) });
      setMade(l.id);
      setPassword("");
      setUsePassword(false);
      links.reload();
      toast("ok", "Link made", "Copy it and send it to whoever needs it.");
    });
  };
  const list = links.data ?? [];
  return (
    <Modal title={`Share ${name}`} description={`Anyone with the link can see and download ${dir ? "this folder and what's in it" : "this file"}, without an account. Nothing can be changed through it.`} icon={Link2} onClose={onClose}>
      <div className="modal-body stack" style={{ gap: 14 }}>
        <ErrorBanner error={links.error} />
        {list.map((l) => (
          <div key={l.id} className={`link-card${made === l.id ? " new" : ""}`}>
            <CopyField value={linkAddress(l)} label="link" />
            <div className="spread small" style={{ gap: 8, flexWrap: "wrap" }}>
              <span className="muted row" style={{ gap: 6 }}>
                {l.password && <Lock size={12} aria-hidden />}
                {l.password ? "Password" : "No password"} · {expiresText(l)} · {l.downloads === 1 ? "1 download" : `${l.downloads} downloads`}
                <LinkState l={l} />
              </span>
              <span className="row" style={{ gap: 4 }}>
                <Button size="sm" variant="ghost" icon={Pencil} onClick={() => setEditing(l)}>
                  Change
                </Button>
                <Button
                  size="sm"
                  variant="ghost"
                  icon={Trash2}
                  aria-label="Remove this link"
                  onClick={() =>
                    act.run(async () => {
                      await api.deleteMyLink(l.id);
                      links.reload();
                      toast("ok", "Link removed", "It stopped working at once.");
                    })
                  }
                />
              </span>
            </div>
          </div>
        ))}
        <form className="stack" style={{ gap: 10 }} onSubmit={make} aria-label="New link">
          {list.length > 0 && <div className="copy-label">Another link</div>}
          <SelectField label="Works for" value={lasts} onChange={setLasts} options={expiryChoices} />
          <Checkbox label="Ask for a password" checked={usePassword} onChange={setUsePassword} help="Send the password another way than the link." />
          {usePassword && <TextField label="Password" type="password" value={password} onChange={setPassword} required autoComplete="new-password" help="At least 8 characters." />}
          <ErrorBanner error={act.error} />
          <div className="row" style={{ justifyContent: "flex-end", gap: 8 }}>
            <Button type="button" onClick={onClose}>
              Done
            </Button>
            <Button type="submit" variant="primary" icon={Link2} loading={act.busy}>
              Make a link
            </Button>
          </div>
        </form>
      </div>
      {editing && (
        <ChangeLinkDialog
          link={editing}
          onClose={() => setEditing(null)}
          onSaved={() => {
            links.reload();
            toast("ok", "Link changed");
          }}
        />
      )}
    </Modal>
  );
}

/** ChangeLinkDialog changes a link's expiry and password. */
function ChangeLinkDialog({ link, onClose, onSaved }: { link: PublicLink; onClose: () => void; onSaved: () => void }) {
  const [lasts, setLasts] = useState("keep");
  const [pw, setPw] = useState<"keep" | "none" | "new">("keep");
  const [password, setPassword] = useState("");
  const act = useAction();
  const save = async (e: FormEvent) => {
    e.preventDefault();
    const r: LinkRequest = { ...(lasts === "keep" ? {} : expiry(lasts)), ...(pw === "none" ? { password: "" } : pw === "new" ? { password } : {}) };
    if (await act.run(() => api.changeLink(link.id, r))) {
      onSaved();
      onClose();
    }
  };
  return (
    <Modal title={`Change the link to ${link.name}`} icon={Pencil} onClose={onClose}>
      <form onSubmit={save}>
        <div className="modal-body">
          <SelectField label="Works for" value={lasts} onChange={setLasts} options={[{ value: "keep", label: `As it is: ${expiresText(link).toLowerCase()}` }, ...expiryChoices.map((c) => ({ ...c, label: c.value === "never" ? c.label : `${c.label} from now` }))]} />
          <SelectField
            label="Password"
            value={pw}
            onChange={(v) => setPw(v as typeof pw)}
            options={[
              { value: "keep", label: link.password ? "Keep its password" : "No password, as now" },
              ...(link.password ? [{ value: "none", label: "No password" }] : []),
              { value: "new", label: link.password ? "A new password" : "Ask for a password" },
            ]}
            help={pw === "new" && link.password ? "People who opened it with the old one are asked for the new one." : undefined}
          />
          {pw === "new" && <TextField label="New password" type="password" value={password} onChange={setPassword} required autoComplete="new-password" />}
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
