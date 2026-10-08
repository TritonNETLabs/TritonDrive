import { type FormEvent, useEffect, useState } from "react";
import { Bot, Download, KeyRound, Lock, Network, RefreshCw, Server, ShieldCheck, Trash2, UserRound } from "lucide-react";
import { ApiError, api, browser, type KeyRotation, type KeySlot, type NewRecoveryKey, type SignIn, ssoURL, type User } from "../api";
import { Alert, Badge, Button, Confirm, CopyField, ErrorBanner, Modal, TextField, useAction, useLoad, useToast } from "../components";
import { formatAgo } from "../format";

/** download saves a recovery key as a text file. */
export function download(key: string, name = "tritondrive-recovery-key.txt") {
  const url = URL.createObjectURL(new Blob([key + "\n"], { type: "text/plain" }));
  const a = document.createElement("a");
  a.href = url;
  a.download = name;
  a.click();
  URL.revokeObjectURL(url);
}

const kindName = {
  node: "This machine",
  recovery: "Recovery key",
  passphrase: "Passphrase",
  admin: "Administrator",
  service: "Service account",
  user: "User",
  tang: "Tang server",
} as const;
const kindIcon = { node: Server, recovery: KeyRound, passphrase: Lock, admin: ShieldCheck, service: Bot, user: UserRound, tang: Network } as const;

/** kept says whether people keep a slot's secret: a recovery key or a
 * passphrase. The others are this machine's, or follow the security level
 * (ADR-0049). */
const kept = (s: KeySlot) => s.kind === "recovery" || s.kind === "passphrase";

/** slotTitle and slotText describe a slot in the table. */
function slotTitle(s: KeySlot) {
  if (s.kind === "node") return kindName.node;
  if (s.kind === "tang") return kindName.tang;
  return s.label || kindName[s.kind];
}
function slotText(s: KeySlot) {
  if (s.kind === "node") return "Opens the keys when TritonDrive starts";
  if (!kept(s)) return "Unlocks TritonDrive after a restart, as the security level says";
  return `Added ${formatAgo(s.created)}`;
}

const stageName: Record<KeyRotation["stage"], string> = {
  saving: "Saving the new master key to the pool's clouds",
  switching: "Switching to the new master key",
  rewrapping: "Wrapping file keys again",
  resealing: "Sealing stored passwords and secrets again",
  snapshots: "Taking fresh metadata snapshots",
  retiring: "Retiring the old master key",
  done: "Done",
};

/** rotatedText says what a finished rotation did. */
function rotatedText(r: KeyRotation) {
  const files = r.rewrapped === 1 ? "1 file version" : `${r.rewrapped} file versions`;
  const secrets = r.resealed === 1 ? "1 stored secret" : `${r.resealed} stored secrets`;
  return `Rotated ${formatAgo(r.finished ?? r.started)}: the keys of ${files} and ${secrets} are wrapped by the new master key, and the old one is gone from every key slot.`;
}

/** KeySlots manages the ways into the master keys that encrypt everything
 * (ADR-0044): this machine's key file, opened at start, and the recovery
 * keys and passphrases people keep, which open the pool on a new machine.
 * Changes ask for proof again: the password, or with an identity provider a
 * fresh sign-in there (the server says when one is needed, and the browser
 * goes to sign in and comes back confirmed). */
