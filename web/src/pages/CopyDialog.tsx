import { useEffect, useState } from "react";
import { Ban, CheckCircle2, CircleAlert, Copy, CopyCheck, X } from "lucide-react";
import { api, type CopyJob, type Place } from "../api";
import { Button, ErrorBanner, Modal, SelectField, useAction, useLoad, useToast } from "../components";
import { formatBytes, joinPath } from "../format";
import { FolderPicker } from "./MoveDialog";

// Copies (ADR-0062). In the same volume or share a copy shares the
// blocks of what it copies, so it is done at once whatever the size. An
// administrator may also copy into another volume: that runs in the
// background, and CopyJobs follows it.

/** CopyDialog picks a folder to copy names, now in from, into: in the same
 * place, or -- with volumes, for administrators -- in another volume. From
 * a snapshot, the copy goes into the live volume. */
export function CopyDialog({
  place,
  root,
  from,
  names,
  snapshot,
  otherVolumes,
  onClose,
  onCopied,
  onJob,
}: {
  place: Place;
  root: string;
  from: string;
  names: string[];
  snapshot?: number;
  /** An administrator may copy into other volumes too. */
  otherVolumes?: boolean;
  onClose: () => void;
  onCopied: (copied: string[], failed: string[]) => void;
  onJob?: (job: CopyJob) => void;
}) {
  const [volume, setVolume] = useState(root);
  const vols = useLoad(async () => (otherVolumes ? (await api.volumes()).map((v) => v.name) : null), [otherVolumes]);
  const volumes = vols.data;
  const [at, setAt] = useState(from);
  const act = useAction();
  const here = volume === root;
  const copying = new Set(names.map((n) => joinPath(from, n)));
  const inside = here && !snapshot && [...copying].some((m) => at === m || at.startsWith(m + "/"));
  const pick = (v: string) => {
    setVolume(v);
    setAt(v === root ? from : "/");
  };
  const copy = () =>
    act.run(async () => {
      if (!here) {
        const job = await api.copyToVolume(root, [...copying], volume, at, snapshot);
        onJob?.(job);
        onClose();
        return;
      }
      const copied: string[] = [];
      const failed: string[] = [];
      for (const n of names) {
        try {
          copied.push((await api.copy(place, joinPath(from, n), at, snapshot)).path);
        } catch (e) {
          failed.push(`${n}: ${e instanceof Error ? e.message : String(e)}`);
        }
      }
      onCopied(copied, failed);
      onClose();
    });
  const what = names.length === 1 ? names[0] : `${names.length} items`;
  // Where a copy goes: the live volume, even from a snapshot.
  const into: Place = here ? place : volume;
  return (
    <Modal
      title={`Copy ${what}`}
      description={here ? "Pick the folder to copy to. Copies here take no time and no extra space until they're changed." : "Copies to another volume run in the background."}
      icon={Copy}
      onClose={onClose}
    >
      <div className="modal-body stack" style={{ gap: 10 }}>
        {volumes && volumes.length > 1 && <SelectField label="Volume" value={volume} onChange={pick} options={volumes.map((v) => ({ value: v, label: v === root ? `${v} (this volume)` : v }))} />}
        <FolderPicker key={volume} place={into} root={volume} at={at} onAt={setAt} />
        <ErrorBanner error={act.error ?? (inside ? "A folder can't be copied into itself." : null)} />
      </div>
      <div className="modal-foot">
        <Button onClick={onClose}>Cancel</Button>
        <Button variant="primary" icon={CopyCheck} loading={act.busy} disabled={inside} onClick={copy}>
          Copy here
        </Button>
      </div>
    </Modal>
  );
}

const ended: Record<Exclude<CopyJob["state"], "running">, string> = {
  done: "Copied",
  cancelled: "Cancelled",
  failed: "Failed",
  stopped: "Stopped when the node stopped",
};

/** CopyJobs follows copies to another volume: those running, and those
 * started here once they end, until closed. */
export function CopyJobs({ volume, started, onClose }: { volume: string; started: string[]; onClose: () => void }) {
  const [jobs, setJobs] = useState<CopyJob[]>([]);
  const toast = useToast();
  const [tick, setTick] = useState(0);
  useEffect(() => {
    let live = true;
    api.copies().then(
      (all) => live && setJobs(all.filter((j) => (j.from === volume || j.to === volume) && (j.state === "running" || started.includes(j.id)))),
      () => {},
    );
    return () => {
      live = false;
    };
  }, [volume, started, tick]);
  const running = jobs.some((j) => j.state === "running");
  useEffect(() => {
    if (!running) return;
    const t = window.setInterval(() => setTick((n) => n + 1), 1500);
    return () => window.clearInterval(t);
  }, [running]);
  if (jobs.length === 0) return null;
  const cancel = async (j: CopyJob) => {
    try {
      await api.cancelCopy(j.id);
    } catch (e) {
      toast("bad", e instanceof Error ? e.message : String(e));
    }
    setTick((n) => n + 1);
  };
  return (
    <div className="uploads card" role="status" aria-live="polite" aria-label="Copies to other volumes">
      <div className="card-head">
        <h2 className="row" style={{ gap: 8 }}>
          <Copy size={16} aria-hidden />
          Copies to other volumes
        </h2>
        {!running && <Button size="sm" variant="ghost" icon={X} aria-label="Close" onClick={onClose} />}
      </div>
      {jobs.map((j) => {
        const what = j.sources.length === 1 ? j.sources[0].split("/").pop() : `${j.sources.length} items`;
        const where = `${j.to}${j.into === "/" ? "" : j.into}`;
        const part = j.total_bytes > 0 ? j.bytes / j.total_bytes : j.total_files > 0 ? j.files / j.total_files : 0;
        return (
          <div key={j.id} className="upload-row">
            <div className="spread small" style={{ marginBottom: 6, gap: 8 }}>
              <span className="truncate">
                {j.state === "running" ? "Copying" : ended[j.state]} {what} to {where}
              </span>
              {j.state === "running" ? (
                <span className="row" style={{ gap: 8 }}>
                  <span className="muted nowrap">
                    {formatBytes(j.bytes)} of {formatBytes(j.total_bytes)}
                  </span>
                  <Button size="sm" variant="ghost" icon={Ban} onClick={() => cancel(j)}>
                    Cancel
                  </Button>
                </span>
              ) : j.state === "done" ? (
                <CheckCircle2 size={16} aria-label="Done" className="ok-text" />
              ) : (
                <CircleAlert size={16} aria-label={ended[j.state]} className="bad-text" />
              )}
            </div>
            {j.state === "running" && (
              <div className="progress">
                <span style={{ width: `${Math.min(1, part) * 100}%` }} />
              </div>
            )}
            {j.error && <div className="small bad-text">{j.error}</div>}
          </div>
        );
      })}
    </div>
  );
}
