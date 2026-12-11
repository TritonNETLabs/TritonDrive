import { type FormEvent, type ReactNode, useEffect, useRef, useState } from "react";
import { Download, Layers, Lock, LogIn, Share2 } from "lucide-react";
import {
  type Also,
  api,
  ApiError,
  isNextStep,
  type Level,
  type NewRecoveryKey,
  type NextStep,
  type SecondStepSetup,
  type SignIn,
  ssoURL,
  type State,
  type TangCheck,
} from "../api";
import { Alert, Button, Checkbox, CopyField, ErrorBanner, LinkButton, Logo, TextField, useAction } from "../components";
import { download } from "./KeySlots";
import { AddToApp, RecoveryCodes } from "./SecondStep";
import { LevelPicker, hasOptions } from "./Security";
import { Thumbprints } from "./Tang";

/** AuthLayout is the split screen used for setup and sign-in. */
function AuthLayout({ title, intro, wide, children }: { title: string; intro: string; wide?: boolean; children: ReactNode }) {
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
              <span>Share folders over SMB, NFS, WebDAV, SFTP and S3, and map them as network drives.</span>
            </li>
          </ul>
        </div>
        <small style={{ color: "#8b97ad" }}>Open source · runs on your own hardware</small>
      </aside>
      <main className="auth-main">
        <div className={wide ? "auth-card wide" : "auth-card"}>
          <h1>{title}</h1>
          <p>{intro}</p>
          {children}
        </div>
      </main>
    </div>
  );
}

/** Setup makes the first administrator, then asks how TritonDrive should
 * unlock after a restart (ADR-0049). Above Automatic it saves a recovery
 * key first, two at Recovery key only, and at Your network it adds the
 * Tang server. The password just chosen proves it's them at each step. */
export function Setup({ onDone }: { onDone: () => void }) {
  const [step, setStep] = useState<"admin" | "level" | "keys" | "tang">("admin");
  const [name, setName] = useState("admin");
  const [password, setPassword] = useState("");
  const [again, setAgain] = useState("");
  const [level, setLevel] = useState<Level>("admin");
  const [also, setAlso] = useState<Also[]>([]);
  const act = useAction();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (password !== again) {
      act.setError("The passwords don't match.");
      return;
    }
    if (await act.run(() => api.setup(name.trim().toLowerCase(), password))) setStep("level");
  };
  const finish = async () => {
    if (await act.run(() => api.setSecurity(level, hasOptions(level) ? also : [], password))) onDone();
  };
  if (step === "level") {
    return (
      <AuthLayout
        wide
        title="How should TritonDrive unlock after a restart?"
        intro="Everything TritonDrive stores is encrypted. After a restart it stays locked until something unlocks it. Pick what suits where this machine lives. You can change it later."
      >
        <form
          onSubmit={(e) => {
            e.preventDefault();
            if (level === "automatic") finish();
            else setStep("keys");
          }}
        >
          <LevelPicker
            level={level}
            also={also}
            onChange={(l, a) => {
              setLevel(l);
              setAlso(a);
            }}
          />
          <ErrorBanner error={act.error} />
          <Button variant="primary" className="block" loading={act.busy}>
            Continue
          </Button>
        </form>
      </AuthLayout>
    );
  }
  if (step === "keys") {
    return (
      <SaveRecoveryKeys
        count={level === "recovery" ? 2 : 1}
        password={password}
        busy={act.busy}
        error={act.error}
        onSaved={() => (level === "network" ? setStep("tang") : finish())}
      />
    );
  }
  if (step === "tang") {
    return <AddTangStep password={password} busy={act.busy} error={act.error} onAdded={finish} />;
  }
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
 * with a password -- an administrator's, or another user's, who sees their
 * shares (ADR-0051) -- then a second step's code, for those who have one
 * (ADR-0058). error is a failed sign-in the server sent the browser back
 * with. */
