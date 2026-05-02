import { type FormEvent, useState } from "react";
import { api } from "../api";
import { ErrorBanner, TextField, useAction } from "../components";

function Card({ title, intro, children }: { title: string; intro: string; children: React.ReactNode }) {
  return (
    <main className="center">
      <div className="card auth">
        <div className="brand big">
          <span className="logo" aria-hidden />
          <strong>TritonDrive</strong>
        </div>
        <h1>{title}</h1>
        <p className="muted">{intro}</p>
        {children}
      </div>
    </main>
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
      act.setError("The passwords do not match.");
      return;
    }
    if (await act.run(() => api.setup(name.trim().toLowerCase(), password))) onDone();
  };
  return (
    <Card title="Welcome" intro="Create the administrator account. You will use it to manage cloud accounts, the storage pool, volumes and shares.">
      <form onSubmit={submit}>
        <TextField label="User name" value={name} onChange={setName} required autoComplete="username" />
        <TextField label="Password" type="password" value={password} onChange={setPassword} required autoComplete="new-password" help="At least 8 characters." />
        <TextField label="Password again" type="password" value={again} onChange={setAgain} required autoComplete="new-password" />
        <ErrorBanner error={act.error} />
        <button className="primary wide" disabled={act.busy}>
          {act.busy ? "Creating…" : "Create administrator"}
        </button>
      </form>
    </Card>
  );
}

export function Login({ onDone }: { onDone: () => void }) {
  const [name, setName] = useState("");
  const [password, setPassword] = useState("");
  const act = useAction();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (await act.run(() => api.login(name.trim(), password))) onDone();
  };
  return (
    <Card title="Sign in" intro="Sign in with an administrator account.">
      <form onSubmit={submit}>
        <TextField label="User name" value={name} onChange={setName} required autoFocus autoComplete="username" />
        <TextField label="Password" type="password" value={password} onChange={setPassword} required autoComplete="current-password" />
        <ErrorBanner error={act.error} />
        <button className="primary wide" disabled={act.busy}>
          {act.busy ? "Signing in…" : "Sign in"}
        </button>
      </form>
    </Card>
  );
}
