import { type FormEvent, type ReactNode, useEffect, useState } from "react";
import { AppWindow, Bell, Cloud, Cloudy, History, KeyRound, Link2, LockKeyhole, LogOut, Monitor, Moon, Network, Package, Palette, ShieldCheck, Smartphone, Sun } from "lucide-react";
import { api, type SignIn, type User } from "../api";
import { Alert, Button, Card, CopyField, ErrorBanner, PageHeader, TextField, useAction, useLoad, useToast } from "../components";
import type { Theme } from "../theme";
import { MyActivity } from "./Activity";
import { AlertSettings } from "./Alerts";
import { SMBPassword, SharePassword } from "./MyShares";
import { KeySlots } from "./KeySlots";
import { LinksSetting } from "./Links";
import { AppPasswords, RequireSecondStep, SecondStepSettings } from "./SecondStep";
import { SecurityLevel } from "./Security";
import { Sessions, SignInProtection } from "./SignIns";
import { TangServers } from "./Tang";
import { BucketsSetting, PublicBucketsSetting, S3Keys } from "./S3Keys";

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

/** ChangePassword changes the signed-in user's own password (ADR-0051),
 * with their current one. Other browsers signed in with the old one are
 * signed out; this one stays. */
function ChangePassword() {
  const [current, setCurrent] = useState("");
  const [password, setPassword] = useState("");
  const [again, setAgain] = useState("");
  const act = useAction();
  const toast = useToast();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (password.length < 8) {
      act.setError("Use at least 8 characters.");
      return;
    }
    if (password !== again) {
      act.setError("The new passwords don't match.");
      return;
    }
    if (await act.run(() => api.changePassword(current, password))) {
      setCurrent("");
      setPassword("");
      setAgain("");
      toast("ok", "Password changed. Other browsers are signed out.");
    }
  };
  return (
    <form onSubmit={submit} className="stack" style={{ gap: 12, maxWidth: 420 }}>
      <TextField label="Current password" type="password" value={current} onChange={setCurrent} required autoComplete="current-password" />
      <TextField label="New password" type="password" value={password} onChange={setPassword} required autoComplete="new-password" help="At least 8 characters." />
      <TextField label="New password again" type="password" value={again} onChange={setAgain} required autoComplete="new-password" />
      <ErrorBanner error={act.error} />
      <div>
        <Button variant="primary" icon={KeyRound} loading={act.busy}>
          Change password
        </Button>
      </div>
    </form>
  );
}

/** Settings: appearance, the password (with password sign-in), the share
 * password (for people signed in through the identity provider), the
 * Google OAuth client, sign-in protection and the encryption keys
 * (administrators), and where you're signed in. query carries the outcome
 * of a confirming sign-in at the identity provider. */