export function Login({ onDone, signIn, error }: { onDone: () => void; signIn: SignIn; error?: string | null }) {
  const [name, setName] = useState("");
  const [password, setPassword] = useState("");
  const [step, setStep] = useState<NextStep | null>(null);
  const [ended, setEnded] = useState<string | null>(null);
  const act = useAction();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setEnded(null);
    await act.run(async () => {
      const r = await api.login(name.trim(), password);
      if (isNextStep(r)) setStep(r);
      else onDone();
    });
  };
  if (step) {
    return (
      <CodeStep
        step={step}
        name={name.trim().toLowerCase()}
        onDone={onDone}
        onStartAgain={(why) => {
          setStep(null);
          setPassword("");
          setEnded(why);
        }}
      />
    );
  }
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
    <AuthLayout title="Sign in" intro="Sign in with your TritonDrive user name and password.">
      <form onSubmit={submit}>
        <TextField label="User name" value={name} onChange={setName} required autoFocus autoComplete="username" />
        <TextField label="Password" type="password" value={password} onChange={setPassword} required autoComplete="current-password" />
        <ErrorBanner error={act.error ?? ended ?? error} />
        <Button variant="primary" className="block" loading={act.busy}>
          Sign in
        </Button>
      </form>
    </AuthLayout>
  );
}

/** orAgain runs fn; when the sign-in it finishes has ended -- too many wrong
 * codes, or too long -- it tells again, which asks for the password again. */
function orAgain(fn: () => Promise<void>, again: { current: (why: string) => void }) {
  return async () => {
    try {
      await fn();
    } catch (err) {
      if (err instanceof ApiError && err.code === "start_again") {
        again.current(err.message);
        return;
      }
      throw err;
    }
  };
}

/** CodeStep asks for the second step's code once the password was right
 * (ADR-0058): from the authenticator app, or a recovery code. With
 * "setup", an administrator requires a step the person hasn't added: it
 * shows the QR code first, and the recovery codes after. onStartAgain is
 * told when the password is asked again: why, or "" for Back. */
function CodeStep({ step, name, onDone, onStartAgain }: { step: NextStep; name: string; onDone: () => void; onStartAgain: (why: string) => void }) {
  const [code, setCode] = useState("");
  const [setup, setSetup] = useState<SecondStepSetup | null>(null);
  const [codes, setCodes] = useState<string[] | null>(null);
  const act = useAction();
  const { run } = act;
  const started = useRef(false);
  const again = useRef(onStartAgain);
  useEffect(() => {
    again.current = onStartAgain;
  }, [onStartAgain]);
  const pending = step.pending;
  const adding = step.next === "setup";
  useEffect(() => {
    if (!adding || started.current) return;
    started.current = true;
    run(orAgain(async () => setSetup(await api.loginSetup(pending)), again));
  }, [run, adding, pending]);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    await run(
      orAgain(async () => {
        const r = await api.loginCode(pending, code.trim());
        if (r.recovery_codes?.length) setCodes(r.recovery_codes);
        else onDone();
      }, again),
    );
  };
  if (codes) {
    return (
      <AuthLayout
        title="Save your recovery codes"
        intro="Your second step is on. If you lose your phone, each code signs you in once instead of a code from the app. They won't be shown again."
      >
        <RecoveryCodes codes={codes} name={name} onDone={onDone} block />
      </AuthLayout>
    );
  }
  const back = (
    <Button type="button" variant="ghost" className="block" style={{ marginTop: 8 }} onClick={() => onStartAgain("")}>
      Back
    </Button>
  );
  if (adding) {
    return (
      <AuthLayout
        wide
        title="Add a second sign-in step"
        intro="Your administrator asks for a code from an authenticator app when you sign in. Scan this with the app on your phone, such as Google Authenticator, Microsoft Authenticator or 1Password. Then type the code it shows."
      >
        <form onSubmit={submit}>
          {setup && <AddToApp setup={setup} />}
          <TextField label="Code from the app" value={code} onChange={setCode} required autoFocus autoComplete="one-time-code" mono />
          <ErrorBanner error={act.error} />
          <Button variant="primary" className="block" loading={act.busy} disabled={!setup}>
            Continue
          </Button>
        </form>
        {back}
      </AuthLayout>
    );
  }
  return (
    <AuthLayout title="Enter your code" intro="Open your authenticator app and type the 6-digit code for TritonDrive. Lost your phone? Type one of your recovery codes.">
      <form onSubmit={submit}>
        <TextField label="Code" value={code} onChange={setCode} required autoFocus autoComplete="one-time-code" mono />
        <ErrorBanner error={act.error} />
        <Button variant="primary" className="block" loading={act.busy}>
          Sign in
        </Button>
      </form>
      {back}
    </AuthLayout>
  );
}

