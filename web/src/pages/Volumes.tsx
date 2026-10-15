import { type FormEvent, useState } from "react";
import { Database, FolderOpen, Gauge, History, KeyRound, Layers, Lock, Network, Plus, ShieldCheck, Trash2 } from "lucide-react";
import { scheduleSummary, SnapshotsDialog } from "./Snapshots";
import { hostOf, VolumeTang } from "./Tang";
import { api, type Profile, type SignIn, type Volume } from "../api";
import {
  Badge,
  Button,
  Checkbox,
  Confirm,
  Empty,
  ErrorBanner,
  LinkButton,
  Loading,
  Menu,
  Modal,
  PageHeader,
  TextField,
  UsageMeter,
  useAction,
  useLoad,
  useToast,
} from "../components";
import { formatBytes, formatFree, formatTime, parseSize } from "../format";

const profileTone: Record<string, "neutral" | "accent" | "ok"> = { single: "neutral", mirror: "ok", mirror3: "ok", parity: "accent", parity2: "accent" };

/** Volumes creates and manages the pool's volumes. signIn says how a
 * change that asks for proof again gets it. */
export function Volumes({ signIn }: { signIn?: SignIn } = {}) {
  const volumes = useLoad(() => api.volumes());
  const profiles = useLoad(() => api.profiles());
  const pool = useLoad(() => api.pool());
  // The Tang servers that open private volumes (ADR-0048): extra, so an
  // error leaves the page as it is.
  const tang = useLoad(() => api.tangServers());
  const [choosingTang, setChoosingTang] = useState<Volume | null>(null);
  const [creating, setCreating] = useState(false);
  const [editing, setEditing] = useState<Volume | null>(null);
  const [deleting, setDeleting] = useState<Volume | null>(null);
  const [snapshots, setSnapshots] = useState<Volume | null>(null);
  const [opening, setOpening] = useState<Volume | null>(null);
  const [locking, setLocking] = useState<Volume | null>(null);

  const noPool = pool.data && !pool.data.exists;
  const create = (
    <Button variant="primary" icon={Plus} onClick={() => setCreating(true)} disabled={!!noPool}>
      Create volume
    </Button>
  );
  return (
    <>
      <PageHeader title="Volumes" subtitle="A volume is a separate filesystem on the pool with its own redundancy and an optional size limit." actions={create} />
      <ErrorBanner error={volumes.error} />
      {!volumes.data && !volumes.error && <Loading rows={2} />}
      {noPool && (
        <Empty icon={Layers} title="Create the storage pool first" action={<LinkButton href="#/pool" variant="primary">Create the pool</LinkButton>}>
          Volumes live on the storage pool. Create the pool from your cloud accounts first.
        </Empty>
      )}
      {!noPool && volumes.data && volumes.data.length === 0 && (
        <Empty icon={Database} title="Create your first volume" action={create}>
          Choose how many account failures it should survive, and optionally limit its size.
        </Empty>
      )}
      {volumes.data && volumes.data.length > 0 && (
        <div className="grid-auto">
          {volumes.data.map((v) => {
            const pr = profiles.data?.find((p) => p.name === v.profile);
            const total = v.quota > 0 ? v.quota : v.free >= 0 ? v.used + v.free : 0;
            const through = v.private ? (tang.data ?? []).filter((t) => t.volumes.some((x) => x.volume === v.name)) : [];
            const bound = through.some((t) => t.volumes.some((x) => x.volume === v.name && x.bound));
            return (
              <article key={v.name} className="card item-card" aria-label={v.name}>
                <div className="item-head">
                  <div className="tile-icon">
                    <Database size={18} aria-hidden />
                  </div>
                  <div style={{ flex: 1, minWidth: 0 }}>
                    <div className="item-title truncate">{v.name}</div>
                    <div className="faint small">Created {formatTime(v.created)}</div>
                  </div>
                  {v.private && (
                    <Badge
                      tone={v.locked ? "warn" : "neutral"}
                      title={v.locked ? "Private and locked: its files are refused until someone opens it." : "Private: it has its own key, and is open."}
                    >
                      {v.locked ? "Locked" : "Private"}
                    </Badge>
                  )}
                  <Badge tone={profileTone[v.profile] ?? "neutral"} title={pr?.description}>
                    {pr?.label ?? v.profile}
                  </Badge>
                  <Menu
                    label={`Actions for ${v.name}`}
                    items={[
                      v.private && v.locked && { label: "Open", icon: KeyRound, onSelect: () => setOpening(v) },
                      v.private && !v.locked && { label: "Lock", icon: Lock, onSelect: () => setLocking(v) },
                      v.private && { label: "Tang servers", icon: Network, onSelect: () => setChoosingTang(v) },
                      { label: "Set size limit", icon: Gauge, onSelect: () => setEditing(v) },
                      { label: "Snapshots", icon: History, onSelect: () => setSnapshots(v) },
                      { label: "Delete volume", icon: Trash2, danger: true, onSelect: () => setDeleting(v) },
                    ]}
                  />
                </div>
                <div>
                  <div className="spread" style={{ marginBottom: 8, alignItems: "baseline" }}>
                    <span>
                      <span style={{ fontSize: 20, fontWeight: 650, letterSpacing: "-0.02em" }}>{formatBytes(v.used)}</span>
                      <span className="muted small"> used</span>
                    </span>
                    <span className="muted small">{v.quota > 0 ? `of ${formatBytes(v.quota)} limit` : "no size limit"}</span>
                  </div>
                  <UsageMeter used={v.used} total={total} />
                </div>
                {v.snapshots && (
                  <div className="spread">
                    <span className="muted small row" style={{ gap: 6 }}>
                      <History size={14} aria-hidden />
                      {scheduleSummary(v.snapshots)}
                    </span>
                    <Button size="sm" icon={History} onClick={() => setSnapshots(v)}>
                      Snapshots
                    </Button>
                  </div>
                )}
                {through.length > 0 && (
                  <span
                    className="muted small row"
                    style={{ gap: 6 }}
                    title={bound ? "When TritonDrive starts, the server's answer opens it." : "Its key is sealed for the server the next time someone opens it."}
                  >
                    <Network size={14} aria-hidden />
                    {bound ? `Opens through Tang: ${through.map((t) => hostOf(t.url)).join(", ")}` : "Opens through Tang once it's next open"}
                  </span>
                )}
                <div className="spread">
                  <span className="muted small row" style={{ gap: 6 }}>
                    <ShieldCheck size={14} aria-hidden />
                    {pr ? `Survives ${pr.survives} account loss${pr.survives === 1 ? "" : "es"}` : v.profile} · {formatFree(v.free)} free
                  </span>
                  {v.locked ? (
                    <Button size="sm" icon={KeyRound} onClick={() => setOpening(v)}>
                      Open
                    </Button>
                  ) : (
                    <LinkButton href={`#/files/${encodeURIComponent(v.name)}`} size="sm" icon={FolderOpen}>
                      Browse
                    </LinkButton>
                  )}
                </div>
              </article>
            );
          })}
        </div>
      )}
      {creating && profiles.data && (
        <CreateVolume
          profiles={profiles.data}
          onClose={() => setCreating(false)}
          onCreated={() => {
            setCreating(false);
            volumes.reload();
          }}
        />
      )}
      {editing && <VolumeLimit volume={editing} onClose={() => setEditing(null)} onSaved={volumes.reload} />}
      {deleting && <DeleteVolume volume={deleting} onClose={() => setDeleting(null)} onDeleted={volumes.reload} />}
      {snapshots && <SnapshotsDialog volume={snapshots} onClose={() => setSnapshots(null)} onSaved={volumes.reload} />}
      {opening && <OpenVolume volume={opening.name} onClose={() => setOpening(null)} onOpened={volumes.reload} />}
      {locking && <LockVolume volume={locking} onClose={() => setLocking(null)} onLocked={volumes.reload} />}
      {choosingTang && <VolumeTang volume={choosingTang} servers={tang.data ?? []} signIn={signIn} onClose={() => setChoosingTang(null)} onSaved={tang.reload} />}
    </>
  );
}

