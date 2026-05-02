import { type FormEvent, useState } from "react";
import { api, type User } from "../api";
import { ErrorBanner, Notice, PageHeader, TextField, useAction, useLoad } from "../components";

/** Settings: the Google OAuth client, the recovery key and signing out. */
export function Settings({ user, onSignOut }: { user: User; onSignOut: () => void }) {
  return (
    <>
      <PageHeader title="Settings" />
      <GoogleClient />
      <RecoveryKey user={user} />
      <section className="card">
        <h2>Session</h2>
        <p className="muted">Signed in as {user.name}.</p>
        <button
          onClick={async () => {
            await api.logout();
            onSignOut();
          }}
        >
          Sign out
        </button>
      </section>
    </>
  );
}

function GoogleClient() {
  const g = useLoad(() => api.google());
  const [id, setId] = useState("");
  const [secret, setSecret] = useState("");
  const [saved, setSaved] = useState(false);
  const act = useAction();
  const save = async (e: FormEvent) => {
    e.preventDefault();
    if (await act.run(() => api.setGoogle(id, secret))) {
      setSaved(true);
      setSecret("");
      g.reload();
    }
  };
  return (
    <section className="card">
      <h2>Google Drive sign-in</h2>
      <p className="muted">
        To add Google Drive accounts, create an OAuth client of type <em>Web application</em> in the Google Cloud console (APIs &amp; Services →
        Credentials), enable the Google Drive API, and add this redirect URI:
      </p>
      {g.data?.redirect_url ? (
        <code className="address">{g.data.redirect_url}</code>
      ) : (
        <Notice kind="warn">Set the server's public URL (TD_PUBLIC_URL) first; Google needs a fixed address to return to.</Notice>
      )}
      {g.data?.configured && <Notice kind="ok">A client is configured ({g.data.client_id}). Enter new values to replace it.</Notice>}
      <form onSubmit={save}>
        <TextField label="Client ID" value={id} onChange={setId} required />
        <TextField label="Client secret" type="password" value={secret} onChange={setSecret} required autoComplete="off" />
        {saved && <Notice kind="ok">Saved.</Notice>}
        <ErrorBanner error={act.error ?? g.error} />
        <button className="primary" disabled={act.busy}>
          Save Google client
        </button>
      </form>
    </section>
  );
}

function RecoveryKey({ user }: { user: User }) {
  const [password, setPassword] = useState("");
  const act = useAction();
  const download = async (e: FormEvent) => {
    e.preventDefault();
    await act.run(async () => {
      const { key } = await api.recoveryKey(password);
      const url = URL.createObjectURL(new Blob([key], { type: "application/octet-stream" }));
      const a = document.createElement("a");
      a.href = url;
      a.download = "tritondrive-recovery.key";
      a.click();
      URL.revokeObjectURL(url);
      setPassword("");
    });
  };
  return (
    <section className="card">
      <h2>Recovery key</h2>
      <p className="muted">
        Everything in the pool is encrypted with this key. Keep a copy somewhere safe and away from this machine: without it, a pool cannot be imported on new
        hardware, and nobody can recover it.
      </p>
      <form onSubmit={download}>
        <TextField label={`Password for ${user.name}`} type="password" value={password} onChange={setPassword} required autoComplete="current-password" />
        <ErrorBanner error={act.error} />
        <button disabled={act.busy}>Download recovery key</button>
      </form>
    </section>
  );
}