export function Settings({
  user,
  signIn = { password: true },
  smb = false,
  s3,
  query,
  onSignOut,
  onSecurity,
  theme,
  setTheme,
}: {
  user: User;
  signIn?: SignIn;
  smb?: boolean;
  s3?: string;
  query?: URLSearchParams;
  onSignOut: () => void;
  /** onSecurity is told after a change of the security level. */
  onSecurity?: () => void;
  theme?: Theme;
  setTheme?: (t: Theme) => void;
}) {
  // A new security level changes the key slots: shown again after it.
  const [slotsShown, setSlotsShown] = useState(0);
  // Requiring a second step changes whether yours can be turned off.
  const [stepShown, setStepShown] = useState(0);
  return (
    <>
      <PageHeader
        title="Settings"
        subtitle={
          user.admin
            ? "Appearance, Google and Microsoft sign-in, alerts, sign-in protection, the encryption keys, and where you're signed in."
            : signIn.password
              ? "Appearance, your password and second step, app passwords, and where you're signed in."
              : "Appearance, your share password, and where you're signed in."
        }
      />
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
        {signIn.password && (
          <Section
            icon={KeyRound}
            title="Password"
            subtitle={
              user.second_step
                ? "It signs you in here, with a code from your app. WebDAV and SFTP take app passwords instead. A new one signs you out everywhere else."
                : "It signs you in here, and to your shares over WebDAV and SFTP. A new one signs you out everywhere else."
            }
          >
            <ChangePassword />
          </Section>
        )}
        {signIn.password && (
          <Section icon={Smartphone} title="Second sign-in step" subtitle="After your password, signing in asks for a code from an authenticator app on your phone.">
            <SecondStepSettings key={stepShown} user={user} onChange={onSignOut} />
            {user.admin && <RequireSecondStep onChange={() => setStepShown((n) => n + 1)} />}
          </Section>
        )}
        {signIn.password && (
          <Section
            icon={AppWindow}
            title="App passwords"
            subtitle="For files apps and network drives over WebDAV and SFTP, which can't ask for a code. Make one for each app or device."
          >
            <AppPasswords user={user} />
          </Section>
        )}
        {user.sso && <SharePassword user={user} ssoName={signIn.sso} />}
        {smb && <SMBPassword user={user} />}
        {s3 && <S3Keys endpoint={s3} makesBuckets={user.admin || !!user.buckets} />}
        {user.admin && <GoogleClient />}
        {user.admin && <MicrosoftClient />}
        {user.admin && (
          <Section icon={Bell} title="Alerts" subtitle="TritonDrive tells you when something needs you: by email, on your phone with ntfy, or through a webhook.">
            <AlertSettings />
          </Section>
        )}
        {user.admin && (
          <Section icon={Link2} title="Public links" subtitle="Share a file or a folder with people who have no account: anyone with its link can see and download it.">
            <LinksSetting />
          </Section>
        )}
        {user.admin && s3 && (
          <Section icon={Package} title="S3 buckets" subtitle="S3 tools can make their own buckets. Choose where the new buckets go, and whether a bucket can be public.">
            <div className="stack" style={{ gap: 16 }}>
              <BucketsSetting />
              <PublicBucketsSetting />
            </div>
          </Section>
        )}
        {user.admin && (
          <Section icon={LockKeyhole} title="Sign-in protection" subtitle="Someone guessing passwords is refused for a while. You can lift it here.">
            <SignInProtection />
          </Section>
        )}
        {user.admin && (
          <Section icon={ShieldCheck} title="Security level" subtitle="How TritonDrive unlocks after a restart.">
            <SecurityLevel
              signIn={signIn}
              onChanged={() => {
                setSlotsShown((n) => n + 1);
                onSecurity?.();
              }}
            />
          </Section>
        )}
        {user.admin && (
          <Section
            icon={KeyRound}
            title="Encryption keys"
            subtitle="Everything in the pool is encrypted with a master key, kept here in key slots. A recovery key or passphrase opens it on a new machine if this one is lost."
          >
            <KeySlots key={slotsShown} user={user} signIn={signIn} confirmed={query?.get("confirmed") === "1"} error={query?.get("error")} />
          </Section>
        )}
        {user.admin && (
          <Section
            icon={Network}
            title="Tang servers"
            subtitle="A Tang server on your network opens the private volumes you choose when TritonDrive starts, with no one signing in. Optional: without one, a person or a service account opens them."
          >
            <TangServers user={user} signIn={signIn} />
          </Section>
        )}
        <Section icon={LogOut} title="Where you're signed in" subtitle="Browsers signed in as you. Sign out any you don't know or no longer use.">
          <Sessions user={user} signIn={signIn} onSignOut={onSignOut} />
        </Section>
        <Section icon={History} title="Recent activity on your account" subtitle="What you did in the last 30 days, and the changes an administrator made to your account.">
          <MyActivity user={user} />
        </Section>
      </div>
    </>
  );
}