export function CreateVolume({ profiles, onClose, onCreated }: { profiles: Profile[]; onClose: () => void; onCreated: () => void }) {
  const best = [...profiles].reverse().find((p) => p.available && p.survives > 0 && p.name !== "mirror3") ?? profiles.find((p) => p.available);
  const [name, setName] = useState("");
  const [profile, setProfile] = useState(best?.name ?? "single");
  const [quota, setQuota] = useState("");
  const [priv, setPriv] = useState(false);
  const act = useAction();
  const toast = useToast();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const q = parseSize(quota);
    if (q === null) {
      act.setError("Enter the limit as a size such as 1 TB, or leave it empty.");
      return;
    }
    if (
      await act.run(async () => {
        await api.createVolume(name.trim(), profile, q, priv);
        toast("ok", `Volume “${name.trim()}” created`);
      })
    )
      onCreated();
  };
  return (
    <Modal title="Create a volume" description="A separate filesystem on the pool." icon={Database} onClose={onClose} wide>
      <form onSubmit={submit}>
        <div className="modal-body">
          <TextField label="Name" value={name} onChange={setName} required autoFocus placeholder="photos" help="Letters, digits, dots, hyphens, and underscores." />
          <fieldset>
            <legend>Redundancy</legend>
            <div className="choices two">
              {profiles.map((p) => (
                <label key={p.name} className={`choice${profile === p.name ? " selected" : ""}${p.available ? "" : " disabled"}`}>
                  <input type="radio" name="profile" value={p.name} checked={profile === p.name} disabled={!p.available} onChange={() => setProfile(p.name)} />
                  <span style={{ flex: 1, minWidth: 0 }}>
                    <span className="spread">
                      <span className="choice-title">{p.label}</span>
                      <span className="faint small nowrap">{p.available ? `${p.overhead.toFixed(1)}× space` : `needs ${p.needs} accounts`}</span>
                    </span>
                    <small>{p.description}</small>
                  </span>
                </label>
              ))}
            </div>
          </fieldset>
          <TextField label="Size limit" value={quota} onChange={setQuota} placeholder="No limit" help="Optional, for example 500 GB." />
          <Checkbox
            label="Private"
            checked={priv}
            onChange={setPriv}
            help="its own key. After a restart it stays locked until one of its members or an administrator signs in. Its members are the users its shares give access to."
          />
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" loading={act.busy}>
            Create volume
          </Button>
        </div>
      </form>
    </Modal>
  );
}

