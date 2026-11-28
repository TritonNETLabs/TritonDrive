import { type FormEvent, useState } from "react";
import { Download, KeyRound, ShieldCheck, ShieldOff, Smartphone, Trash2 } from "lucide-react";
import { type AppPassword, api, type NewAppPassword, type SecondStepRequired, type SecondStepSetup, type User } from "../api";
import { Alert, Badge, Button, Checkbox, Confirm, CopyField, ErrorBanner, Modal, TextField, useAction, useLoad, useToast } from "../components";
import { formatAgo } from "../format";
import { download } from "./KeySlots";

// A second sign-in step (ADR-0058): a code from an authenticator app after
// the password, recovery codes for a lost phone, and app passwords for
// WebDAV and SFTP, which can't ask for a code.

/** AddToApp shows what an authenticator app adds: the QR code, or the key
 * typed in. */
export function AddToApp({ setup }: { setup: SecondStepSetup }) {
  return (
    <div className="second-setup">
      <img className="qr" src={setup.qr} alt="QR code that adds TritonDrive to your authenticator app" width={176} height={176} />
      <div className="stack grow" style={{ gap: 6, minWidth: 0 }}>
        <span className="muted small">Can't scan it? Type this key into the app instead.</span>
        <CopyField value={setup.secret} label="key" wrap />
      </div>
    </div>
  );
}

/** RecoveryCodes shows new recovery codes, once, and waits until they're
 * saved. block is for the sign-in page: its button full width, and no
 * note, which the page's own title and text say. */
export function RecoveryCodes({ codes, name, onDone, block }: { codes: string[]; name: string; onDone: () => void; block?: boolean }) {
  const [saved, setSaved] = useState(false);
  const text = `TritonDrive recovery codes for ${name}\nEach one signs you in once, instead of a code from your app.\n\n${codes.join("\n")}`;
  return (
    <div className="stack" style={{ gap: 12 }}>
      {!block && (
        <Alert tone="ok" title="Save your recovery codes">
          If you lose your phone, each code signs you in once instead of a code from the app. They won't be shown again.
        </Alert>
      )}
      <ul className="recovery-codes" aria-label="Recovery codes">
        {codes.map((c) => (
          <li key={c}>{c}</li>
        ))}
      </ul>
      <div>
        <Button type="button" size="sm" icon={Download} onClick={() => download(text, `tritondrive-recovery-codes-${name}.txt`)}>
          Download
        </Button>
      </div>
      <Checkbox label="I've saved them somewhere safe, away from my phone." checked={saved} onChange={setSaved} />
      <div>
        <Button type="button" variant="primary" className={block ? "block" : undefined} disabled={!saved} onClick={onDone}>
          {block ? "Continue" : "Done"}
        </Button>
      </div>
    </div>
  );
}

/** PasswordPrompt asks for the signed-in person's password before a
 * change. */
export function PasswordPrompt({
  title,
  description,
  label,
  danger,
  onSubmit,
  onClose,
}: {
  title: string;
  description: string;
  label: string;
  danger?: boolean;
  onSubmit: (password: string) => Promise<unknown>;
  onClose: () => void;
}) {
  const [password, setPassword] = useState("");
  const act = useAction();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (await act.run(() => onSubmit(password))) onClose();
  };
  return (
    <Modal title={title} description={description} icon={KeyRound} tone={danger ? "bad" : undefined} onClose={onClose}>
      <form onSubmit={submit}>
        <div className="modal-body stack" style={{ gap: 12 }}>
          <TextField label="Your password" type="password" value={password} onChange={setPassword} required autoFocus autoComplete="current-password" />
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          <Button variant={danger ? "danger" : "primary"} loading={act.busy}>
            {label}
          </Button>
        </div>
      </form>
    </Modal>
  );
}

/** SecondStepSettings turns the signed-in person's second step on, with a
 * code from their app, or off; and makes new recovery codes. onChange is
 * told when it turns on or off. */
