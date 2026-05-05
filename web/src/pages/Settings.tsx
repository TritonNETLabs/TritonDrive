import { type FormEvent, type ReactNode, useState } from "react";
import { Cloud, KeyRound, LogOut, Monitor, Moon, Palette, Sun } from "lucide-react";
import { api, type User } from "../api";
import { Alert, Button, Card, CopyField, ErrorBanner, PageHeader, TextField, useAction, useLoad, useToast } from "../components";
import type { Theme } from "../theme";

function Section({ icon: Icon, title, subtitle, children }: { icon: typeof Cloud; title: string; subtitle: ReactNode; children: ReactNode }) {
  return (
    <Card
      title={
        <span className="row" style={{ gap: 10 }}>
          <span className="tile-icon neutral" style={{ width: 30, height: 30, borderRadius: 8 }}>
            <Icon size={16} aria-hidden />
          </span>
          {title}
        </span>
      }
      subtitle={subtitle}
    >
      <div className="card-body">{children}</div>
    </Card>
  );
}

/** Settings: appearance, the Google OAuth client, the recovery key and
 * the session. */
export function Settings({ user, onSignOut, theme, setTheme }: { user: User; onSignOut: () => void; theme?: Theme; setTheme?: (t: Theme) => void }) {
  return (
    <>
      <PageHeader title="Settings" subtitle="Appearance, Google sign-in, the recovery key, and your session." />
      <div className="stack" style={{ maxWidth: 820 }}>
        {theme && setTheme && (
          <Section icon={Palette} title="Appearance" subtitle="Follow your system, or choose light or dark.">
            <div className="segmented" role="group" aria-label="Theme">
              {(
                [
                  ["system", "System", Monitor],
                  ["light", "Light", Sun],
                  ["dark", "Dark", Moon],
                ] as const
              ).map(([value, label, Icon]) => (
                <button key={value} type="button" aria-pressed={theme === value} onClick={() => setTheme(value)}>
                  <Icon size={14} aria-hidden />
                  {label}
                </button>
              ))}
            </div>
          </Section>
        )}
        <GoogleClient />
        <RecoveryKey user={user} />
        <Section icon={LogOut} title="Session" subtitle={`Signed in as ${user.name}.`}>
          <Button
            icon={LogOut}
            onClick={async () => {
              await api.logout();
              onSignOut();
            }}
          >
            Sign out
          </Button>
        </Section>
      </div>
    </>
  );
}

function GoogleClient() {
  const g = useLoad(() => api.google());
  const [id, setId] = useState("");
  const [secret, setSecret] = useState("");
  const [saved, setSaved] = useState(false);
  const act = useAction();
  const toast = useToast();
  const save = async (e: FormEvent) => {
    e.preventDefault();
    if (await act.run(() => api.setGoogle(id, secret))) {
      setSaved(true);
      setSecret("");
      toast("ok", "Google client saved");
      g.reload();
    }
  };
  return (
    <Section
      icon={Cloud}
      title="Google Drive sign-in"
      subtitle={
        <>
          Create an OAuth client of type <em>Web application</em> in the Google Cloud console (APIs and Services → Credentials), enable the Google Drive API, and add this redirect URI.
        </>
      }
    >
      {g.data?.redirect_url ? (
        <div style={{ marginBottom: 16 }}>
          <div className="copy-label">Redirect URI</div>
          <CopyField value={g.data.redirect_url} label="redirect URI" />
        </div>
      ) : (
        <Alert tone="warn">Set the server's public URL (TD_PUBLIC_URL) first. Google needs a fixed address to return to.</Alert>
      )}
      {g.data?.configured && <Alert tone="ok">A client is configured ({g.data.client_id}). Enter new values to replace it.</Alert>}
      <form onSubmit={save}>
        <div className="grid-2" style={{ gap: 12 }}>
          <TextField label="Client ID" value={id} onChange={setId} required />
          <TextField label="Client secret" type="password" value={secret} onChange={setSecret} required autoComplete="off" />
        </div>
        {saved && <Alert tone="ok">Saved.</Alert>}
        <ErrorBanner error={act.error ?? g.error} />
        <Button variant="primary" loading={act.busy}>
          Save Google client
        </Button>
      </form>
    </Section>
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
    <Section
      icon={KeyRound}
      title="Recovery key"
      subtitle="Everything in the pool is encrypted with this key. Keep a copy somewhere safe and away from this machine: without it, nobody can import the pool on new hardware."
    >
      <form onSubmit={download}>
        <div style={{ maxWidth: 380 }}>
          <TextField label={`Password for ${user.name}`} type="password" value={password} onChange={setPassword} required autoComplete="current-password" />
        </div>
        <ErrorBanner error={act.error} />
        <Button icon={KeyRound} loading={act.busy}>
          Download recovery key
        </Button>
      </form>
    </Section>
  );
}
