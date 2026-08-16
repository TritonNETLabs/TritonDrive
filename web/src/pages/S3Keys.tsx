import { useState } from "react";
import { KeyRound, Trash2 } from "lucide-react";
import { api, type NewS3Key, type S3Key } from "../api";
import { Alert, Button, Card, Confirm, CopyField, ErrorBanner, TextField, useAction, useLoad } from "../components";
import { formatAgo } from "../format";

/** S3Keys lists S3 access keys and makes new ones (ADR-0032). S3 tools sign
 * every request with a secret the server must hold whole, so they can't
 * use a password: each tool or computer gets a key of its own, whose
 * secret is shown once. With forUser, an administrator manages someone
 * else's keys. */
export function S3Keys({ endpoint, forUser }: { endpoint: string; forUser?: string }) {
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
          className="row"
          style={{ alignItems: "flex-end", gap: 8 }}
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
