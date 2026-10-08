import { type FormEvent, useState } from "react";
import { Network, Plus, ShieldAlert, Trash2 } from "lucide-react";
import { ApiError, api, browser, type SignIn, ssoURL, type TangCheck, type TangServer, type User, type Volume } from "../api";
import { Badge, type BadgeTone, Button, Checkbox, Confirm, ErrorBanner, LinkButton, Loading, Modal, TextField, useAction, useLoad, useToast } from "../components";
import { formatAgo } from "../format";

/** withReauth runs a change that asks for proof again; with an identity
 * provider, a stale sign-in there sends the browser to sign in again and
 * back to page. */
export async function withReauth(signIn: SignIn | undefined, page: string, fn: () => Promise<void>) {
  try {
    await fn();
  } catch (err) {
    if (signIn?.sso && err instanceof ApiError && err.code === "reauth") {
      browser.go(ssoURL({ reauth: true, page }));
      return;
    }
    throw err;
  }
}

/** tangStatus says how a Tang server is doing, from TritonDrive's last
 * asking. */
export function tangStatus(t: TangServer): { tone: BadgeTone; label: string; text: string } {
  if (t.untrusted) return { tone: "bad", label: "Keys changed", text: "Its keys changed, and none it had signed the new ones. Check them before it opens anything again." };
  if (t.error) {
    return { tone: "warn", label: "Not answering", text: t.answered ? `Last answered ${formatAgo(t.answered)}: ${t.error}` : t.error };
  }
  if (t.answered) return { tone: "ok", label: "Answering", text: `Answered ${formatAgo(t.answered)}` };
  return { tone: "neutral", label: "Not asked yet", text: "TritonDrive asks it every minute." };
}

/** hostOf is a server's address without the scheme. */
export function hostOf(url: string) {
  try {
    return new URL(url).host;
  } catch {
    return url;
  }
}

function volumesText(t: TangServer) {
  if (t.volumes.length === 0) return "Opens no volume yet: choose it in a private volume's menu, on Volumes.";
  const names = t.volumes.map((v) => (v.bound ? v.volume : `${v.volume} (once it's next open)`));
  return `Opens ${names.join(", ")}`;
}

/** ProofField asks for the password a change needs again, or says that the
 * identity provider will ask. */
export function ProofField({ signIn, value, onChange }: { signIn?: SignIn; value: string; onChange: (v: string) => void }) {
  if (signIn?.sso) {
    return (
      <p className="muted small" style={{ margin: 0 }}>
        To confirm it's you, {signIn.sso} may ask you to sign in again first.
      </p>
    );
  }
  return <TextField label="Your password" type="password" value={value} onChange={onChange} required autoComplete="current-password" />;
}

/** TangServers manages the Tang servers that open private volumes
 * (ADR-0048): adding one after comparing its signing key's thumbprint with
 * tang-show-keys on the server, checking its keys again when they changed
 * unsigned, and removing one that opens nothing. */
