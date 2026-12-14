import { type FormEvent, useEffect, useState } from "react";
import {
  ArrowDownToLine,
  Camera,
  CircleCheck,
  CircleX,
  Clock,
  CloudOff,
  CloudUpload,
  Database,
  Gauge,
  Layers,
  LoaderCircle,
  Package,
  Pencil,
  Plus,
  ScanSearch,
  Search,
  ShieldAlert,
  ShieldCheck,
  Trash2,
  Undo2,
  Wrench,
  Zap,
} from "lucide-react";
import {
  api,
  type Account,
  type BlockedProfile,
  type ChangesStatus,
  type FoundPool,
  type ImportedChanges,
  type ImportReport,
  type Job,
  type PackStatus,
  type PoolStatus,
  type Profile,
} from "../api";
import {
  Alert,
  Badge,
  Button,
  CapacityMeter,
  Card,
  Confirm,
  Empty,
  ErrorBanner,
  Health,
  LinkButton,
  Loading,
  Menu,
  Modal,
  PageHeader,
  ProviderIcon,
  Stat,
  TextField,
  healthToneOf,
  useAction,
  useLoad,
  useToast,
} from "../components";
import { agoInSentence, formatAgo, formatBytes, formatTime, parentPath } from "../format";
import { PoolSpeed, SpeedCell, usePerformance } from "../speed";
import { TroubleBadge, healthTitle, troubleOf } from "../trouble";
import { SpaceCard } from "./Space";

/** PackLine says how small blocks are packed together (ADR-0022). */
export function PackLine({ packs }: { packs: PackStatus }) {
  const dead = Math.max(0, packs.bytes - packs.live_bytes);
  return (
    <p
      className="muted small row"
      style={{ gap: 6, margin: 0, flexWrap: "wrap" }}
      title="Files under 1 MB, and the ends of bigger ones, are stored together in packs of about 4 MB: fewer, larger uploads."
    >
      <Package size={14} aria-hidden />
      <span>
        Small blocks: {packs.pieces.toLocaleString()} in {packs.packs.toLocaleString()} pack{packs.packs === 1 ? "" : "s"}
        {dead > 0 && ` · ${formatBytes(dead)} to reclaim`}
        {packs.waiting_blocks > 0
          ? ` · ${packs.waiting_blocks.toLocaleString()} (${formatBytes(packs.waiting_bytes)}) saved on this node, uploading within seconds`
          : " · all uploaded"}
      </span>
    </p>
  );
}

/** changesLate is how long changes may wait on this node before it is a problem, as for the alert. */
const changesLate = 10 * 60 * 1000;

/** ChangesLine says whether the pool's latest changes are in its accounts yet (ADR-0066). */
export function ChangesLine({ changes, now = Date.now() }: { changes: ChangesStatus; now?: number }) {
  let text: string;
  let late = false;
  let slowed = false;
  let why = "Changes to files, shares and users go to your accounts within seconds. A new machine can then bring the pool back as it was.";
  if (changes.since) {
    late = now - new Date(changes.since).getTime() >= changesLate;
    text = `Recent changes: some from ${agoInSentence(changes.since, now)} are only on this node, ${changes.error ? "the last try to send them failed" : "sending now"}`;
  } else if (!changes.saving) {
    text = "Recent changes: go with the next snapshot, then to your accounts within seconds";
  } else if (changes.slowed_to) {
    // Accounts refused uploads for sending too fast (ADR-0068).
    slowed = true;
    const every = changes.slowed_to < 1 ? changes.slowed_to.toFixed(1) : String(Math.round(changes.slowed_to));
    text = `Recent changes: sent every ${every} s for now, because an account said TritonDrive was sending too fast. Saves wait longer`;
    why = "Saves get quicker again once the accounts have taken everything for ten seconds.";
  } else {
    text = `Recent changes: each goes to ${changes.copies} account${changes.copies === 1 ? "" : "s"} within seconds`;
    if (changes.last_saved) text += ` · last sent ${agoInSentence(changes.last_saved, now)}`;
  }
  const Icon = late ? CloudOff : CloudUpload;
  const warn = late || slowed;
  return (
    <p
      className={`small row ${warn ? "" : "muted"}`}
      style={{ gap: 6, margin: 0, flexWrap: "wrap", color: warn ? "var(--warn-text)" : undefined }}
      title={changes.error || why}
    >
      <Icon size={14} aria-hidden />
      <span>{text}</span>
    </p>
  );
}

