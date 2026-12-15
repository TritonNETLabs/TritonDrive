import { useState } from "react";
import { KeyRound, Trash2 } from "lucide-react";
import { api, type NewS3Key, type S3Key } from "../api";
import { Alert, Button, Card, Checkbox, Confirm, CopyField, ErrorBanner, SelectField, Skeleton, TextField, useAction, useLoad, useToast } from "../components";
import { formatAgo } from "../format";

/** S3Keys lists S3 access keys and makes new ones (ADR-0032). S3 tools sign
 * every request with a secret the server must hold whole, so they can't
 * use a password: each tool or computer gets a key of its own, whose
 * secret is shown once. With forUser, an administrator manages someone
 * else's keys. */
export function S3Keys({ endpoint, forUser, makesBuckets }: { endpoint: string; forUser?: string; makesBuckets?: boolean }) {
  const keys = useLoad(() => (forUser ? api.userS3Keys(forUser) : api.myS3Keys()), [forUser]);
  const [name, setName] = useState("");
  const [made, setMade] = useState<NewS3Key | null>(null);
  const [deleting, setDeleting] = useState<S3Key | null>(null);
  const act = useAction();
  const make = () =>
    act.run(async () => {
      const k = forUser ? await api.createUserS3Key(forUser, name.trim()) : await api.createS3Key(name.trim());
      setMade(k);
      setName("");
      keys.reload();
    });
  return (
    <Card
      title={
        <span className="row" style={{ gap: 8 }}>
          <KeyRound size={16} aria-hidden />
          S3 access keys
        </span>
      }
      subtitle={
        <>
          Backup software, rclone, the AWS CLI and other S3 tools sign in with an access key: make one for each tool or computer. The endpoint is <code>{endpoint}</code>, and each share is a bucket of its name.
          {makesBuckets && " You can also make buckets with these tools: each new bucket is a share for you alone."}
        </>
      }
    >
      <div className="card-body stack" style={{ gap: 12 }}>
        {made && (
          <div className="stack" style={{ gap: 8 }}>
            <Alert tone="ok" title={`New key: ${made.name}`}>
              Copy the secret now: it won't be shown again.
            </Alert>
            <div>
              <div className="copy-label">Access key ID</div>
              <CopyField value={made.access_key} label="access key ID" />
            </div>
            <div>
              <div className="copy-label">Secret access key</div>
              <CopyField value={made.secret} label="secret access key" />
            </div>
          </div>
        )}
        <ErrorBanner error={act.error ?? keys.error} />
        {keys.data?.length === 0 && !made && (
          <p className="muted small" style={{ margin: 0 }}>
            No keys yet.
          </p>
        )}
        {!!keys.data?.length && (
          <table aria-label="S3 access keys">
            <tbody>
              {keys.data.map((k) => (
                <tr key={k.access_key}>
                  <td>
                    <div style={{ fontWeight: 600 }}>{k.name}</div>
                    <div className="faint small mono">{k.access_key}</div>
                  </td>
                  <td className="muted small">{k.last_used ? `Used ${formatAgo(k.last_used)}` : "Never used"}</td>
                  <td className="actions-cell">
                    <Button size="sm" variant="ghost" icon={Trash2} aria-label={`Delete key ${k.name}`} onClick={() => setDeleting(k)} />
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
        <form
          className="row field-row"
          onSubmit={(e) => {
            e.preventDefault();
            if (name.trim()) make();
          }}
        >
          <div className="grow">
            <TextField label="Key name" value={name} onChange={setName} placeholder="laptop, backups…" />
          </div>
          <Button type="submit" variant="primary" icon={KeyRound} loading={act.busy} disabled={!name.trim()}>
            Make a key
          </Button>
        </form>
      </div>
      {deleting && (
        <Confirm
          title={`Delete the key ${deleting.name}?`}
          confirmLabel="Delete key"
          onClose={() => setDeleting(null)}
          onConfirm={async () => {
            await (forUser ? api.deleteUserS3Key(forUser, deleting.access_key) : api.deleteS3Key(deleting.access_key));
            if (made?.access_key === deleting.access_key) setMade(null);
            keys.reload();
          }}
        >
          Tools signing in with it stop working at once.
        </Confirm>
      )}
    </Card>
  );
}

/** BucketsSetting picks where buckets made over S3 go (ADR-0072): a volume
 * and a folder. Each new bucket is a new folder there, open to the person
 * who made it. With no volume, no bucket can be made. */
export function BucketsSetting() {
  const place = useLoad(() => api.bucketPlace());
  const volumes = useLoad(() => api.volumes());
  const [volume, setVolume] = useState<string | null>(null);
  const [folder, setFolder] = useState<string | null>(null);
  const act = useAction();
  const toast = useToast();
  if (!place.data || !volumes.data) {
    const error = place.error ?? volumes.error;
    return error ? <ErrorBanner error={error} /> : <Skeleton height={14} width="50%" />;
  }
  const saved = place.data;
  const v = volume ?? saved.volume;
  const f = folder ?? saved.folder;
  const changed = v !== saved.volume || (v !== "" && f !== saved.folder);
  const save = () =>
    act.run(async () => {
      const p = await api.setBucketPlace({ volume: v, folder: v ? f : "/" });
      place.setData(p);
      setVolume(null);
      setFolder(null);
      toast("ok", p.volume ? "Buckets can be made over S3" : "Buckets can't be made over S3", p.volume ? `New buckets go in ${p.folder} on ${p.volume}.` : undefined);
    });
  return (
    <div className="stack" style={{ gap: 10 }}>
      <div className="grid-2" style={{ gap: 12 }}>
        <SelectField
          label="Volume"
          value={v}
          onChange={setVolume}
          options={[{ value: "", label: "None: no buckets can be made" }, ...volumes.data.map((x) => ({ value: x.name, label: x.name }))]}
        />
        {v && <TextField label="Folder" value={f} onChange={setFolder} help="Each bucket is a new folder in it. / is the top of the volume." mono />}
      </div>
      <p className="muted small" style={{ margin: 0 }}>
        Administrators can make buckets, and the users you allow on the Shares page. A new bucket is open only to the person who made it. You can change who has access like any other share.
      </p>
      <ErrorBanner error={act.error} />
      <div>
        <Button variant="primary" onClick={save} disabled={!changed} loading={act.busy}>
          Save
        </Button>
      </div>
    </div>
  );
}

/** PublicBucketsSetting turns public buckets on or off (ADR-0076): whether a
 * bucket's S3 policy can let anyone read it without a key. */
export function PublicBucketsSetting() {
  const setting = useLoad(() => api.publicBucketsSetting());
  const act = useAction();
  const toast = useToast();
  const set = (on: boolean) =>
    act.run(async () => {
      setting.setData(await api.setPublicBucketsSetting(on));
      toast("ok", on ? "Public buckets are on" : "Public buckets are off", on ? undefined : "No bucket can be read without a key until they're on again.");
    });
  if (!setting.data) return setting.error ? <ErrorBanner error={setting.error} /> : <Skeleton height={14} width="50%" />;
  return (
    <div className="stack" style={{ gap: 10 }}>
      <Checkbox
        label="Let a bucket be read by anyone, without a key"
        checked={setting.data.on}
        onChange={set}
        help="A bucket's S3 policy can then let anyone read it, with the access of whoever set the policy. Nobody can write without a key. Off, no bucket can be read without one, and the policies stay."
      />
      <ErrorBanner error={act.error} />
    </div>
  );
}