/** SaveRecoveryKeys makes the recovery keys setup asks for, and waits until
 * they're saved. */
function SaveRecoveryKeys({
  count,
  password,
  busy,
  error,
  onSaved,
}: {
  count: number;
  password: string;
  busy: boolean;
  error: string | null;
  onSaved: () => void;
}) {
  const [made, setMade] = useState<NewRecoveryKey[]>([]);
  const [saved, setSaved] = useState(false);
  const act = useAction();
  const { run } = act;
  const started = useRef(false);
  useEffect(() => {
    if (started.current) return;
    started.current = true;
    run(async () => {
      const out: NewRecoveryKey[] = [];
      for (let i = 0; i < count; i++) {
        out.push(await api.addRecoveryKey(count > 1 ? (i === 0 ? "First key" : "Second key") : "", password));
        setMade([...out]);
      }
    });
  }, [run, count, password]);
  const two = count > 1;
  return (
    <AuthLayout
      title={two ? "Save two recovery keys" : "Save your recovery key"}
      intro={
        two
          ? "If nothing else can unlock TritonDrive, these keys can. Keep them in different places. Without them, your files are gone for good."
          : "If nothing else can unlock TritonDrive, this key can. Without it, your files are gone for good."
      }
    >
      <form
        onSubmit={(e) => {
          e.preventDefault();
          onSaved();
        }}
      >
        <div className="stack" style={{ gap: 14, marginBottom: 14 }}>
          {made.map((k, i) => (
            <div key={k.slot.id} className="stack" style={{ gap: 6 }}>
              {two && <strong>{k.slot.label}</strong>}
              <CopyField value={k.key} label="recovery key" wrap />
              <div>
                <Button type="button" size="sm" icon={Download} onClick={() => download(k.key, two ? `tritondrive-recovery-key-${i + 1}.txt` : undefined)}>
                  Download
                </Button>
              </div>
            </div>
          ))}
        </div>
        <Checkbox
          label={two ? "I've saved both, in different places, away from this machine." : "I've saved it somewhere safe, away from this machine."}
          checked={saved}
          onChange={setSaved}
        />
        <ErrorBanner error={act.error ?? error} />
        <Button variant="primary" className="block" disabled={!saved || made.length < count} loading={busy || act.busy}>
          Continue
        </Button>
      </form>
    </AuthLayout>
  );
}

/** AddTangStep adds the Tang server Your network unlocks with, once the
 * administrator has checked its signing key. */
