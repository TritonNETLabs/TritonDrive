import { type FormEvent, useState } from "react";
import { api, type Profile, type Volume } from "../api";
import { Confirm, Empty, ErrorBanner, Modal, PageHeader, TextField, Usage, useAction, useLoad } from "../components";
import { formatBytes, formatFree, formatTime, parseSize } from "../format";

/** Volumes creates and manages the pool's volumes. */
export function Volumes() {
  const volumes = useLoad(() => api.volumes());
  const profiles = useLoad(() => api.profiles());
  const pool = useLoad(() => api.pool());
  const [creating, setCreating] = useState(false);
  const [editing, setEditing] = useState<Volume | null>(null);
  const [deleting, setDeleting] = useState<Volume | null>(null);

  const noPool = pool.data && !pool.data.exists;
  return (
    <>
      <PageHeader
        title="Volumes"
        subtitle="A volume is a separate filesystem on the pool with its own redundancy and an optional size limit."
        actions={
          <button className="primary" onClick={() => setCreating(true)} disabled={!!noPool}>
            Create volume
          </button>
        }
      />
      <ErrorBanner error={volumes.error} />
      {noPool && (
        <Empty>
          Volumes live on the storage pool. <a href="#/pool">Create the pool</a> first.
        </Empty>
      )}
      {!noPool && volumes.data && volumes.data.length === 0 && <Empty>No volumes yet.</Empty>}
      <div className="list">
        {(volumes.data ?? []).map((v) => {
          const pr = profiles.data?.find((p) => p.name === v.profile);
          return (
            <div key={v.name} className="card row">
              <div className="grow">
                <div className="title">
                  <strong>{v.name}</strong>
                  <span className="pill neutral" title={pr?.description}>
                    {pr?.label ?? v.profile}
                  </span>
                </div>
                <Usage used={v.used} total={v.quota > 0 ? v.quota : v.free >= 0 ? v.used + v.free : 0} />
                <div className="facts">
                  <span>Free: {formatFree(v.free)}</span>
                  <span>Limit: {v.quota > 0 ? formatBytes(v.quota) : "none"}</span>
                  <span>Created {formatTime(v.created)}</span>
                </div>
              </div>
              <div className="actions">
                <a className="button" href={`#/files/${encodeURIComponent(v.name)}`}>
                  Browse
                </a>
                <button onClick={() => setEditing(v)}>Limit</button>
                <button className="danger" onClick={() => setDeleting(v)}>
                  Delete
                </button>
              </div>
            </div>
          );
        })}
      </div>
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
    </>
  );
}

export function CreateVolume({ profiles, onClose, onCreated }: { profiles: Profile[]; onClose: () => void; onCreated: () => void }) {
  const best = [...profiles].reverse().find((p) => p.available && p.survives > 0 && p.name !== "mirror3") ?? profiles.find((p) => p.available);
  const [name, setName] = useState("");
  const [profile, setProfile] = useState(best?.name ?? "single");
  const [quota, setQuota] = useState("");
  const act = useAction();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const q = parseSize(quota);
    if (q === null) {
      act.setError("Enter the limit as a size such as 1 TB, or leave it empty.");
      return;
    }
    if (await act.run(() => api.createVolume(name.trim(), profile, q))) onCreated();
  };
  return (
    <Modal title="Create a volume" onClose={onClose}>
      <form onSubmit={submit}>
        <div className="modal-body">
          <TextField label="Name" value={name} onChange={setName} required autoFocus placeholder="e.g. photos" help="Letters, digits, dots, hyphens and underscores." />
          <fieldset>
            <legend>Redundancy</legend>
            {profiles.map((p) => (
              <label key={p.name} className={`radio${p.available ? "" : " disabled"}`}>
                <input type="radio" name="profile" value={p.name} checked={profile === p.name} disabled={!p.available} onChange={() => setProfile(p.name)} />
                <span>
                  <strong>{p.label}</strong>
                  {!p.available && <em className="muted"> — needs {p.needs} accounts</em>}
                  <br />
                  <small className="muted">{p.description}</small>
                </span>
              </label>
            ))}
          </fieldset>
          <TextField label="Size limit" value={quota} onChange={setQuota} placeholder="No limit" help="Optional, for example 500 GB." />
        </div>
        <ErrorBanner error={act.error} />
        <div className="modal-foot">
          <button type="button" onClick={onClose}>
            Cancel
          </button>
          <button className="primary" disabled={act.busy}>
            {act.busy ? "Creating…" : "Create volume"}
          </button>
        </div>
      </form>
    </Modal>
  );
}

function VolumeLimit({ volume, onClose, onSaved }: { volume: Volume; onClose: () => void; onSaved: () => void }) {
  const [text, setText] = useState(volume.quota > 0 ? formatBytes(volume.quota) : "");
  const act = useAction();
  const save = async (e: FormEvent) => {
    e.preventDefault();
    const q = parseSize(text);
    if (q === null) {
      act.setError("Enter a size such as 500 GB, or leave it empty for no limit.");
      return;
    }
    if (await act.run(() => api.setVolumeQuota(volume.name, q))) {
      onSaved();
      onClose();
    }
  };
  return (
    <Modal title={`Size limit for ${volume.name}`} onClose={onClose}>
      <form onSubmit={save}>
        <div className="modal-body">
          <TextField label="Size limit" value={text} onChange={setText} placeholder="No limit" help={`${formatBytes(volume.used)} is in use. A lower limit stops the volume growing.`} />
        </div>
        <ErrorBanner error={act.error} />
        <div className="modal-foot">
          <button type="button" onClick={onClose}>
            Cancel
          </button>
          <button className="primary" disabled={act.busy}>
            Save
          </button>
        </div>
      </form>
    </Modal>
  );
}

function DeleteVolume({ volume, onClose, onDeleted }: { volume: Volume; onClose: () => void; onDeleted: () => void }) {
  const [typed, setTyped] = useState("");
  return (
    <Confirm
      title={`Delete ${volume.name}?`}
      confirmLabel="Delete volume and all its files"
      onClose={onClose}
      onConfirm={async () => {
        if (typed !== volume.name) throw new Error("Type the volume's name to confirm.");
        await api.deleteVolume(volume.name);
        onDeleted();
      }}
    >
      <p>
        Every file in <strong>{volume.name}</strong> ({formatBytes(volume.used)}) will be deleted. This cannot be undone.
      </p>
      <TextField label="Type the volume's name to confirm" value={typed} onChange={setTyped} />
    </Confirm>
  );
}