/** FastSavesLine names the volumes with faster saves: their saves finish before they reach the accounts (ADR-0067). */
export function FastSavesLine({ volumes }: { volumes: string[] }) {
  const one = volumes.length === 1;
  return (
    <p
      className="small row"
      style={{ gap: 6, margin: 0, flexWrap: "wrap", color: "var(--warn-text)" }}
      title="Their saves finish once on this machine's disk, and reach your accounts within seconds. Change it under Volumes, How it saves."
    >
      <Zap size={14} aria-hidden />
      <span>
        Faster saves on {one ? "volume" : "volumes"} {volumes.join(", ")}: {one ? "its" : "their"} last few seconds of saves are only on this machine
      </span>
    </p>
  );
}

/** importedChanges says how far an import got past its snapshot (ADR-0066). */
export function importedChanges(c: ImportedChanges): string {
  const parts: string[] = [];
  if (c.batches > 0) parts.push(`Changes made after the last snapshot came back too, up to ${formatTime(c.through)}.`);
  if (c.stopped) {
    parts.push(
      c.batches > 0
        ? "Later changes could not be read."
        : `Changes made after the last snapshot could not be read: the pool is as it was at ${formatTime(c.through)}.`,
    );
  }
  const names: Record<string, string> = { metadata: "volumes and files", system: "users and shares" };
  for (const f of c.failed ?? []) parts.push(`The changes to ${names[f] ?? f} could not be applied: they are as the snapshot had them.`);
  return parts.join(" ");
}