function AddTangStep({ password, busy, error, onAdded }: { password: string; busy: boolean; error: string | null; onAdded: () => void }) {
  const [url, setURL] = useState("");
  const [check, setCheck] = useState<TangCheck | null>(null);
  const act = useAction();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (!check) {
      await act.run(async () => setCheck(await api.checkTang(url.trim())));
      return;
    }
    if (await act.run(() => api.addTang(check.url, check.thumbprints[0], password))) onAdded();
  };
  return (
    <AuthLayout title="Add your Tang server" intro="TritonDrive unlocks by itself while it can reach this server.">
      <form onSubmit={submit}>
        <TextField
          label="Address"
          value={url}
          onChange={(v) => {
            setURL(v);
            setCheck(null);
          }}
          required
          autoFocus
          placeholder="http://tang.example.lan"
          help="Add :port if it isn't 80."
        />
        {check && <Thumbprints check={check} />}
        <ErrorBanner error={act.error ?? error} />
        <Button variant="primary" className="block" loading={busy || act.busy}>
          {check ? "It matches: add it" : "Check"}
        </Button>
      </form>
    </AuthLayout>
  );
}

/** What the locked page says, by level. */
const lockedText: Record<Level, string> = {
  automatic: "It can't find its key file. Enter a recovery key or passphrase to unlock it.",
  network: "It can't reach your Tang server. An administrator can sign in to unlock it.",
  admin: "It restarted. An administrator needs to sign in to unlock it.",
  recovery: "Enter a recovery key or passphrase to unlock it.",
};

/** Locked is shown while TritonDrive waits to be unlocked after a restart
 * (ADR-0049). A sign-in unlocks it where the level allows; a recovery key
 * or passphrase always does. It looks again every few seconds, since a Tang
 * server may unlock it meanwhile. A password unlocks it; with a second
 * step, the code signs the person in after (ADR-0058). */
export function Locked({ state, onDone }: { state: State; onDone: () => void }) {
  const level = state.level ?? "admin";
  const signIn = level === "network" || level === "admin";
  const [useKey, setUseKey] = useState(!signIn);
  const [name, setName] = useState("");
  const [password, setPassword] = useState("");
  const [secret, setSecret] = useState("");
  const [still, setStill] = useState<string | null>(null);
  const [step, setStep] = useState<NextStep | null>(null);
  const act = useAction();
  useEffect(() => {
    // Not while the code is asked: the node is unlocked, and looking again
    // would leave for the sign-in page.
    if (step) return;
    const t = window.setInterval(onDone, 5000);
    return () => window.clearInterval(t);
  }, [onDone, step]);
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    setStill(null);
    await act.run(async () => {
      const r = await api.unlock(useKey ? { secret: secret.trim() } : { username: name.trim(), password });
      if (r.locked) setStill(r.error ? `Unlocked, but the storage pool didn't open yet: ${r.error}` : "Still locked.");
      else if (r.next && r.pending) setStep({ next: r.next, pending: r.pending });
      else onDone();
    });
  };
  if (step) {
    return <CodeStep step={step} name={name.trim().toLowerCase()} onDone={onDone} onStartAgain={onDone} />;
  }
  return (
    <AuthLayout title="TritonDrive is locked" intro={useKey && signIn ? lockedText.recovery : lockedText[level]}>
      {state.unlock_error && (
        <Alert tone="warn" title="Unlocked, but the storage pool didn't open yet.">
          {state.unlock_error} TritonDrive tries again every few seconds.
        </Alert>
      )}
      <form onSubmit={submit}>
        {useKey ? (
          <TextField label="Recovery key or passphrase" type="password" value={secret} onChange={setSecret} required autoFocus autoComplete="off" />
        ) : (
          <>
            <TextField label="User name" value={name} onChange={setName} required autoFocus autoComplete="username" />
            <TextField label="Password" type="password" value={password} onChange={setPassword} required autoComplete="current-password" />
          </>
        )}
        <ErrorBanner error={act.error ?? still} />
        <Button variant="primary" className="block" icon={Lock} loading={act.busy}>
          Unlock
        </Button>
      </form>
      {signIn && (
        <Button type="button" variant="ghost" className="block" style={{ marginTop: 8 }} onClick={() => setUseKey(!useKey)}>
          {useKey ? "Sign in instead" : "Use a recovery key instead"}
        </Button>
      )}
    </AuthLayout>
  );
}
