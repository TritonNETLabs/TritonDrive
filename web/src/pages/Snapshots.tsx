import { type FormEvent, useState } from "react";
import { Camera, FolderOpen, History, Lock, RotateCcw, Trash2 } from "lucide-react";
import { api, type Snapshot, type SnapshotPolicy, type Volume } from "../api";
import { Badge, Button, Confirm, ErrorBanner, LinkButton, Modal, Skeleton, TextField, useAction, useLoad, useToast } from "../components";
import { formatAgo, formatBytes, formatTime, parentPath } from "../format";

// Volume snapshots (ADR-0021): the schedule and list on the Volumes page,
// and restoring from the file browser.

/** filesHref links to a folder of a volume, or of one of its snapshots. */
export function filesHref(volume: string, path: string, snapshot?: number) {
  return `#/files/${encodeURIComponent(volume)}?path=${encodeURIComponent(path)}${snapshot ? `&snapshot=${snapshot}` : ""}`;
}

/** scheduleSummary describes a volume's snapshot schedule in a few words. */
export function scheduleSummary(p?: SnapshotPolicy): string {
  if (!p) return "";
  const kept = (
    [
      [p.hourly, "hourly"],
      [p.daily, "daily"],
      [p.weekly, "weekly"],
      [p.monthly, "monthly"],
    ] as [number, string][]
  )
    .filter(([n]) => n > 0)
    .map(([n, what]) => `${n} ${what}`);
  if (kept.length === 0) return "Scheduled snapshots off";
  return `Keeps ${kept.join(" · ")}${p.lock_days > 0 ? ` · locked ${p.lock_days} day${p.lock_days === 1 ? "" : "s"}` : ""}`;
}

/** snapshotLabel names a snapshot for people: its label, or how it was taken. */
export function snapshotLabel(s: Snapshot): string {
  return s.name || (s.auto ? "Scheduled" : "Taken by hand");
}

function locked(s: Snapshot, now = Date.now()) {
  return !!s.locked_until && new Date(s.locked_until).getTime() > now;
}

const periods: [keyof SnapshotPolicy, string][] = [
  ["hourly", "Hourly"],
  ["daily", "Daily"],
  ["weekly", "Weekly"],
  ["monthly", "Monthly"],
];

/** SnapshotsDialog shows a volume's snapshots and schedule: take one now,
 * browse or delete one, change what the schedule keeps and the lock. */
