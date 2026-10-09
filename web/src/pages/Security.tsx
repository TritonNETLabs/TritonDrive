import { type FormEvent, useState } from "react";
import { ShieldCheck } from "lucide-react";
import { api, type Also, type Level, type Security, type SignIn } from "../api";
import { Alert, Button, Checkbox, ErrorBanner, Modal, useAction, useLoad } from "../components";
import { ProofField, withReauth } from "./Tang";

/** The four security levels (ADR-0049), in the web app's words. */
export const levels: { id: Level; name: string; step: number; says: string; goodFor: string; after: string }[] = [
  {
    id: "automatic",
    name: "Automatic",
    step: 1,
    says: "Unlocks by itself. Anyone who takes this machine can read your files.",
    goodFor: "A machine in a locked room, or with its disks already encrypted.",
    after: "After this, TritonDrive unlocks by itself. Anyone who takes this machine can read your files.",
  },
  {
    id: "network",
    name: "Your network",
    step: 2,
    says: "Unlocks by itself while it can reach your Tang server. Taken away, it stays locked.",
    goodFor: "Restarts with nobody around. Needs a Tang server.",
    after: "After this, TritonDrive unlocks by itself while it can reach your Tang server. If it can't, an administrator signs in to unlock it.",
  },
  {
    id: "admin",
    name: "Administrator",
    step: 3,
    says: "Waits for an administrator to sign in. Taken away, it stays locked.",
    goodFor: "Most setups.",
    after: "After this, an administrator signs in to unlock TritonDrive after a restart.",
  },
  {
    id: "recovery",
    name: "Recovery key only",
    step: 4,
    says: "Waits for a recovery key or passphrase. Taken away, it stays locked, even if someone knows a password.",
    goodFor: "Shared or exposed machines.",
    after: "After this, only a recovery key or passphrase unlocks TritonDrive after a restart.",
  },
];

export const levelOf = (id: Level | undefined) => levels.find((l) => l.id === id) ?? levels[0];

/** hasOptions says whether service accounts and users may unlock it too at
 * a level. */
export const hasOptions = (id: Level) => id === "network" || id === "admin";

const options: { id: Also; label: string; help: string; on: string; off: string }[] = [
  {
    id: "services",
    label: "Service accounts can unlock it.",
    help: "Apps like Kubernetes can unlock it after a restart. Anyone with a service account's token and a copy of the disk could read everything.",
    on: "Service accounts can unlock it too.",
    off: "Service accounts can't unlock it any more.",
  },
  {
    id: "users",
    label: "Any user can unlock it.",
    help: "Not only administrators. Anyone with a user's password and a copy of the disk could read everything.",
    on: "Any user can unlock it too.",
    off: "Only administrators can unlock it, not every user.",
  },
];

const rotates = "TritonDrive will replace its master key, so the old ways in stop working. It takes a few seconds.";

/** LevelMeter shows a level's security as four steps. */
export function LevelMeter({ level }: { level: Level }) {
  const step = levelOf(level).step;
  return (
    <span className="level-meter" role="img" aria-label={`Security ${step} of 4`} title={`Security ${step} of 4`}>
      {[1, 2, 3, 4].map((i) => (
        <span key={i} className={i <= step ? "on" : undefined} />
      ))}
    </span>
  );
}

/** LevelPicker chooses a level and, at Your network and Administrator, who
 * else may unlock TritonDrive. */
export function LevelPicker({ level, also, onChange }: { level: Level; also: Also[]; onChange: (level: Level, also: Also[]) => void }) {
  return (
    <>
      <fieldset>
        <legend className="sr-only">Security level</legend>
        <div className="choices">
          {levels.map((l) => (
            <label key={l.id} className={`choice${level === l.id ? " selected" : ""}`}>
              <input type="radio" name="level" value={l.id} checked={level === l.id} onChange={() => onChange(l.id, also)} />
              <span style={{ flex: 1, minWidth: 0 }}>
                <span className="spread" style={{ gap: 8 }}>
                  <span className="choice-title">
                    {l.name}
                    {l.id === "admin" && <span className="faint small"> (recommended)</span>}
                  </span>
                  <LevelMeter level={l.id} />
                </span>
                <small>{l.says}</small>
                <small>Good for: {l.goodFor}</small>
              </span>
            </label>
          ))}
        </div>
      </fieldset>
      {hasOptions(level) &&
        options.map((o) => (
          <Checkbox
            key={o.id}
            label={o.label}
            help={o.help}
            checked={also.includes(o.id)}
            onChange={(on) => onChange(level, on ? ([...also, o.id].sort() as Also[]) : also.filter((a) => a !== o.id))}
          />
        ))}
    </>
  );
}

/** SecurityLevel is Settings' card: the level in force, what waits, and a
 * way to change it -- unless the Docker settings choose it. onChanged is
 * told after a change. */
