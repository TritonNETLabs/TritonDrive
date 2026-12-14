import { type FormEvent, useEffect, useState } from "react";
import { Database, FileText, FolderOpen, Gauge, History, KeyRound, Layers, Lock, LockKeyhole, Network, Pencil, Plus, Save, ShieldCheck, Trash2, Zap } from "lucide-react";
import { scheduleSummary, SnapshotsDialog } from "./Snapshots";
import { utcTime } from "./Space";
import { hostOf, VolumeTang } from "./Tang";
import { api, type Profile, type SignIn, type Volume, type VolumeMoving } from "../api";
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
  Notice,
  PageHeader,
  TextField,
  UsageMeter,
  useAction,
  useLoad,
  useToast,
} from "../components";
import { formatBytes, formatFree, formatTime, parseSize } from "../format";

const profileTone: Record<string, "neutral" | "accent" | "ok"> = { single: "neutral", mirror: "ok", mirror3: "ok", parity: "accent", parity2: "accent" };

/** maxDescription is how many characters a volume's description may hold,
 * as the server counts them. */
const maxDescription = 500;

/** characters counts a text's characters as the server does: by code
 * point, after the spaces around it go. */
function characters(text: string): number {
  return [...text.trim()].length;
}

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
  const [protecting, setProtecting] = useState<Volume | null>(null);
  const [renaming, setRenaming] = useState<Volume | null>(null);
  const [describing, setDescribing] = useState<Volume | null>(null);
  const [privatizing, setPrivatizing] = useState<Volume | null>(null);
  const [choosingSaves, setChoosingSaves] = useState<Volume | null>(null);
  // While files move to a new protection, their progress is looked at
  // every few seconds.
  const anyMoving = !!volumes.data?.some((v) => v.moving);
  const reloadVolumes = volumes.reload;
  useEffect(() => {
    if (!anyMoving) return;
    const t = window.setInterval(reloadVolumes, 5000);
    return () => window.clearInterval(t);
  }, [anyMoving, reloadVolumes]);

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
            // While its files move, the less protected of the two counts.
            const from = v.moving && profiles.data?.find((p) => p.name === v.moving?.from);
            const least = pr && from && from.survives < pr.survives ? from : pr;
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
                  {v.fast_saves && (
                    <Badge tone="warn" title={fastSavesRisk}>
                      Faster saves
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
                      { label: "Change protection", icon: ShieldCheck, onSelect: () => setProtecting(v) },
                      { label: "Rename", icon: Pencil, onSelect: () => setRenaming(v) },
                      { label: v.description ? "Edit description" : "Add description", icon: FileText, onSelect: () => setDescribing(v) },
                      !v.private && { label: "Make private", icon: LockKeyhole, onSelect: () => setPrivatizing(v) },
                      { label: "Set size limit", icon: Gauge, onSelect: () => setEditing(v) },
                      { label: "How it saves", icon: Save, onSelect: () => setChoosingSaves(v) },
                      { label: "Snapshots", icon: History, onSelect: () => setSnapshots(v) },
                      { label: "Delete volume", icon: Trash2, danger: true, onSelect: () => setDeleting(v) },
                    ]}
                  />
                </div>
                {v.description && (
                  <p className="item-note muted small" title={v.description}>
                    {v.description}
                  </p>
                )}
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
                {v.moving && <Moving moving={v.moving} profiles={profiles.data ?? []} />}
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
                <SavesLine volume={v} />
                <div className="spread">
                  <span className="muted small row" style={{ gap: 6 }}>
                    <ShieldCheck size={14} aria-hidden />
                    {least ? survives(least.survives) : v.profile} · {formatFree(v.free)} free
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
      {protecting && profiles.data && (
        <VolumeProtection volume={protecting} profiles={profiles.data} onClose={() => setProtecting(null)} onSaved={volumes.reload} />
      )}
      {renaming && <RenameVolume volume={renaming} onClose={() => setRenaming(null)} onRenamed={volumes.reload} />}
      {describing && <DescribeVolume volume={describing} onClose={() => setDescribing(null)} onSaved={volumes.reload} />}
      {privatizing && <MakePrivate volume={privatizing} onClose={() => setPrivatizing(null)} onDone={volumes.reload} />}
      {choosingSaves && <VolumeSaves volume={choosingSaves} onClose={() => setChoosingSaves(null)} onSaved={volumes.reload} />}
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
  const [description, setDescription] = useState("");
  const act = useAction();
  const toast = useToast();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const q = parseSize(quota);
    if (q === null) {
      act.setError("Enter the limit as a size such as 1 TB, or leave it empty.");
      return;
    }
    if (characters(description) > maxDescription) {
      act.setError(`Shorten the description to ${maxDescription} characters.`);
      return;
    }
    if (
      await act.run(async () => {
        await api.createVolume(name.trim(), profile, q, priv, description.trim());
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
          <TextField
            label="Description"
            value={description}
            onChange={setDescription}
            rows={2}
            placeholder="What it holds and where it comes from"
            help={`Optional. Only administrators see it. Up to ${maxDescription} characters.`}
          />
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

/** survives says how many accounts a profile can lose. */
function survives(n: number): string {
  return `Survives ${n} account loss${n === 1 ? "" : "es"}`;
}

/** Moving shows a volume's files moving to its new protection, or why
 * they wait. */
function Moving({ moving: m, profiles }: { moving: VolumeMoving; profiles: Profile[] }) {
  const to = profiles.find((p) => p.name === m.to)?.label ?? m.to;
  const why =
    m.paused === "limits"
      ? `Paused until ${m.paused_until ? utcTime(m.paused_until) : "tomorrow"}: the accounts reached today's share of their daily limits.`
      : m.paused === "unreachable"
        ? "Paused: an account isn't answering. It tries again every few minutes."
        : m.paused === "space"
          ? "Paused: the pool has no room for it. Add an account, or give the accounts more room."
          : m.paused === "error"
            ? "Paused: something went wrong. It tries again every few minutes."
            : null;
  return (
    <div className="stack" style={{ gap: 6 }}>
      <span className="small" style={{ fontWeight: 550 }}>
        {m.total > 0 ? `Moving to ${to}: ${formatBytes(m.done)} of ${formatBytes(m.total)}` : `Moving to ${to}: getting ready`}
      </span>
      <div className="progress" role="progressbar" aria-label={`Moving to ${to}`} aria-valuemin={0} aria-valuemax={Math.max(m.total, 1)} aria-valuenow={m.done}>
        <span style={{ width: `${m.total > 0 ? Math.min(100, (m.done / m.total) * 100) : 0}%` }} />
      </div>
      {why && (
        <span className="muted small" title={m.error}>
          {why}
        </span>
      )}
    </div>
  );
}

/** VolumeProtection changes a volume's protection (ADR-0052). The whole
 * volume must fit at the new protection: old copies are kept a while. */
function VolumeProtection({ volume: v, profiles, onClose, onSaved }: { volume: Volume; profiles: Profile[]; onClose: () => void; onSaved: () => void }) {
  const [profile, setProfile] = useState(v.profile);
  const act = useAction();
  const toast = useToast();
  const label = (name: string) => profiles.find((p) => p.name === name)?.label ?? name;
  const current = profiles.find((p) => p.name === v.profile);
  const chosen = profiles.find((p) => p.name === profile);
  const m = v.moving;
  const changed = profile !== v.profile;
  const goingBack = !!m && profile === m.from;
  // Going back, only what has moved moves back.
  const need = goingBack && m.total > 0 ? Math.round((v.used * m.done) / m.total) : v.used;
  const room = chosen?.free_data ?? -1;
  const short = changed && room >= 0 && need > room;
  const lost = chosen && current && chosen.survives < current.survives ? chosen.survives + 1 : 0;
  const save = async (e: FormEvent) => {
    e.preventDefault();
    if (
      await act.run(async () => {
        await api.setVolumeProfile(v.name, profile);
        toast("ok", goingBack ? `Going back to ${label(profile)}` : `Moving ${v.name} to ${label(profile)}`);
      })
    ) {
      onSaved();
      onClose();
    }
  };
  return (
    <Modal title={`Protection for ${v.name}`} description="How many accounts it can lose without losing files." icon={ShieldCheck} onClose={onClose} wide>
      <form onSubmit={save}>
        <div className="modal-body">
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
                    <small>
                      {survives(p.survives)}
                      {p.name === v.profile ? " · current" : ""}
                    </small>
                  </span>
                </label>
              ))}
            </div>
          </fieldset>
          {m && !changed && (
            <p className="muted small">
              Its files are moving from {label(m.from)}. To stop, choose {label(m.from)} again.
            </p>
          )}
          {changed && (
            <>
              <p className="muted small">
                {goingBack
                  ? `Files that have moved go back to ${label(profile)}. `
                  : "New files get it at once. Files already there move in the background, within the accounts' daily limits. "}
                Old copies are kept for an hour or more, so it needs room for {formatBytes(need)} at {label(profile)}
                {room >= 0 ? `; the pool has room for ${formatBytes(room)}.` : "."}
              </p>
              {short && <Notice kind="warn">There isn't enough room. Add an account, or give the accounts more room.</Notice>}
              {lost > 0 && (
                <Notice kind="warn">
                  {lost === 1 ? "If an account is lost" : `If ${lost} accounts are lost at once`}, files in this volume can be lost.
                </Notice>
              )}
            </>
          )}
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" loading={act.busy} disabled={!changed || short || !chosen?.available}>
            Change protection
          </Button>
        </div>
      </form>
    </Modal>
  );
}

/** RenameVolume gives a volume another name. Shares keep theirs. */
function RenameVolume({ volume, onClose, onRenamed }: { volume: Volume; onClose: () => void; onRenamed: () => void }) {
  const [name, setName] = useState(volume.name);
  const act = useAction();
  const toast = useToast();
  const locked = !!volume.private && !!volume.locked;
  const save = async (e: FormEvent) => {
    e.preventDefault();
    const to = name.trim();
    if (
      await act.run(async () => {
        await api.renameVolume(volume.name, to);
        toast("ok", `Volume renamed “${to}”`);
      })
    ) {
      onRenamed();
      onClose();
    }
  };
  return (
    <Modal title={`Rename ${volume.name}`} description="Shares keep their own names, so computers using them go on as before." icon={Pencil} onClose={onClose}>
      <form onSubmit={save}>
        <div className="modal-body">
          <TextField label="New name" value={name} onChange={setName} required autoFocus help="Letters, digits, dots, hyphens, and underscores." />
          {locked && <Notice kind="warn">It's locked. Open it first, then rename it.</Notice>}
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" loading={act.busy} disabled={locked || name.trim() === volume.name}>
            Rename
          </Button>
        </div>
      </form>
    </Modal>
  );
}

/** DescribeVolume changes a volume's description, a note for
 * administrators; an empty one removes it. */
function DescribeVolume({ volume, onClose, onSaved }: { volume: Volume; onClose: () => void; onSaved: () => void }) {
  const was = volume.description ?? "";
  const [text, setText] = useState(was);
  const act = useAction();
  const toast = useToast();
  const next = text.trim();
  const count = characters(text);
  const tooLong = count > maxDescription;
  const save = async (e: FormEvent) => {
    e.preventDefault();
    if (
      await act.run(async () => {
        await api.setVolumeDescription(volume.name, next);
        toast("ok", next ? `Description saved for ${volume.name}` : `Description removed from ${volume.name}`);
      })
    ) {
      onSaved();
      onClose();
    }
  };
  return (
    <Modal title={`Description for ${volume.name}`} description="A note about what it holds. Only administrators see it." icon={FileText} onClose={onClose}>
      <form onSubmit={save}>
        <div className="modal-body">
          <TextField
            label="Description"
            value={text}
            onChange={setText}
            rows={4}
            autoFocus
            placeholder="What it holds and where it comes from"
            help={tooLong ? `${count} of ${maxDescription} characters. Shorten it to save it.` : `${count} of ${maxDescription} characters. Leave it empty to remove it.`}
          />
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" loading={act.busy} disabled={tooLong || next === was}>
            Save
          </Button>
        </div>
      </form>
    </Modal>
  );
}

/** fastSavesRisk is what faster saves risk, in a sentence. */
const fastSavesRisk = "Saves finish before they reach your accounts. If this machine or its disk is lost, the last few seconds of saves are lost with it.";

/** waitText says how long a wait took, in seconds. */
export function waitText(seconds: number): string {
  if (seconds < 0.1) return "under 0.1 s";
  if (seconds < 10) return `${seconds.toFixed(1)} s`;
  return `${Math.round(seconds)} s`;
}

/** SavesLine says how a volume's saves reach the accounts (ADR-0067):
 * how long they wait for them, or that faster saves don't. */
export function SavesLine({ volume: v }: { volume: Volume }) {
  if (v.fast_saves) {
    return (
      <span className="small row" style={{ gap: 6, color: "var(--warn-text)" }} title={fastSavesRisk}>
        <Zap size={14} aria-hidden />
        Faster saves: the last few seconds of saves are only on this machine
      </span>
    );
  }
  const s = v.saves;
  let text = "Saves finish once they're in your accounts";
  let title = "Nothing a save has finished is lost if this machine is.";
  if (s && s.count > 0) {
    text = `Saves wait about ${waitText(s.average_seconds)} for your accounts`;
    if (s.failed > 0) text += ` · ${s.failed.toLocaleString()} took too long and failed`;
    title = `Of the last ${Math.min(s.count, 100).toLocaleString()} saves. The longest waited ${waitText(s.longest_seconds)}. ${title}`;
  }
  return (
    <span className="muted small row" style={{ gap: 6 }} title={title}>
      <Save size={14} aria-hidden />
      {text}
    </span>
  );
}

/** VolumeSaves chooses how a volume's saves finish (ADR-0067): once in
 * the accounts, or sooner, with faster saves. */
export function VolumeSaves({ volume: v, onClose, onSaved }: { volume: Volume; onClose: () => void; onSaved: () => void }) {
  const [fast, setFast] = useState(!!v.fast_saves);
  const act = useAction();
  const toast = useToast();
  const changed = fast !== !!v.fast_saves;
  const save = async (e: FormEvent) => {
    e.preventDefault();
    if (
      await act.run(async () => {
        await api.setVolumeFastSaves(v.name, fast);
        toast("ok", fast ? `Faster saves on for ${v.name}` : `${v.name}'s saves wait for your accounts`);
      })
    ) {
      onSaved();
      onClose();
    }
  };
  return (
    <Modal title={`How ${v.name} saves`} description="When a program's save counts as done." icon={Save} onClose={onClose} wide>
      <form onSubmit={save}>
        <div className="modal-body">
          <fieldset>
            <legend>Saves</legend>
            <div className="choices two">
              <label className={`choice${!fast ? " selected" : ""}`}>
                <input type="radio" name="saves" value="wait" checked={!fast} onChange={() => setFast(false)} />
                <span style={{ flex: 1, minWidth: 0 }}>
                  <span className="choice-title">Wait for your accounts</span>
                  <small>A save finishes once it's in your accounts. Nothing saved is lost if this machine is. Recommended.</small>
                </span>
              </label>
              <label className={`choice${fast ? " selected" : ""}`}>
                <input type="radio" name="saves" value="fast" checked={fast} onChange={() => setFast(true)} />
                <span style={{ flex: 1, minWidth: 0 }}>
                  <span className="choice-title">Faster saves</span>
                  <small>A save finishes once it's on this machine's disk, and reaches your accounts within seconds. For databases, virtual machine disks and apps that save very often.</small>
                </span>
              </label>
            </div>
          </fieldset>
          {!v.fast_saves && v.saves && v.saves.count > 0 && <p className="muted small">Its saves wait about {waitText(v.saves.average_seconds)} for your accounts now.</p>}
          {fast && <Notice kind="warn">If this machine or its disk is lost, the last few seconds of saves are lost with it.</Notice>}
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" loading={act.busy} disabled={!changed}>
            Change
          </Button>
        </div>
      </form>
    </Modal>
  );
}

/** MakePrivate gives a volume a key of its own (ADR-0052). */
function MakePrivate({ volume, onClose, onDone }: { volume: Volume; onClose: () => void; onDone: () => void }) {
  const toast = useToast();
  return (
    <Confirm
      title={`Make ${volume.name} private?`}
      confirmLabel="Make private"
      onClose={onClose}
      onConfirm={async () => {
        await api.makeVolumePrivate(volume.name);
        toast("ok", `Volume “${volume.name}” is private`);
        onDone();
      }}
    >
      <p style={{ marginBottom: 10 }}>
        It gets a key of its own. After a restart it stays locked until one of its members or an administrator signs in. Its members are the users its
        shares give access to. Nothing is uploaded again.
      </p>
      <p style={{ marginBottom: 10 }}>
        Someone with this node's recovery key and an old copy of its records can still read the files in it now, until those files change. To avoid
        that, make a new private volume and copy the files into it instead.
      </p>
      <p>A private volume can't be made normal again.</p>
    </Confirm>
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
