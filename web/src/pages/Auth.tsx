import { type FormEvent, type ReactNode, useState } from "react";
import { Layers, Lock, LogIn, Share2 } from "lucide-react";
import { api, type SignIn, ssoURL } from "../api";
import { Alert, Button, ErrorBanner, LinkButton, Logo, TextField, useAction } from "../components";

/** AuthLayout is the split screen used for setup and sign-in. */
function AuthLayout({ title, intro, children }: { title: string; intro: string; children: ReactNode }) {
  return (
    <div className="auth">
      <aside className="auth-side">
        <div className="brand" style={{ padding: 0 }}>
          <Logo />
          <span className="brand-name" style={{ color: "#fff" }}>
            TritonDrive
          </span>
        </div>
        <div>
          <h2>Your cloud accounts, as one private NAS.</h2>
          <ul>
            <li>
              <Lock size={18} aria-hidden />
              <span>Everything is encrypted before it leaves this machine. Providers only ever see noise.</span>
            </li>
            <li>
              <Layers size={18} aria-hidden />
              <span>Data is spread across accounts with mirroring or parity, so losing one loses nothing.</span>
            </li>
            <li>
              <Share2 size={18} aria-hidden />
              <span>Share folders over WebDAV and SFTP, and map them as network drives.</span>
            </li>
          </ul>
        </div>
        <small style={{ color: "#8b97ad" }}>Open source · runs on your own hardware</small>
      </aside>
      <main className="auth-main">
        <div className="auth-card">
          <h1>{title}</h1>
          <p>{intro}</p>
          {children}
        </div>
      </main>
    </div>
  );
}

export function Setup({ onDone }: { onDone: () => void }) {
  const [name, setName] = useState("admin");
  const [password, setPassword] = useState("");
  const [again, setAgain] = useState("");
  const act = useAction();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (password !== again) {
      act.setError("The passwords don't match.");
      return;
    }
    if (await act.run(() => api.setup(name.trim().toLowerCase(), password))) onDone();
  };
  return (
    <AuthLayout title="Welcome" intro="Create the administrator account. You'll use it to manage cloud accounts, the storage pool, volumes, and shares.">
      <form onSubmit={submit}>
        <TextField label="User name" value={name} onChange={setName} required autoComplete="username" />
        <TextField label="Password" type="password" value={password} onChange={setPassword} required autoComplete="new-password" help="At least 8 characters." />
        <TextField label="Password again" type="password" value={again} onChange={setAgain} required autoComplete="new-password" />
        <ErrorBanner error={act.error} />
        <Button variant="primary" className="block" loading={act.busy}>
          Create administrator
        </Button>
      </form>
    </AuthLayout>
  );
}

/** Login signs in: through the identity provider when there is one, else
 * with an administrator's password. error is a failed sign-in the server
 * sent the browser back with. */
export function Login({ onDone, signIn, error }: { onDone: () => void; signIn: SignIn; error?: string | null }) {
  const [name, setName] = useState("");
  const [password, setPassword] = useState("");
  const act = useAction();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (await act.run(() => api.login(name.trim(), password))) onDone();
  };
  if (signIn.sso) {
    return (
      <AuthLayout title="Sign in" intro={`Sign in with your ${signIn.sso} account to manage the NAS or see the shares you can use.`}>
        {error && (
          <Alert tone="bad" title="Sign-in didn't work.">
            {error}
          </Alert>
        )}
        <LinkButton href={ssoURL()} variant="primary" className="block" icon={LogIn}>
          Sign in with {signIn.sso}
        </LinkButton>
        {signIn.admin_group && (
          <p className="faint small" style={{ marginTop: 16, marginBottom: 0 }}>
            Members of the <strong>{signIn.admin_group}</strong> group are administrators.
          </p>
        )}
      </AuthLayout>
    );
  }
  return (
    <AuthLayout title="Sign in" intro="Sign in with an administrator account.">
      <form onSubmit={submit}>
        <TextField label="User name" value={name} onChange={setName} required autoFocus autoComplete="username" />
        <TextField label="Password" type="password" value={password} onChange={setPassword} required autoComplete="current-password" />
        <ErrorBanner error={act.error ?? error} />
        <Button variant="primary" className="block" loading={act.busy}>
          Sign in
        </Button>
      </form>
    </AuthLayout>
  );
}