export function TangServers({ signIn }: { user: User; signIn: SignIn }) {
  const servers = useLoad(() => api.tangServers());
  const [adding, setAdding] = useState(false);
  const [trusting, setTrusting] = useState<TangServer | null>(null);
  const [removing, setRemoving] = useState<TangServer | null>(null);
  const [password, setPassword] = useState("");
  const toast = useToast();
  const proof = signIn.sso ? undefined : password;
  const list = servers.data;
  return (
    <div className="stack" style={{ gap: 14 }}>
      <ErrorBanner error={servers.error} />
      {!list && !servers.error && <Loading rows={1} />}
      {list && list.length === 0 && (
        <p className="muted small" style={{ margin: 0 }}>
          None yet. TritonDrive keeps only a key bound to the server: the server never learns a volume's key, and someone with a copy of TritonDrive's data can open
          its volumes only while they can reach the server.
        </p>
      )}
      {list && list.length > 0 && (
        <table aria-label="Tang servers">
          <tbody>
            {list.map((t) => {
              const st = tangStatus(t);
              return (
                <tr key={t.id}>
                  <td style={{ width: 28 }}>
                    <Network size={16} aria-hidden />
                  </td>
                  <td style={{ overflowWrap: "anywhere" }}>
                    <div style={{ display: "flex", flexWrap: "wrap", alignItems: "center", gap: "4px 10px" }}>
                      <span style={{ fontWeight: 600 }}>{t.url}</span>
                      <Badge tone={st.tone} dot title={st.text}>
                        {st.label}
                      </Badge>
                    </div>
                    <div className="faint small mono" title="Its signing key, as tang-show-keys prints it">
                      {t.thumbprints.join(", ")}
                    </div>
                    <div className="faint small">{volumesText(t)}</div>
                    {(t.error || t.untrusted) && <div className="muted small">{st.text}</div>}
                    {t.untrusted && (
                      <div style={{ marginTop: 8 }}>
                        <Button size="sm" icon={ShieldAlert} onClick={() => setTrusting(t)}>
                          Check its keys
                        </Button>
                      </div>
                    )}
                  </td>
                  <td className="actions-cell">
                    <Button
                      size="sm"
                      variant="ghost"
                      icon={Trash2}
                      aria-label={`Remove ${t.url}`}
                      title={t.volumes.length > 0 ? "It opens volumes: stop that first, in each volume's menu" : undefined}
                      disabled={t.volumes.length > 0}
                      onClick={() => setRemoving(t)}
                    />
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
      <div className="row">
        <Button icon={Plus} onClick={() => setAdding(true)}>
          Add Tang server
        </Button>
      </div>
      {adding && <AddTang signIn={signIn} onClose={() => setAdding(false)} onAdded={servers.reload} />}
      {trusting && <TrustTang server={trusting} signIn={signIn} onClose={() => setTrusting(null)} onTrusted={servers.reload} />}
      {removing && (
        <Confirm
          title={`Remove ${hostOf(removing.url)}?`}
          confirmLabel="Remove"
          onClose={() => setRemoving(null)}
          onConfirm={() =>
            withReauth(signIn, "settings", async () => {
              await api.removeTang(removing.id, proof);
              toast("ok", "Tang server removed");
              servers.reload();
            })
          }
        >
          <p style={{ marginBottom: 14 }}>TritonDrive forgets the server and the key it bound to it.</p>
          <ProofField signIn={signIn} value={password} onChange={setPassword} />
        </Confirm>
      )}
    </div>
  );
}

/** Thumbprints shows a server's signing keys for the administrator to
 * compare with tang-show-keys. */
export function Thumbprints({ check }: { check: TangCheck }) {
  return (
    <div className="stack" style={{ gap: 6 }}>
      <div style={{ fontWeight: 550 }}>{check.thumbprints.length === 1 ? "Its signing key" : "Its signing keys"}</div>
      {check.thumbprints.map((thp) => (
        <code key={thp} className="mono" style={{ wordBreak: "break-all" }}>
          {thp}
        </code>
      ))}
      <span className="muted small">
        On the Tang server, run <code className="mono">tang-show-keys</code> (with its port, if not 80) and check that it prints the same. If it doesn't, something
        else answered at that address: don't add it.
      </span>
    </div>
  );
}

function AddTang({ signIn, onClose, onAdded }: { signIn: SignIn; onClose: () => void; onAdded: () => void }) {
  const [url, setURL] = useState("");
  const [check, setCheck] = useState<TangCheck | null>(null);
  const [password, setPassword] = useState("");
  const act = useAction();
  const toast = useToast();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (!check) {
      await act.run(async () => setCheck(await api.checkTang(url.trim())));
      return;
    }
    await act.run(() =>
      withReauth(signIn, "settings", async () => {
        await api.addTang(check.url, check.thumbprints[0], signIn.sso ? undefined : password);
        toast("ok", "Tang server added");
        onAdded();
        onClose();
      }),
    );
  };
  return (
    <Modal title="Add a Tang server" icon={Network} description="It opens the private volumes you choose when TritonDrive starts, while it answers." onClose={onClose}>
      <form onSubmit={submit}>
        <div className="modal-body stack" style={{ gap: 12 }}>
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
            help="As clevis takes it: http://host, with :port if not 80."
          />
          {check && <Thumbprints check={check} />}
          {check && <ProofField signIn={signIn} value={password} onChange={setPassword} />}
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          <Button type="submit" variant="primary" loading={act.busy}>
            {check ? "It matches: add it" : "Check"}
          </Button>
        </div>
      </form>
    </Modal>
  );
}

function TrustTang({ server, signIn, onClose, onTrusted }: { server: TangServer; signIn: SignIn; onClose: () => void; onTrusted: () => void }) {
  const check = useLoad(() => api.checkTang(server.url));
  const [password, setPassword] = useState("");
  const act = useAction();
  const toast = useToast();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (!check.data) return;
    const thp = check.data.thumbprints[0];
    await act.run(() =>
      withReauth(signIn, "settings", async () => {
        await api.trustTang(server.id, thp, signIn.sso ? undefined : password);
        toast("ok", "Its new keys are trusted");
        onTrusted();
        onClose();
      }),
    );
  };
  return (
    <Modal
      title={`Check ${hostOf(server.url)}'s keys`}
      icon={ShieldAlert}
      tone="warn"
      description="Its keys changed, and none it had signed the new ones: perhaps the old ones were deleted before TritonDrive saw the new. Until you check them, it opens nothing."
      onClose={onClose}
    >
      <form onSubmit={submit}>
        <div className="modal-body stack" style={{ gap: 12 }}>
          {check.data && <Thumbprints check={check.data} />}
          {check.data && <ProofField signIn={signIn} value={password} onChange={setPassword} />}
          <ErrorBanner error={act.error ?? check.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          <Button type="submit" variant="primary" loading={act.busy} disabled={!check.data}>
            It matches: trust them
          </Button>
        </div>
      </form>
    </Modal>
  );
}

/** VolumeTang chooses the Tang servers that open a private volume. */
export function VolumeTang({
  volume,
  servers,
  signIn,
  onClose,
  onSaved,
}: {
  volume: Volume;
  servers: TangServer[];
  signIn?: SignIn;
  onClose: () => void;
  onSaved: () => void;
}) {
  const had = servers.filter((t) => t.volumes.some((v) => v.volume === volume.name)).map((t) => t.id);
  const [chosen, setChosen] = useState<string[]>(had);
  const [password, setPassword] = useState("");
  const act = useAction();
  const toast = useToast();
  const dropped = had.some((id) => !chosen.includes(id));
  const added = chosen.some((id) => !had.includes(id));
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    await act.run(() =>
      withReauth(signIn, "volumes", async () => {
        await api.setVolumeTang(volume.name, chosen, signIn?.sso ? undefined : password);
        toast("ok", chosen.length > 0 ? `Tang servers chosen for “${volume.name}”` : `“${volume.name}” no longer opens through Tang`);
        onSaved();
        onClose();
      }),
    );
  };
  return (
    <Modal
      title={`Tang servers for ${volume.name}`}
      icon={Network}
      description="A Tang server you choose opens this volume when TritonDrive starts, with no one signing in, as long as it answers. Any one of them is enough."
      onClose={onClose}
    >
      <form onSubmit={submit}>
        <div className="modal-body stack" style={{ gap: 12 }}>
          {servers.length === 0 ? (
            <p className="muted" style={{ margin: 0 }}>
              No Tang servers yet. Add one in Settings, under Tang servers.
            </p>
          ) : (
            servers.map((t) => (
              <Checkbox
                key={t.id}
                label={t.url}
                help={tangStatus(t).label.toLowerCase()}
                checked={chosen.includes(t.id)}
                onChange={(on) => setChosen(on ? [...chosen, t.id] : chosen.filter((id) => id !== t.id))}
              />
            ))
          )}
          {added && volume.locked && <p className="muted small" style={{ margin: 0 }}>It's locked: a server can open it once someone has opened it here.</p>}
          {dropped && (
            <p className="muted small" style={{ margin: 0 }}>
              A server taken away loses its copy of the volume's key, and the volume gets a new key the next time it's open.
            </p>
          )}
          {servers.length > 0 && <ProofField signIn={signIn} value={password} onChange={setPassword} />}
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          {servers.length === 0 ? (
            <LinkButton href="#/settings" variant="primary">
              Go to Settings
            </LinkButton>
          ) : (
            <Button type="submit" variant="primary" loading={act.busy}>
              Save
            </Button>
          )}
        </div>
      </form>
    </Modal>
  );
}