export function SecurityLevel({ signIn, onChanged }: { signIn: SignIn; onChanged?: () => void }) {
  const sec = useLoad(() => api.security());
  const [changing, setChanging] = useState(false);
  const s = sec.data;
  if (!s) return <ErrorBanner error={sec.error} />;
  const l = levelOf(s.level);
  return (
    <div className="stack" style={{ gap: 10 }}>
      <div className="row" style={{ gap: 10, flexWrap: "wrap" }}>
        <strong>{l.name}</strong>
        <LevelMeter level={s.level} />
        <span className="faint small">{l.step} of 4</span>
      </div>
      <p className="muted" style={{ margin: 0 }}>
        {l.says}
        {hasOptions(s.level) && options.filter((o) => s.also.includes(o.id)).map((o) => " " + o.on)}
      </p>
      {s.wanted && (
        <Alert tone="warn" title={`Waiting to switch to ${levelOf(s.wanted.level).name}`}>
          {s.pending ? s.pending.charAt(0).toUpperCase() + s.pending.slice(1) + "." : "It switches as soon as it can."}
        </Alert>
      )}
      {s.env ? (
        <p className="faint small" style={{ margin: 0 }}>
          Set by TD_SECURITY_LEVEL in the Docker settings. Change it there.
        </p>
      ) : (
        <div>
          <Button icon={ShieldCheck} onClick={() => setChanging(true)}>
            Change
          </Button>
        </div>
      )}
      {changing && (
        <ChangeLevel
          current={s}
          signIn={signIn}
          onClose={() => setChanging(false)}
          onDone={() => {
            sec.reload();
            onChanged?.();
          }}
        />
      )}
    </div>
  );
}

/** ImportedLevel is the warning at the top of every page when the machine
 * an imported pool came from used another level: an administrator switches
 * to it, or keeps this machine's. onChanged is told after either. */
export function ImportedLevel({ sec, signIn, onChanged }: { sec: Security; signIn: SignIn; onChanged: () => void }) {
  const [switching, setSwitching] = useState(false);
  const act = useAction();
  const old = sec.imported;
  if (!old) return null;
  const was = levelOf(old.level);
  const now = levelOf(sec.level);
  const keep = async () => {
    if (await act.run(() => api.keepSecurity())) onChanged();
  };
  return (
    <>
      <Alert
        tone="warn"
        title={`Your old machine used ${was.name}.`}
        action={
          <div className="row" style={{ gap: 8, flexWrap: "wrap", justifyContent: "flex-end" }}>
            <Button size="sm" variant="primary" icon={ShieldCheck} onClick={() => setSwitching(true)}>
              Switch to {was.name}
            </Button>
            <Button size="sm" loading={act.busy} onClick={keep}>
              Keep {now.name}
            </Button>
          </div>
        }
      >
        {sec.level === "automatic" ? "This machine unlocks by itself until you choose." : `This machine uses ${now.name}.`}
      </Alert>
      <ErrorBanner error={act.error} />
      {switching && <ChangeLevel current={sec} initial={old} signIn={signIn} onClose={() => setSwitching(false)} onDone={onChanged} />}
    </>
  );
}

/** ChangeLevel raises or lowers the level, saying what happens, after the
 * password again. initial is the choice it opens with: the current one
 * unless given. */
export function ChangeLevel({
  current,
  initial,
  signIn,
  onClose,
  onDone,
}: {
  current: Security;
  initial?: { level: Level; also: Also[] };
  signIn: SignIn;
  onClose: () => void;
  onDone: () => void;
}) {
  const [level, setLevel] = useState<Level>(initial?.level ?? current.level);
  const [also, setAlso] = useState<Also[]>(initial?.also ?? current.also);
  const [password, setPassword] = useState("");
  const act = useAction();
  const from = levelOf(current.level);
  const to = levelOf(level);
  const before = hasOptions(current.level) ? current.also : [];
  const after = hasOptions(level) ? also : [];
  const added = options.filter((o) => after.includes(o.id) && !before.includes(o.id));
  const dropped = options.filter((o) => before.includes(o.id) && !after.includes(o.id));
  const same = level === current.level && added.length === 0 && dropped.length === 0;
  let title = "Change the security level";
  let label = "Save";
  let text = "";
  if (to.step > from.step) {
    title = `Raise to ${to.name}?`;
    label = "Raise level";
    text = `${to.after} ${rotates}`;
  } else if (to.step < from.step) {
    title = `Lower to ${to.name}?`;
    label = "Lower level";
    text = to.after;
  } else if (!same) {
    title = "Change who can unlock it?";
    text = [...added.map((o) => o.on), ...dropped.map((o) => o.off), dropped.length > 0 ? rotates : ""].join(" ").trim();
  }
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const ok = await act.run(() => withReauth(signIn, "settings", async () => void (await api.setSecurity(level, after, signIn.sso ? undefined : password))));
    if (ok) {
      onDone();
      onClose();
    }
  };
  return (
    <Modal title={title} icon={ShieldCheck} description="How TritonDrive unlocks after a restart." onClose={onClose} wide>
      <form onSubmit={submit}>
        <div className="modal-body">
          <LevelPicker
            level={level}
            also={also}
            onChange={(l, a) => {
              setLevel(l);
              setAlso(a);
            }}
          />
          {text && (
            <p className="muted" style={{ margin: "14px 0" }}>
              {text}
            </p>
          )}
          {!same && (
            <div style={{ maxWidth: 380 }}>
              <ProofField signIn={signIn} value={password} onChange={setPassword} />
            </div>
          )}
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          <Button type="submit" variant="primary" loading={act.busy} disabled={same}>
            {label}
          </Button>
        </div>
      </form>
    </Modal>
  );
}