/** Pool creates, imports and runs the storage pool. */
export function Pool({ onChange }: { onChange: () => void }) {
  const pool = useLoad(() => api.pool());
  const accounts = useLoad(() => api.accounts());
  const profiles = useLoad(() => api.profiles());
  const perf = usePerformance();
  const act = useAction();
  const toast = useToast();
  const [removing, setRemoving] = useState<Account | null>(null);
  const [renaming, setRenaming] = useState(false);
  const perfOf = (name: string) => perf.data?.accounts.find((p) => p.name === name);

  const reload = () => {
    pool.reload();
    accounts.reload();
    profiles.reload();
  };
  // While background work runs, keep the page fresh.
  const running = pool.data?.jobs?.some((j) => j.running) || pool.data?.space?.rebalance?.running;
  useEffect(() => {
    if (!running) return;
    const t = setInterval(() => {
      pool.reload();
      accounts.reload();
    }, 3000);
    return () => clearInterval(t);
  }, [running]);

  if (!pool.data || !accounts.data) {
    return (
      <>
        <PageHeader title="Storage pool" />
        <ErrorBanner error={pool.error ?? accounts.error} />
        {!pool.error && !accounts.error && <Loading />}
      </>
    );
  }
  if (!pool.data.exists) {
    return (
      <NoPool
        accounts={accounts.data}
        onCreated={() => {
          reload();
          onChange();
        }}
      />
    );
  }
  const p = pool.data;
  const outside = accounts.data.filter((a) => !a.in_pool);
  const run = (fn: () => Promise<unknown>, done: string) =>
    act.run(async () => {
      await fn();
      toast("ok", done);
    }).then(reload);
  const overhead = p.logical_bytes > 0 ? p.stored_bytes / p.logical_bytes : 0;

  return (
    <>
      <PageHeader
        title="Storage pool"
        subtitle={
          <>
            “{p.name}” · created {formatTime(p.created)} · <span className="mono faint">{p.id}</span>
          </>
        }
        actions={
          <>
            <Button icon={Camera} onClick={() => run(api.snapshot, "Snapshot taken")} disabled={act.busy}>
              Snapshot now
            </Button>
            <Button icon={ShieldCheck} onClick={() => run(() => api.scrub(false), "Check started")} disabled={act.busy}>
              Check
            </Button>
            <Menu
              label="More pool actions"
              items={[
                { label: "Rename", icon: Pencil, onSelect: () => setRenaming(true) },
                { label: "Deep check (reads everything)", icon: ScanSearch, onSelect: () => run(() => api.scrub(true), "Deep check started") },
              ]}
            />
          </>
        }
      />
      <ErrorBanner error={act.error ?? pool.error} />
      <HealthBanner pool={p} />
      {(p.blocked ?? []).map((b) => (
        <SavingBlocked key={b.profile} blocked={b} />
      ))}

      <div className="stats">
        <Stat icon={Database} label="Data" value={formatBytes(p.logical_bytes)} hint={`${p.blocks.toLocaleString()} blocks`} />
        <Stat icon={Layers} label="Stored with redundancy" value={formatBytes(p.stored_bytes)} hint={overhead > 0 ? `${overhead.toFixed(2)}× the data` : "nothing stored yet"} />
        <Stat icon={ShieldCheck} label="Last check" value={formatAgo(p.last_light_scrub)} hint={`Deep check ${agoInSentence(p.last_deep_scrub)}`} tone="neutral" />
        <Stat icon={Clock} label="Metadata snapshot" value={formatAgo(p.last_snapshot)} hint="lets the pool be imported elsewhere" tone="neutral" />
      </div>
      {(p.packs?.on || p.changes || (p.fast_saves?.length ?? 0) > 0) && (
        <div style={{ display: "grid", gap: 4, margin: "-4px 0 18px" }}>
          {p.packs?.on && <PackLine packs={p.packs} />}
          {p.changes && <ChangesLine changes={p.changes} />}
          {p.fast_saves && p.fast_saves.length > 0 && <FastSavesLine volumes={p.fast_saves} />}
        </div>
      )}

      <div className="stack">
        {(p.lost_blocks ?? 0) > 0 && <LostFiles blocks={p.lost_blocks ?? 0} />}

        <SpaceCard pool={p} onChanged={reload} />

        {p.jobs && p.jobs.length > 0 && (
          <Card title="Background work">
            <ul className="steps">
              {p.jobs.map((j) => (
                <JobRow key={j.name + j.started} job={j} />
              ))}
            </ul>
          </Card>
        )}

        {perf.data && <PoolSpeed perf={perf.data} />}

        <Card
          title="Accounts in the pool"
          subtitle="Drain an account to move its data to the others before removing it."
          footer={
            outside.length > 0 && (
              <div className="row" style={{ flexWrap: "wrap" }}>
                <span className="muted small">Add to the pool:</span>
                {outside.map((a) =>
                  a.needs_size ? (
                    <LinkButton key={a.name} size="sm" icon={Gauge} href="#/accounts">
                      {a.name}: set its size first
                    </LinkButton>
                  ) : (
                    <Button key={a.name} size="sm" icon={Plus} aria-label={`Add ${a.name} to the pool`} onClick={() => run(() => api.addToPool(a.name), `${a.name} added to the pool`)} disabled={act.busy}>
                      {a.name}
                    </Button>
                  ),
                )}
              </div>
            )
          }
        >
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>Account</th>
                  <th style={{ width: "30%" }}>Space</th>
                  <th>Pool data</th>
                  <th>Speed</th>
                  <th>State</th>
                  <th />
                </tr>
              </thead>
              <tbody>
                {(p.accounts ?? []).map((a) => (
                  <tr key={a.name}>
                    <td>
                      <div className="row">
                        <div className="tile-icon neutral" style={{ width: 30, height: 30, borderRadius: 8 }}>
                          <ProviderIcon provider={a.provider} size={16} />
                        </div>
                        <div style={{ minWidth: 0 }}>
                          <div style={{ fontWeight: 600 }}>{a.name}</div>
                          <div className="faint small truncate" style={{ maxWidth: 260 }}>
                            {a.domain}
                          </div>
                        </div>
                      </div>
                    </td>
                    <td>
                      <CapacityMeter total={a.total} used={a.used} pool={a.stored} thin />
                      <div className="faint small" style={{ marginTop: 4 }}>
                        {a.total > 0 ? `${formatBytes(a.free)} free of ${formatBytes(a.total)}` : "No limit reported"}
                      </div>
                    </td>
                    <td className="nowrap">
                      {formatBytes(a.stored)}
                      <div className="faint small">{a.shards.toLocaleString()} shards</div>
                    </td>
                    <td className="nowrap">
                      <SpeedCell perf={perfOf(a.name)} onTested={perf.reload} />
                    </td>
                    <td>
                      {troubleOf(a) ? (
                        <TroubleBadge account={a} />
                      ) : a.draining ? (
                        <Badge tone="warn" dot>
                          {a.shards > 0 ? "Draining…" : "Drained"}
                        </Badge>
                      ) : (
                        <Badge tone="ok" dot>
                          Active
                        </Badge>
                      )}
                    </td>
                    <td className="actions-cell">
                      {!a.draining ? (
                        <Button size="sm" icon={ArrowDownToLine} onClick={() => run(() => api.drain(a.name, true), `Draining ${a.name}`)} disabled={act.busy} title="Move this account's data to the others so it can be removed">
                          Drain
                        </Button>
                      ) : (
                        <div className="actions" style={{ justifyContent: "flex-end", flexWrap: "nowrap" }}>
                          <Button size="sm" variant="ghost" icon={Undo2} onClick={() => run(() => api.drain(a.name, false), `Stopped draining ${a.name}`)} disabled={act.busy}>
                            Stop draining
                          </Button>
                          <Button size="sm" icon={Trash2} disabled={a.shards > 0} onClick={() => setRemoving(a)}>
                            Remove
                          </Button>
                        </div>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </Card>

        <Profiles profiles={profiles.data ?? []} />
      </div>

      {removing && (
        <Confirm
          title={`Remove ${removing.name} from the pool?`}
          confirmLabel="Remove from pool"
          onClose={() => setRemoving(null)}
          onConfirm={async () => {
            await api.removeFromPool(removing.name);
            toast("ok", `${removing.name} removed from the pool`);
            reload();
          }}
        >
          The account holds no pool data any more. It stays registered and can be added back later.
        </Confirm>
      )}
      {renaming && (
        <RenamePool
          name={p.name ?? ""}
          onClose={() => setRenaming(false)}
          onRenamed={() => {
            reload();
            onChange();
          }}
        />
      )}
    </>
  );
}

/** RenamePool gives the pool another name. It's only a label: shares and their addresses keep theirs. */
function RenamePool({ name, onClose, onRenamed }: { name: string; onClose: () => void; onRenamed: () => void }) {
  const [to, setTo] = useState(name);
  const act = useAction();
  const toast = useToast();
  const save = async (e: FormEvent) => {
    e.preventDefault();
    const next = to.trim();
    if (
      await act.run(async () => {
        await api.renamePool(next);
        toast("ok", `Pool renamed “${next}”`);
      })
    ) {
      onRenamed();
      onClose();
    }
  };
  return (
    <Modal title="Rename the storage pool" description="The name is only a label. Shares, their addresses and S3 buckets keep their own names." icon={Pencil} onClose={onClose}>
      <form onSubmit={save}>
        <div className="modal-body">
          <TextField label="New name" value={to} onChange={setTo} required autoFocus help="Up to 64 characters." />
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" loading={act.busy} disabled={to.trim() === "" || to.trim() === name}>
            Rename
          </Button>
        </div>
      </form>
    </Modal>
  );
}

/** SavingBlocked says which volumes can't take new files: too few accounts take uploads for their protection (ADR-0065). */
function SavingBlocked({ blocked: b }: { blocked: BlockedProfile }) {
  const one = b.volumes.length === 1;
  return (
    <Alert tone="bad" title={`New files can't be saved to ${one ? "volume" : "volumes"} ${b.volumes.join(", ")}.`}>
      {b.label} needs {b.needs} accounts that take uploads, and {b.taking} {b.taking === 1 ? "does" : "do"} now. Copies to {one ? "it" : "them"} fail until another account takes uploads again. The accounts on this page say why.
      Adding an account to the pool lets {one ? "it" : "them"} carry on.
    </Alert>
  );
}

const healthHint: Record<string, string> = {
  healthy: "Losing an account now loses nothing your volumes' redundancy covers.",
  degraded: "Repairs run in the background.",
  attention: "New data goes to the other accounts, if there are enough of them, until it recovers; its card under Cloud accounts says more.",
  lost: "Too few copies are left to rebuild them. Restore the files listed below from elsewhere, or delete them. If the missing copies come back, the next check finds them.",
};

export function HealthBanner({ pool }: { pool: PoolStatus }) {
  const tone = healthToneOf(pool.health);
  const Icon = tone === "ok" ? ShieldCheck : tone === "warn" ? Wrench : ShieldAlert;
  return (
    <div className="card banner">
      <div className={`tile-icon ${tone}`}>
        <Icon size={18} aria-hidden />
      </div>
      <div className="grow">
        <div className="banner-title">{healthTitle(pool)}</div>
        <div className="muted small">{healthHint[pool.health ?? "attention"] ?? healthHint.attention}</div>
      </div>
      <Health health={pool.health} />
    </div>
  );
}

/** At most this many lost files are listed; the count says how many more. */
const lostShown = 200;

/** LostFiles lists the files lost blocks leave unreadable (ADR-0040). */
function LostFiles({ blocks }: { blocks: number }) {
  const files = useLoad(() => api.lostFiles(), [blocks]);
  const list = files.data ?? [];
  return (
    <Card
      title="Files that can't be read"
      subtitle={
        files.data
          ? `${list.length.toLocaleString()} file${list.length === 1 ? "" : "s"} use${list.length === 1 ? "s" : ""} the ${blocks.toLocaleString()} lost block${blocks === 1 ? "" : "s"}, as the volumes are now.`
          : undefined
      }
    >
      <ErrorBanner error={files.error} />
      {!files.data && !files.error && <Loading rows={2} />}
      {files.data && list.length === 0 && <p className="card-body muted small">No file uses them any more: they go when their grace period ends.</p>}
      {list.length > 0 && (
        <div className="table-wrap">
          <table aria-label="Files that can't be read">
            <thead>
              <tr>
                <th>Volume</th>
                <th>File</th>
              </tr>
            </thead>
            <tbody>
              {list.slice(0, lostShown).map((f) => (
                <tr key={f.volume + "\0" + f.path}>
                  <td className="nowrap">{f.volume}</td>
                  <td className="mono">
                    <a href={`#/files/${encodeURIComponent(f.volume)}?path=${encodeURIComponent(parentPath(f.path))}`}>{f.path}</a>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
          {list.length > lostShown && <p className="card-body muted small">and {(list.length - lostShown).toLocaleString()} more</p>}
        </div>
      )}
    </Card>
  );
}

function jobLabel(name: string) {
  const [kind, arg] = name.split(":", 2);
  if (kind === "drain") return `Draining ${arg}`;
  if (kind === "rebalance") return "Rebalancing";
  if (kind === "scrub") return arg === "deep" ? "Deep check" : "Check";
  return name;
}

function JobRow({ job }: { job: Job }) {
  return (
    <li>
      {job.running ? (
        <LoaderCircle size={18} className="spin" style={{ color: "var(--accent)" }} aria-hidden />
      ) : job.error ? (
        <CircleX size={18} style={{ color: "var(--bad)" }} aria-hidden />
      ) : (
        <CircleCheck size={18} style={{ color: "var(--ok)" }} aria-hidden />
      )}
      <div style={{ flex: 1, minWidth: 0 }}>
        <div style={{ fontWeight: 550 }}>{jobLabel(job.name)}</div>
        <div className="muted small">{job.running ? `Started ${formatAgo(job.started)}` : job.error ? `failed: ${job.error}` : `Finished ${formatAgo(job.finished)}`}</div>
      </div>
    </li>
  );
}

function Shields({ n, of }: { n: number; of: number }) {
  return (
    <span className="row" style={{ gap: 3 }} aria-hidden>
      {Array.from({ length: Math.max(of, 1) }, (_, i) => (
        <ShieldCheck key={i} size={15} style={{ color: i < n ? "var(--ok)" : "var(--border-strong)" }} />
      ))}
    </span>
  );
}

function Profiles({ profiles }: { profiles: Profile[] }) {
  return (
    <Card title="Redundancy profiles" subtitle="Each volume chooses one. More become available as you add accounts.">
      <div className="card-body grid-3">
        {profiles.map((pr) => (
          <div key={pr.name} className="card" style={{ padding: 14, boxShadow: "none", opacity: pr.available ? 1 : 0.6 }}>
            <div className="spread">
              <span style={{ fontWeight: 600 }}>{pr.label}</span>
              {pr.available ? <Badge tone="ok">Available</Badge> : <Badge>Needs {pr.needs} accounts</Badge>}
            </div>
            <p className="muted small" style={{ margin: "6px 0 10px", minHeight: 38 }}>
              {pr.description}
            </p>
            <div className="spread small">
              <span className="row" style={{ gap: 6 }}>
                <Shields n={pr.survives} of={2} />
                <span className="muted">
                  survives {pr.survives} loss{pr.survives === 1 ? "" : "es"}
                </span>
              </span>
              <span className="muted">{pr.overhead.toFixed(1)}× space</span>
            </div>
            {pr.available && (
              <div className="faint small" style={{ marginTop: 6 }}>
                Room for {pr.free_data < 0 ? "any amount of data" : `${formatBytes(pr.free_data)} of data`}
              </div>
            )}
          </div>
        ))}
      </div>
    </Card>
  );
}

/** unlockLabel names what opens a found pool's key slots. */
function unlockLabel(f: FoundPool): string {
  if (f.keys === "legacy") return "Recovery key";
  const kinds = f.unlock ?? [];
  if (kinds.length === 1) return kinds[0] === "recovery" ? "Recovery key" : "Passphrase";
  return "Recovery key or passphrase";
}

function NoPool({ accounts, onCreated }: { accounts: Account[]; onCreated: () => void }) {
  const [name, setName] = useState("home");
  const [chosen, setChosen] = useState<string[]>(() => accounts.filter((a) => !a.needs_size).map((a) => a.name));
  const [found, setFound] = useState<FoundPool[] | null>(null);
  const [secrets, setSecrets] = useState<Record<string, string>>({});
  const [report, setReport] = useState<ImportReport | null>(null);
  const act = useAction();
  const toast = useToast();
  const toggle = (n: string, on: boolean) => setChosen((c) => (on ? [...c, n] : c.filter((x) => x !== n)));

  if (accounts.length === 0) {
    return (
      <>
        <PageHeader title="Storage pool" subtitle="Combine your accounts into one pool. Volumes live on the pool." />
        <Empty icon={Layers} title="Add your accounts first" action={<LinkButton href="#/accounts" variant="primary" icon={Plus}>Add your accounts</LinkButton>}>
          A pool is built from cloud accounts. Register at least one, and three or more for parity.
        </Empty>
      </>
    );
  }
  const create = async (e: FormEvent) => {
    e.preventDefault();
    if (
      await act.run(async () => {
        await api.createPool(name.trim(), chosen);
        toast("ok", `Pool “${name.trim()}” created`);
      })
    )
      onCreated();
  };
  const redundancy =
    chosen.length >= 6
      ? "up to double parity (survives two account losses)"
      : chosen.length >= 3
        ? "mirroring or parity (survives one account loss, or two with a triple mirror)"
        : chosen.length === 2
          ? "mirroring (survives one account loss)"
          : "no redundancy until you add more accounts";

  return (
    <>
      <PageHeader title="Storage pool" subtitle="Combine your accounts into one pool. Volumes live on the pool." />
      {report && (
        <Alert tone="ok" title={`Imported pool “${report.name}”.`} action={<Button size="sm" onClick={onCreated}>Continue</Button>}>
          {report.volumes} volumes, {report.shares} shares and {report.users} users restored.
          {report.changes && ` ${importedChanges(report.changes)}`}
        </Alert>
      )}
      <ErrorBanner error={act.error} />
      <div className="grid-2" style={{ alignItems: "start" }}>
        <Card title="Create a new pool" subtitle="Choose the accounts. You can add more later.">
          <form onSubmit={create} className="card-body">
            <TextField label="Pool name" value={name} onChange={setName} required />
            <fieldset>
              <legend>Accounts</legend>
              <div className="choices">
                {accounts.map((a) => (
                  <label key={a.name} className={`choice${chosen.includes(a.name) ? " selected" : ""}`}>
                    <input type="checkbox" checked={chosen.includes(a.name)} disabled={a.needs_size} onChange={(e) => toggle(a.name, e.target.checked)} />
                    <span style={{ flex: 1, minWidth: 0 }}>
                      <span className="choice-title">{a.name}</span>
                      <small className="truncate">{a.needs_size ? "Reports no size: set one under Cloud accounts first" : a.domain}</small>
                    </span>
                    <span className="muted small nowrap" style={{ alignSelf: "center" }}>
                      {a.needs_size ? "No size" : a.free >= 0 ? `${formatBytes(a.free)} free` : `up to ${formatBytes(a.quota)}`}
                    </span>
                  </label>
                ))}
              </div>
            </fieldset>
            <Alert>
              With {chosen.length} account{chosen.length === 1 ? "" : "s"} volumes can use {redundancy}.
            </Alert>
            <Button variant="primary" loading={act.busy} disabled={chosen.length === 0}>
              Create pool
            </Button>
          </form>
        </Card>
        <Card title="Import an existing pool" subtitle="Moving to a new machine? Bring a pool back from its accounts.">
          <div className="card-body stack" style={{ gap: 12 }}>
            <p className="muted small">
              Register the pool's accounts here under the same names, select them, and look for pools. Volumes, files, shares and share users come back from the pool's latest snapshot. You'll need
              one of the pool's recovery keys or passphrases.
            </p>
            <div>
              <Button icon={Search} onClick={() => act.run(async () => setFound(await api.scanPools(chosen)))} disabled={act.busy || chosen.length === 0}>
                Look for pools in the selected accounts
              </Button>
            </div>
            {found && found.length === 0 && <p className="muted small">No TritonDrive pool was found in those accounts.</p>}
            {found?.map((f) => (
              <form
                key={f.id}
                className="card stack"
                style={{ padding: 12, boxShadow: "none", gap: 10 }}
                aria-label={`Pool ${f.name}`}
                onSubmit={(e) => {
                  e.preventDefault();
                  act.run(async () => setReport(await api.importPool(f.id, chosen, secrets[f.id]?.trim())));
                }}
              >
                <div className="row">
                  <div className="tile-icon neutral">
                    <Layers size={18} aria-hidden />
                  </div>
                  <div style={{ flex: 1, minWidth: 0 }}>
                    <div style={{ fontWeight: 600 }}>{f.name}</div>
                    <div className="faint small truncate">
                      Snapshot {formatAgo(f.last_snapshot)} · {(f.accounts ?? []).join(", ")}
                    </div>
                  </div>
                  <Button type="submit" variant="primary" size="sm" loading={act.busy}>
                    Import
                  </Button>
                </div>
                {f.keys === "held" ? (
                  <p className="faint small" style={{ margin: 0 }}>
                    This machine already holds the pool's keys.
                  </p>
                ) : (
                  <TextField
                    label={unlockLabel(f)}
                    type={f.keys === "slots" && f.unlock?.length === 1 && f.unlock[0] === "recovery" ? "text" : "password"}
                    mono
                    value={secrets[f.id] ?? ""}
                    onChange={(v) => setSecrets((s) => ({ ...s, [f.id]: v }))}
                    autoComplete="off"
                    help={f.keys === "legacy" ? "This pool is from before key slots: give the recovery key downloaded from it then." : undefined}
                  />
                )}
              </form>
            ))}
          </div>
        </Card>
      </div>
    </>
  );
}