/** expiryDate shows a secret's expiry as a date, as Microsoft shows it. */
function expiryDate(iso: string) {
  return new Date(iso).toLocaleDateString(undefined, { day: "numeric", month: "long", year: "numeric", timeZone: "UTC" });
}

/** MicrosoftClient is the Microsoft app OneDrive accounts sign in through (ADR-0053). */
function MicrosoftClient() {
  const m = useLoad(() => api.microsoft());
  const [id, setId] = useState("");
  const [secret, setSecret] = useState("");
  const [expires, setExpires] = useState("");
  const [saved, setSaved] = useState(false);
  const act = useAction();
  const toast = useToast();
  // A new secret is the usual change: the app's ID stays.
  const known = m.data?.client_id ?? "";
  useEffect(() => {
    if (known) setId((v) => v || known);
  }, [known]);
  const save = async (e: FormEvent) => {
    e.preventDefault();
    if (await act.run(() => api.setMicrosoft(id, secret, `${expires}T00:00:00Z`))) {
      setSaved(true);
      setSecret("");
      setExpires("");
      toast("ok", "Microsoft app saved");
      m.reload();
    }
  };
  const url = m.data?.redirect_url ?? "";
  const plainHTTP = url.startsWith("http://") && !/^http:\/\/(localhost|127\.0\.0\.1)[:/]/.test(url);
  // The server's alert warns two weeks before the secret expires; so does this.
  const left = m.data?.expires ? new Date(m.data.expires).getTime() - Date.now() : Infinity;
  const expired = left <= 0;
  const soon = !expired && left <= 14 * 24 * 60 * 60 * 1000;
  return (
    <Section
      icon={Cloudy}
      title="OneDrive sign-in"
      subtitle={
        <>
          Register an app in Microsoft Entra (App registrations → New registration). For who can use it, choose <em>Personal Microsoft accounts only</em>, and
          add this redirect URI as a <em>Web</em> platform. Then add a client secret under Certificates &amp; secrets.
        </>
      }
    >
      {url ? (
        <div style={{ marginBottom: 16 }}>
          <div className="copy-label">Redirect URI</div>
          <CopyField value={url} label="redirect URI" />
        </div>
      ) : (
        <Alert tone="warn">Set the server's public URL (TD_PUBLIC_URL) first. Microsoft needs a fixed address to return to.</Alert>
      )}
      {plainHTTP && <Alert tone="warn">Microsoft only returns to https addresses, apart from localhost. Serve TritonDrive over https to sign in to OneDrive.</Alert>}
      {m.data?.configured &&
        (expired ? (
          <Alert tone="bad">The app's secret expired on {expiryDate(m.data.expires!)}. Add a new secret in Microsoft Entra and enter it here.</Alert>
        ) : soon ? (
          <Alert tone="warn">
            The app's secret expires on {expiryDate(m.data.expires!)}. Then OneDrive accounts stop working. Add a new secret in Microsoft Entra and enter it
            here before then.
          </Alert>
        ) : (
          <Alert tone="ok">
            An app is set up ({m.data.client_id}){m.data.expires && <>. Its secret expires on {expiryDate(m.data.expires)}</>}. Enter a new secret to replace it.
          </Alert>
        ))}
      <form onSubmit={save}>
        <div className="grid-2" style={{ gap: 12 }}>
          <TextField label="Application (client) ID" value={id} onChange={setId} required />
          <TextField label="Client secret" type="password" value={secret} onChange={setSecret} required autoComplete="off" help="The secret's Value, not its ID." />
          <TextField
            label="Secret expires"
            type="date"
            value={expires}
            onChange={setExpires}
            required
            help="Microsoft shows it beside the secret. You'll get an alert two weeks before."
          />
        </div>
        {saved && <Alert tone="ok">Saved.</Alert>}
        <ErrorBanner error={act.error ?? m.error} />
        <Button variant="primary" loading={act.busy}>
          Save Microsoft app
        </Button>
      </form>
    </Section>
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