export function SnapshotsDialog({ volume, onClose, onSaved }: { volume: Volume; onClose: () => void; onSaved: () => void }) {
  const list = useLoad(() => api.snapshots(volume.name, true), [volume.name]);
  const start = volume.snapshots ?? { hourly: 0, daily: 0, weekly: 0, monthly: 0, lock_days: 0 };
  const [form, setForm] = useState<Record<keyof SnapshotPolicy, string>>({
    hourly: String(start.hourly),
    daily: String(start.daily),
    weekly: String(start.weekly),
    monthly: String(start.monthly),
    lock_days: String(start.lock_days),
  });
  const [label, setLabel] = useState("");
  const [deleting, setDeleting] = useState<Snapshot | null>(null);
  const schedule = useAction();
  const take = useAction();
  const toast = useToast();

  const saveSchedule = async (e: FormEvent) => {
    e.preventDefault();
    const p = {} as SnapshotPolicy;
    for (const k of Object.keys(form) as (keyof SnapshotPolicy)[]) {
      const n = Number(form[k].trim() || "0");
      if (!Number.isInteger(n) || n < 0) {
        schedule.setError("Enter whole numbers of 0 or more.");
        return;
      }
      p[k] = n;
    }
    if (
      await schedule.run(async () => {
        await api.setSnapshotPolicy(volume.name, p);
        toast("ok", "Snapshot schedule saved");
      })
    )
      onSaved();
  };
  const takeNow = async (e: FormEvent) => {
    e.preventDefault();
    if (
      await take.run(async () => {
        await api.takeSnapshot(volume.name, label.trim());
        toast("ok", "Snapshot taken");
      })
    ) {
      setLabel("");
      list.reload();
    }
  };

  const snaps = list.data?.snapshots ?? [];
  return (
    <Modal
      title={`Snapshots of ${volume.name}`}
      description="Read-only copies of the whole volume as it was. They take space only as files change or are deleted."
      icon={History}
      onClose={onClose}
      wide
    >
      <div className="modal-body stack" style={{ gap: 22 }}>
        <form onSubmit={takeNow} className="row" style={{ gap: 10, alignItems: "flex-end", flexWrap: "wrap" }}>
          <div className="grow" style={{ minWidth: 180 }}>
            <TextField label="Label" value={label} onChange={setLabel} placeholder="Optional, for example Before the upgrade" />
          </div>
          <Button icon={Camera} loading={take.busy} style={{ marginBottom: 14 }}>
            Take snapshot now
          </Button>
        </form>
        <ErrorBanner error={take.error ?? list.error} />

        <section aria-label="Snapshots">
          <div className="spread" style={{ marginBottom: 8 }}>
            <h3 style={{ margin: 0 }}>Snapshots</h3>
            {list.data?.held !== undefined && (
              <span className="muted small">{formatBytes(list.data.held)} held only by snapshots</span>
            )}
          </div>
          {!list.data && !list.error && <Skeleton height={14} />}
          {list.data && snaps.length === 0 && <p className="muted small">No snapshots yet.</p>}
          {snaps.length > 0 && (
            <div className="table-wrap">
              <table>
                <thead>
                  <tr>
                    <th>Taken</th>
                    <th />
                  </tr>
                </thead>
                <tbody>
                  {snaps.map((s) => (
                    <tr key={s.id}>
                      <td>
                        <div>{formatTime(s.created)}</div>
                        <div className="muted small row" style={{ gap: 6, flexWrap: "wrap", marginTop: 2 }}>
                          <span>{snapshotLabel(s)}</span>
                          <span className="faint">· {formatAgo(s.created)}</span>
                          {locked(s) && (
                            <Badge tone="accent" title={`Nobody can delete it before ${formatTime(s.locked_until)}`}>
                              <Lock size={11} aria-hidden /> Locked until {formatTime(s.locked_until)}
                            </Badge>
                          )}
                        </div>
                      </td>
                      <td className="actions-cell nowrap">
                        <LinkButton href={filesHref(volume.name, "/", s.id)} size="sm" icon={FolderOpen}>
                          Browse
                        </LinkButton>
                        <Button
                          variant="ghost"
                          size="sm"
                          icon={Trash2}
                          aria-label={`Delete the snapshot of ${formatTime(s.created)}`}
                          title={locked(s) ? "Locked: it can't be deleted yet" : "Delete"}
                          disabled={locked(s)}
                          onClick={() => setDeleting(s)}
                        />
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </section>

        <form onSubmit={saveSchedule} aria-label="Schedule">
          <h3 style={{ margin: "0 0 4px" }}>Schedule</h3>
          <p className="muted small" style={{ marginTop: 0 }}>
            How many automatic snapshots to keep for each period, newest first. A snapshot is taken every hour, day, week or month, whichever is
            the shortest you keep. With all at 0, no more are taken and those already taken stay until you delete them.
          </p>
          <div className="grid-auto" style={{ gridTemplateColumns: "repeat(auto-fill, minmax(110px, 1fr))", gap: 10 }}>
            {periods.map(([k, name]) => (
              <TextField key={k} label={name} type="number" value={form[k]} onChange={(v) => setForm((f) => ({ ...f, [k]: v }))} />
            ))}
          </div>
          <TextField
            label="Lock each snapshot for (days)"
            type="number"
            value={form.lock_days}
            onChange={(v) => setForm((f) => ({ ...f, lock_days: v }))}
            help="Nobody, administrators included, can delete a locked snapshot or its volume. This protects your files if an administrator's sign-in is stolen. Lowering it later doesn't unlock snapshots already taken, and locked snapshots can't be deleted to free space. 0 for no lock."
          />
          <ErrorBanner error={schedule.error} />
          <Button variant="primary" loading={schedule.busy}>
            Save schedule
          </Button>
        </form>
      </div>
      <div className="modal-foot">
        <Button onClick={onClose}>Close</Button>
      </div>
      {deleting && (
        <Confirm
          title="Delete this snapshot?"
          confirmLabel="Delete snapshot"
          onClose={() => setDeleting(null)}
          onConfirm={async () => {
            await api.deleteSnapshot(volume.name, deleting.id);
            toast("ok", "Snapshot deleted");
            list.reload();
          }}
        >
          The snapshot of {formatTime(deleting.created)} will be deleted, with any earlier versions and deleted files only it kept. This can't be
          undone.
        </Confirm>
      )}
    </Modal>
  );
}

/** RestoreDialog brings a file, a folder or the whole volume back from a
 * snapshot: in place, or as a copy beside it. */
export function RestoreDialog({
  volume,
  snapshot,
  path,
  dir,
  onClose,
}: {
  volume: string;
  snapshot: Snapshot;
  path: string;
  dir: boolean;
  onClose: () => void;
}) {
  const whole = path === "/";
  const [replace, setReplace] = useState(false);
  const act = useAction();
  const toast = useToast();
  const what = whole ? `the whole of ${volume}` : path.split("/").pop();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    let at = "";
    if (
      await act.run(async () => {
        at = (await api.restore(volume, snapshot.id, path, replace)).path;
        toast("ok", replace ? `Restored ${what}` : `Restored a copy to ${at}`);
      })
    ) {
      onClose();
      window.location.hash = filesHref(volume, replace && whole ? "/" : parentPath(at));
    }
  };
  const choices = [
    {
      value: false,
      title: whole ? "Restore a copy into a new folder" : "Restore a copy beside it",
      help: `The copy is named after the snapshot's time. Nothing that's there now changes.`,
    },
    {
      value: true,
      title: whole ? "Put the whole volume back as it was" : `Replace the current ${dir ? "folder" : "file"}`,
      help: whole
        ? "Files added since are removed and changed ones go back. A snapshot of how things are now is taken first, so you can undo this."
        : "What's there now is kept in a new snapshot first, so you can undo this.",
    },
  ];
  return (
    <Modal title={`Restore ${what}`} description={`From the snapshot of ${formatTime(snapshot.created)}.`} icon={RotateCcw} onClose={onClose}>
      <form onSubmit={submit}>
        <div className="modal-body">
          <fieldset>
            <legend className="sr-only">How to restore</legend>
            <div className="choices">
              {choices.map((c) => (
                <label key={String(c.value)} className={`choice${replace === c.value ? " selected" : ""}`}>
                  <input type="radio" name="restore" checked={replace === c.value} onChange={() => setReplace(c.value)} />
                  <span style={{ flex: 1, minWidth: 0 }}>
                    <span className="choice-title">{c.title}</span>
                    <small>{c.help}</small>
                  </span>
                </label>
              ))}
            </div>
          </fieldset>
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          <Button variant={replace && whole ? "danger" : "primary"} loading={act.busy} icon={RotateCcw}>
            Restore
          </Button>
        </div>
      </form>
    </Modal>
  );
}