export function KeySlots({ user, signIn, confirmed, error }: { user: User; signIn: SignIn; confirmed?: boolean; error?: string | null }) {
  const keys = useLoad(() => api.keys());
  const [password, setPassword] = useState("");
  const [label, setLabel] = useState("");
  const [made, setMade] = useState<NewRecoveryKey | null>(null);
  const [passphrase, setPassphrase] = useState(false);
  const [removing, setRemoving] = useState<KeySlot | null>(null);
  const [rotating, setRotating] = useState(false);
  const act = useAction();
  const toast = useToast();
  const proof = signIn.sso ? undefined : password;

  // change runs a slot change; a stale sign-in at the identity provider
  // sends the browser to sign in again, and back here.
  const change = async (fn: () => Promise<void>) => {
    try {
      await fn();
      keys.reload();
    } catch (err) {
      if (signIn.sso && err instanceof ApiError && err.code === "reauth") {
        browser.go(ssoURL({ reauth: true, page: "settings" }));
        return;
      }
      throw err;
    }
  };
  const addRecovery = (e: FormEvent) => {
    e.preventDefault();
    act.run(() =>
      change(async () => {
        setMade(await api.addRecoveryKey(label.trim(), proof));
        setLabel("");
      }),
    );
  };

  const st = keys.data;
  const ways = st?.slots.filter(kept).length ?? 0;
  const rotation = st?.rotation;
  // While a rotation runs, follow it.
  const { reload } = keys;
  useEffect(() => {
    if (!rotation?.running) return;
    const t = window.setInterval(reload, 2000);
    return () => window.clearInterval(t);
  }, [rotation?.running, reload]);
  return (
    <div className="stack" style={{ gap: 14 }}>
      {st && ways === 0 && (
        <Alert tone="warn" title="No recovery key yet">
          If this machine is lost, nobody can import the pool on new hardware without a recovery key or a passphrase. Add one, and keep it away from this machine.
        </Alert>
      )}
      {st?.legacy && (
        <Alert tone="warn" title="The master key is from before key slots">
          A recovery key downloaded before this version still opens the pool. If you don't know where every copy is, rotate the master key below.
        </Alert>
      )}
      {st && !st.saved && !rotation?.running && <Alert>The pool's copy of these key slots is not up to date yet. It goes with the next snapshot.</Alert>}
      {made && (
        <div className="stack" style={{ gap: 8 }}>
          <Alert tone="ok" title={made.slot.label ? `New recovery key: ${made.slot.label}` : "New recovery key"}>
            Write it down or download it now: it won't be shown again. Keep it away from this machine.
          </Alert>
          <CopyField value={made.key} label="recovery key" />
          <div className="row" style={{ gap: 8 }}>
            <Button icon={Download} onClick={() => download(made.key)}>
              Download
            </Button>
            <Button variant="ghost" onClick={() => setMade(null)}>
              I've kept it safe
            </Button>
          </div>
        </div>
      )}
      <ErrorBanner error={act.error ?? error ?? keys.error} />
      {st && (
        <table aria-label="Key slots">
          <tbody>
            {st.slots.map((s) => {
              const Icon = kindIcon[s.kind];
              return (
                <tr key={s.id}>
                  <td style={{ width: 28 }}>
                    <Icon size={16} aria-hidden />
                  </td>
                  <td>
                    <div style={{ fontWeight: 600 }}>{slotTitle(s)}</div>
                    <div className="faint small">{slotText(s)}</div>
                  </td>
                  <td>{s.kind !== "node" && <Badge>{kindName[s.kind]}</Badge>}</td>
                  <td className="actions-cell">
                    {kept(s) && (
                      <Button size="sm" variant="ghost" icon={Trash2} aria-label={`Remove ${s.label || kindName[s.kind]}`} disabled={ways <= 1} onClick={() => setRemoving(s)} />
                    )}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
      {signIn.sso ? (
        confirmed && !act.error ? (
          <Alert tone="ok">Confirmed. You can change the key slots for the next five minutes.</Alert>
        ) : (
          <p className="muted small" style={{ margin: 0 }}>
            To confirm it's you, {signIn.sso} asks you to sign in again first.
          </p>
        )
      ) : (
        <div style={{ maxWidth: 380 }}>
          <TextField label={`Password for ${user.name}`} type="password" value={password} onChange={setPassword} autoComplete="current-password" help="Asked again for every change here." />
        </div>
      )}
      <form className="row" style={{ alignItems: "flex-end", gap: 8, flexWrap: "wrap" }} onSubmit={addRecovery}>
        <div className="grow" style={{ minWidth: 200 }}>
          <TextField label="Label" value={label} onChange={setLabel} placeholder="in the safe, with a friend…" />
        </div>
        <Button type="submit" variant="primary" icon={KeyRound} loading={act.busy}>
          Add recovery key
        </Button>
        <Button type="button" icon={Lock} onClick={() => setPassphrase(true)}>
          Add passphrase
        </Button>
      </form>
      {passphrase && (
        <PassphraseDialog
          onClose={() => setPassphrase(false)}
          onAdd={(lbl, pass) =>
            change(async () => {
              await api.addPassphrase(lbl, pass, proof);
              toast("ok", "Passphrase added");
            })
          }
        />
      )}
      <RotationPanel rotation={rotation} onRotate={() => setRotating(true)} />
      {rotating && (
        <Confirm title="Rotate the master key?" confirmLabel="Rotate" onClose={() => setRotating(false)} onConfirm={() => change(async () => { await api.rotateKeys(proof); })}>
          TritonDrive makes a new master key, wraps every file's key and every stored secret again under it, and takes fresh metadata snapshots. Then the old master key
          leaves every key slot, here and in the pool's clouds. It runs in the background, and files stay readable meanwhile. Recovery keys and passphrases stay as they
          are. Files aren't encrypted again: someone who already has the old master key and an old copy of the pool's metadata can still read files that haven't
          changed since.
        </Confirm>
      )}
      {removing && (
        <Confirm
          title={`Remove ${removing.label || kindName[removing.kind].toLowerCase()}?`}
          confirmLabel="Remove"
          onClose={() => setRemoving(null)}
          onConfirm={() =>
            change(async () => {
              await api.removeKeySlot(removing.id, proof);
              if (made?.slot.id === removing.id) setMade(null);
            })
          }
        >
          It will no longer open the pool. If it may have leaked, rotate the master key too: a copy of the key slots taken before now still opens with it.
        </Confirm>
      )}
    </div>
  );
}

function PassphraseDialog({ onClose, onAdd }: { onClose: () => void; onAdd: (label: string, passphrase: string) => Promise<void> }) {
  const [label, setLabel] = useState("");
  const [pass, setPass] = useState("");
  const [again, setAgain] = useState("");
  const act = useAction();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (pass !== again) {
      act.setError("The passphrases differ.");
      return;
    }
    if (await act.run(() => onAdd(label.trim(), pass))) onClose();
  };
  return (
    <Modal title="Add a passphrase" icon={Lock} description="A passphrase opens the pool on a new machine, like a recovery key you can remember. Use a long one: anyone with it and the pool's clouds can read everything." onClose={onClose}>
      <form onSubmit={submit}>
        <div className="modal-body stack" style={{ gap: 12 }}>
          <TextField label="Label" value={label} onChange={setLabel} placeholder="family" />
          <TextField label="Passphrase" type="password" value={pass} onChange={setPass} required autoComplete="new-password" help="12 characters or more; four or five unrelated words work well." />
          <TextField label="Passphrase again" type="password" value={again} onChange={setAgain} required autoComplete="new-password" />
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          <Button type="submit" variant="primary" loading={act.busy}>
            Add passphrase
          </Button>
        </div>
      </form>
    </Modal>
  );
}

/** RotationPanel follows a master key rotation, or offers one. */
function RotationPanel({ rotation: r, onRotate }: { rotation?: KeyRotation; onRotate: () => void }) {
  return (
    <div className="stack" style={{ gap: 8, borderTop: "1px solid var(--border)", paddingTop: 14 }}>
      {r?.running ? (
        <>
          <div className="spread">
            <span style={{ fontWeight: 550 }}>
              Rotating the master key: {stageName[r.stage]}
              {r.of > 0 && ` (${r.done} of ${r.of})`}
            </span>
          </div>
          <div className="progress" role="progressbar" aria-label="Rotating the master key" aria-valuemin={0} aria-valuemax={Math.max(r.of, 1)} aria-valuenow={r.done}>
            <span style={{ width: `${r.of > 0 ? Math.min(100, (r.done / r.of) * 100) : 0}%` }} />
          </div>
          <span className="muted small">Files stay readable and writable meanwhile. If TritonDrive stops, the rotation goes on when it starts again.</span>
        </>
      ) : (
        <>
          {r?.error && (
            <Alert tone="bad" title="The master key rotation stopped">
              {stageName[r.stage]}: {r.error}. Rotating again goes on from where it stopped.
            </Alert>
          )}
          <div className="row" style={{ gap: 12, flexWrap: "wrap" }}>
            <Button icon={RefreshCw} onClick={onRotate}>
              {r?.error ? "Rotate again" : "Rotate master key"}
            </Button>
            <span className="muted small" style={{ flex: 1, minWidth: 220 }}>
              {r && !r.error ? rotatedText(r) : "Do it when a recovery key, a passphrase or this machine's key file may have got out. Removing that key slot isn't enough on its own."}
            </span>
          </div>
        </>
      )}
    </div>
  );
}