function VolumeLimit({ volume, onClose, onSaved }: { volume: Volume; onClose: () => void; onSaved: () => void }) {
  const [text, setText] = useState(volume.quota > 0 ? formatBytes(volume.quota) : "");
  const act = useAction();
  const toast = useToast();
  const save = async (e: FormEvent) => {
    e.preventDefault();
    const q = parseSize(text);
    if (q === null) {
      act.setError("Enter a size such as 500 GB, or leave it empty for no limit.");
      return;
    }
    if (
      await act.run(async () => {
        await api.setVolumeQuota(volume.name, q);
        toast("ok", q > 0 ? `Limit set to ${formatBytes(q)}` : "Limit removed");
      })
    ) {
      onSaved();
      onClose();
    }
  };
  return (
    <Modal title={`Size limit for ${volume.name}`} description={`${formatBytes(volume.used)} is in use. A lower limit stops the volume growing.`} icon={Gauge} onClose={onClose}>
      <form onSubmit={save}>
        <div className="modal-body">
          <TextField label="Size limit" value={text} onChange={setText} placeholder="No limit" autoFocus />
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

/** OpenVolume opens a locked private volume (ADR-0045) with the password of
 * whoever is signed in, or one of this node's recovery keys or passphrases.
 * Given a share instead, it opens the volume the share is on with their
 * password, by the share's name: its users needn't know the volume's
 * (ADR-0051). */
export function OpenVolume(props: ({ volume: string } | { share: string }) & { onClose: () => void; onOpened: () => void }) {
  const { onClose, onOpened } = props;
  const share = "share" in props;
  const name = "share" in props ? props.share : props.volume;
  const [secret, setSecret] = useState("");
  const act = useAction();
  const toast = useToast();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (
      await act.run(async () => {
        if (share) {
          await api.openShare(name, secret);
          toast("ok", `Share “${name}” opened`);
        } else {
          await api.openVolume(name, secret);
          toast("ok", `Volume “${name}” opened`);
        }
      })
    ) {
      onOpened();
      onClose();
    }
  };
  return (
    <Modal title={`Open ${name}`} description="It is private, and locked: its files are refused until someone opens it." icon={KeyRound} onClose={onClose}>
      <form onSubmit={submit}>
        <div className="modal-body">
          <TextField
            label="Your password"
            type="password"
            value={secret}
            onChange={setSecret}
            required
            autoFocus
            autoComplete="current-password"
            help={share ? undefined : "Or one of this node's recovery keys or passphrases."}
          />
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" loading={act.busy}>
            {share ? "Open share" : "Open volume"}
          </Button>
        </div>
      </form>
    </Modal>
  );
}

function LockVolume({ volume, onClose, onLocked }: { volume: Volume; onClose: () => void; onLocked: () => void }) {
  const toast = useToast();
  return (
    <Confirm
      title={`Lock ${volume.name}?`}
      confirmLabel="Lock volume"
      onClose={onClose}
      onConfirm={async () => {
        await api.lockVolume(volume.name);
        toast("ok", `Volume “${volume.name}” locked`);
        onLocked();
      }}
    >
      Its files are refused over every protocol until one of its members signs in, or someone opens it here. Programs with its files open get errors.
    </Confirm>
  );
}

function DeleteVolume({ volume, onClose, onDeleted }: { volume: Volume; onClose: () => void; onDeleted: () => void }) {
  const [typed, setTyped] = useState("");
  const toast = useToast();
  return (
    <Confirm
      title={`Delete ${volume.name}?`}
      confirmLabel="Delete volume and all its files"
      onClose={onClose}
      onConfirm={async () => {
        if (typed !== volume.name) throw new Error("Type the volume's name to confirm.");
        await api.deleteVolume(volume.name);
        toast("ok", `Volume “${volume.name}” deleted`);
        onDeleted();
      }}
    >
      <p style={{ marginBottom: 14 }}>
        Every file in <strong>{volume.name}</strong> ({formatBytes(volume.used)}) and all its snapshots will be deleted. This can't be undone.
      </p>
      <TextField label="Type the volume's name to confirm" value={typed} onChange={setTyped} />
    </Confirm>
  );
}