export function SecondStepSettings({ user, onChange }: { user: User; onChange?: () => void }) {
  const status = useLoad(() => api.secondStep());
  const [asking, setAsking] = useState<"start" | "off" | "codes" | null>(null);
  const [setup, setSetup] = useState<SecondStepSetup | null>(null);
  const [code, setCode] = useState("");
  const [codes, setCodes] = useState<string[] | null>(null);
  const act = useAction();
  const toast = useToast();
  const confirm = async (e: FormEvent) => {
    e.preventDefault();
    await act.run(async () => {
      const r = await api.confirmSecondStep(code.trim());
      setSetup(null);
      setCode("");
      setCodes(r.recovery_codes);
      toast("ok", "Second step is on. Your other browsers are signed out.");
      status.reload();
      onChange?.();
    });
  };
  if (codes) {
    return <RecoveryCodes codes={codes} name={user.name} onDone={() => setCodes(null)} />;
  }
  if (setup) {
    return (
      <form onSubmit={confirm} className="stack" style={{ gap: 12 }}>
        <p style={{ margin: 0 }}>
          Scan this with an authenticator app on your phone, such as Google Authenticator, Microsoft Authenticator or 1Password. Then type the 6-digit code
          it shows.
        </p>
        <AddToApp setup={setup} />
        <div style={{ maxWidth: 240 }}>
          <TextField label="Code from the app" value={code} onChange={setCode} required autoFocus autoComplete="one-time-code" mono />
        </div>
        <ErrorBanner error={act.error} />
        <div className="row" style={{ gap: 8 }}>
          <Button variant="primary" icon={ShieldCheck} loading={act.busy}>
            Turn on
          </Button>
          <Button
            type="button"
            variant="ghost"
            onClick={() => {
              setSetup(null);
              setCode("");
              act.setError(null);
            }}
          >
            Cancel
          </Button>
        </div>
      </form>
    );
  }
  const s = status.data;
  return (
    <div className="stack" style={{ gap: 12 }}>
      <ErrorBanner error={status.error} />
      {s?.on && (
        <>
          <div className="row" style={{ gap: 8 }}>
            <Badge tone="ok" dot>
              On
            </Badge>
            <span className="muted small">{s.recovery_left === 1 ? "1 recovery code left." : `${s.recovery_left} recovery codes left.`}</span>
          </div>
          {s.recovery_left <= 3 && (
            <Alert tone="warn">
              {s.recovery_left === 0 ? "You have no recovery codes left." : "You're running out of recovery codes."} Make new ones, so you can still sign in if you
              lose your phone.
            </Alert>
          )}
          {s.required && (
            <p className="muted small" style={{ margin: 0 }}>
              Your administrator requires it, so it stays on.
            </p>
          )}
          <div className="row" style={{ gap: 8 }}>
            <Button icon={KeyRound} onClick={() => setAsking("codes")}>
              New recovery codes
            </Button>
            {!s.required && (
              <Button icon={ShieldOff} onClick={() => setAsking("off")}>
                Turn off
              </Button>
            )}
          </div>
        </>
      )}
      {s && !s.on && (
        <>
          {s.required && <Alert tone="warn">Your administrator requires a second step. Turn it on now, or you'll be asked to the next time you sign in.</Alert>}
          <p className="muted small" style={{ margin: 0 }}>
            Off. Signing in asks only for your password.
          </p>
          <div>
            <Button variant="primary" icon={Smartphone} onClick={() => setAsking("start")}>
              Turn on
            </Button>
          </div>
        </>
      )}
      {asking === "start" && (
        <PasswordPrompt
          title="Turn on a second step"
          description="Type your password to start."
          label="Continue"
          onClose={() => setAsking(null)}
          onSubmit={async (pw) => setSetup(await api.startSecondStep(pw))}
        />
      )}
      {asking === "off" && (
        <PasswordPrompt
          title="Turn off the second step?"
          description="Signing in will ask only for your password, and WebDAV and SFTP will take it again. Your recovery codes stop working."
          label="Turn off"
          danger
          onClose={() => setAsking(null)}
          onSubmit={async (pw) => {
            await api.turnOffSecondStep(pw);
            toast("ok", "Second step turned off");
            status.reload();
            onChange?.();
          }}
        />
      )}
      {asking === "codes" && (
        <PasswordPrompt
          title="Make new recovery codes?"
          description="Your old recovery codes stop working."
          label="Make new codes"
          onClose={() => setAsking(null)}
          onSubmit={async (pw) => setCodes((await api.newRecoveryCodes(pw)).recovery_codes)}
        />
      )}
    </div>
  );
}

const whoLabel: Record<SecondStepRequired, string> = { off: "Nobody", admins: "Administrators", everyone: "Everyone" };

/** RequireSecondStep lets an administrator require a second step of
 * administrators or of everyone, with their password. onChange is told
 * after a change: whether it is required of them changes too. */
export function RequireSecondStep({ onChange }: { onChange?: () => void }) {
  const setting = useLoad(() => api.secondStepSetting());
  const [want, setWant] = useState<SecondStepRequired | null>(null);
  const toast = useToast();
  const now = setting.data?.required;
  return (
    <div className="stack" style={{ gap: 8, marginTop: 20, paddingTop: 16, borderTop: "1px solid var(--border)" }}>
      <div className="copy-label">Who must use a second step</div>
      <div>
        <div className="segmented" role="group" aria-label="Who must use a second step">
          {(["off", "admins", "everyone"] as const).map((v) => (
            <button key={v} type="button" aria-pressed={now === v} disabled={!now} onClick={() => v !== now && setWant(v)}>
              {whoLabel[v]}
            </button>
          ))}
        </div>
      </div>
      <span className="muted small">People who must, and don't have one yet, add it the next time they sign in. Browsers signed in now stay signed in.</span>
      <ErrorBanner error={setting.error} />
      {want && (
        <PasswordPrompt
          title={want === "off" ? "Stop requiring a second step?" : `Require a second step of ${want === "admins" ? "administrators" : "everyone"}?`}
          description={
            want === "off"
              ? "People who have one keep it. Others sign in with only their password."
              : "Those who don't have one yet add it the next time they sign in."
          }
          label={want === "off" ? "Stop requiring it" : "Require it"}
          onClose={() => setWant(null)}
          onSubmit={async (pw) => {
            await api.setSecondStepSetting(want, pw);
            toast("ok", want === "off" ? "A second step is no longer required" : `A second step is now required of ${whoLabel[want].toLowerCase()}`);
            setting.reload();
            onChange?.();
          }}
        />
      )}
    </div>
  );
}

/** AppPasswords lists the signed-in person's app passwords and makes new
 * ones: for files apps and network drives over WebDAV and SFTP, which can't
 * ask for a code. Each is shown once. */
export function AppPasswords({ user }: { user: User }) {
  const list = useLoad(() => api.appPasswords());
  const [name, setName] = useState("");
  const [made, setMade] = useState<NewAppPassword | null>(null);
  const [deleting, setDeleting] = useState<AppPassword | null>(null);
  const act = useAction();
  const make = (e: FormEvent) => {
    e.preventDefault();
    if (!name.trim()) return;
    act.run(async () => {
      setMade(await api.createAppPassword(name.trim()));
      setName("");
      list.reload();
    });
  };
  return (
    <div className="stack" style={{ gap: 12 }}>
      <p className="muted small" style={{ margin: 0 }}>
        {user.second_step
          ? "With your second step on, WebDAV and SFTP take only app passwords, not your own password."
          : "Your own password works too. Once you turn on a second step, only app passwords do."}{" "}
        They don't sign you in here, and they don't open private volumes.
      </p>
      {made && (
        <div className="stack" style={{ gap: 8 }}>
          <Alert tone="ok" title={`New app password: ${made.name}`}>
            Copy it now: it won't be shown again. Use it with the user name {user.name}.
          </Alert>
          <CopyField value={made.password} label="app password" />
        </div>
      )}
      <ErrorBanner error={act.error ?? list.error} />
      {list.data?.length === 0 && !made && (
        <p className="muted small" style={{ margin: 0 }}>
          No app passwords yet.
        </p>
      )}
      {!!list.data?.length && (
        <table aria-label="App passwords">
          <tbody>
            {list.data.map((p) => (
              <tr key={p.id}>
                <td>
                  <div style={{ fontWeight: 600 }}>{p.name}</div>
                  <div className="faint small">Made {formatAgo(p.created)}</div>
                </td>
                <td className="muted small">{p.used ? `Used ${formatAgo(p.used)}${p.address ? ` from ${p.address}` : ""}` : "Never used"}</td>
                <td className="actions-cell">
                  <Button size="sm" variant="ghost" icon={Trash2} aria-label={`Delete app password ${p.name}`} onClick={() => setDeleting(p)} />
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      <form className="row" style={{ alignItems: "flex-end", gap: 8 }} onSubmit={make}>
        <div className="grow">
          <TextField label="App or device" value={name} onChange={setName} placeholder="phone, laptop drive…" />
        </div>
        <Button type="submit" variant="primary" icon={KeyRound} loading={act.busy} disabled={!name.trim()}>
          Make an app password
        </Button>
      </form>
      {deleting && (
        <Confirm
          title={`Delete the app password ${deleting.name}?`}
          confirmLabel="Delete app password"
          onClose={() => setDeleting(null)}
          onConfirm={async () => {
            await api.deleteAppPassword(deleting.id);
            if (made?.id === deleting.id) setMade(null);
            list.reload();
          }}
        >
          Apps signing in with it stop working at once.
        </Confirm>
      )}
    </div>
  );
}
