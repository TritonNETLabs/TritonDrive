import { type CSSProperties, type FormEvent, useState } from "react";
import { Mail, Pencil, Plus, Send, Smartphone, Trash2, Webhook } from "lucide-react";
import { type AlertChannel, type AlertInput, type AlertKind, type AlertRecord, type Alerts as AlertsData, api } from "../api";
import { Badge, type BadgeTone, Button, Checkbox, Confirm, ErrorBanner, Loading, Modal, Notice, SelectField, TextField, useAction, useLoad, useToast } from "../components";
import { formatAgo } from "../format";

const kindIcon = { email: Mail, ntfy: Smartphone, webhook: Webhook } as const;

/** kindName says what kind of destination a channel is. */
export function kindName(c: { kind: AlertKind; format?: string }): string {
  if (c.kind === "email") return "Email";
  if (c.kind === "ntfy") return "ntfy";
  return { discord: "Discord", slack: "Slack" }[c.format ?? ""] ?? "Webhook";
}

/** lastResult says how the latest message to a channel went; log is
 * newest first. */
export function lastResult(id: string, log: AlertRecord[]): { tone: BadgeTone; text: string } {
  for (const r of log) {
    const res = r.results.find((x) => x.channel === id);
    if (!res) continue;
    if (res.sent) return { tone: "ok", text: `Last sent ${formatAgo(res.sent)}` };
    if (res.trying) return { tone: "warn", text: `Couldn't send ${formatAgo(r.time)}, trying again: ${res.error}` };
    return { tone: "bad", text: `Couldn't send ${formatAgo(r.time)}: ${res.error}` };
  }
  return { tone: "neutral", text: "Nothing sent yet" };
}

/** toneText colours a line of text for a warning or a failure. */
function toneText(tone: BadgeTone): CSSProperties | undefined {
  if (tone === "bad") return { color: "var(--bad-text)" };
  if (tone === "warn") return { color: "var(--warn-text)" };
  return undefined;
}

const plainList = (gap: number): CSSProperties => ({ listStyle: "none", margin: 0, padding: 0, gap });

/** toInput is what a saved channel's test sends: the server fills in its
 * secrets. */
function toInput(c: AlertChannel): AlertInput {
  const { id, kind, urgent_only, host, port, security, username, from, to, server, topic, url, format } = c;
  return { id, kind, urgent_only, host, port, security, username, from, to, server, topic, url, format };
}

/** AlertSettings manages where alerts go (ADR-0050), and shows what is
 * wrong now and what was sent. */
export function AlertSettings() {
  const alerts = useLoad(() => api.alerts());
  const [editing, setEditing] = useState<AlertChannel | "new" | null>(null);
  const [removing, setRemoving] = useState<AlertChannel | null>(null);
  const [testing, setTesting] = useState<string | null>(null);
  const toast = useToast();
  const data = alerts.data;
  const test = async (c: AlertChannel) => {
    setTesting(c.id);
    try {
      await api.testAlert(toInput(c));
      toast("ok", "Test sent", `Check that it reached ${c.label}.`);
    } catch (e) {
      toast("bad", "The test wasn't sent", e instanceof Error ? e.message : String(e));
    } finally {
      setTesting(null);
      alerts.reload();
    }
  };
  return (
    <div className="stack" style={{ gap: 14 }}>
      <ErrorBanner error={alerts.error} />
      {!data && !alerts.error && <Loading rows={1} />}
      {data && data.channels.length === 0 && (
        <p className="muted small" style={{ margin: 0 }}>
          None yet. Add one, and TritonDrive tells you when an account stops working, files are lost, or it's locked after a restart.
        </p>
      )}
      {data && data.channels.length > 0 && (
        <table aria-label="Alert destinations" className="destinations">
          <tbody>
            {data.channels.map((c) => {
              const Icon = kindIcon[c.kind];
              const last = lastResult(c.id, data.log);
              return (
                <tr key={c.id}>
                  <td>
                    <Icon size={16} aria-hidden />
                  </td>
                  <td style={{ overflowWrap: "anywhere" }}>
                    <div style={{ display: "flex", flexWrap: "wrap", alignItems: "center", gap: "4px 10px" }}>
                      <span style={{ fontWeight: 600 }}>{c.label}</span>
                      {c.urgent_only && <Badge tone="neutral">Urgent only</Badge>}
                    </div>
                    <div className="faint small">
                      {kindName(c)} · <span style={toneText(last.tone)}>{last.text}</span>
                    </div>
                  </td>
                  <td className="actions-cell" style={{ whiteSpace: "nowrap" }}>
                    <Button size="sm" icon={Send} loading={testing === c.id} onClick={() => test(c)}>
                      Test
                    </Button>
                    <Button size="sm" variant="ghost" icon={Pencil} aria-label={`Change ${c.label}`} onClick={() => setEditing(c)} />
                    <Button size="sm" variant="ghost" icon={Trash2} aria-label={`Remove ${c.label}`} onClick={() => setRemoving(c)} />
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
      <div className="row">
        <Button icon={Plus} onClick={() => setEditing("new")}>
          Add destination
        </Button>
      </div>
      {data && data.problems.length > 0 && <Problems problems={data.problems} />}
      {data && data.log.length > 0 && <Sent log={data.log} />}
      {editing && <ChannelDialog channel={editing === "new" ? undefined : editing} onClose={() => setEditing(null)} onSaved={alerts.reload} />}
      {removing && (
        <Confirm
          title={`Stop alerts to ${removing.label}?`}
          confirmLabel="Remove"
          onClose={() => setRemoving(null)}
          onConfirm={async () => {
            await api.removeAlert(removing.id);
            toast("ok", "Alerts stopped there");
            alerts.reload();
          }}
        >
          TritonDrive sends one last message there to say so.
        </Confirm>
      )}
    </div>
  );
}

function Problems({ problems }: { problems: AlertsData["problems"] }) {
  return (
    <div className="stack" style={{ gap: 6 }}>
      <div style={{ fontWeight: 600 }}>Wrong now</div>
      <ul aria-label="Wrong now" className="stack" style={plainList(4)}>
        {problems.map((p) => (
          <li key={`${p.kind}:${p.subject ?? ""}`} className="small">
            <Badge tone={p.urgent ? "bad" : "warn"} dot>
              {p.urgent ? "Urgent" : "Warning"}
            </Badge>{" "}
            {p.title} <span className="faint">· since {formatAgo(p.since)} · {p.sent ? `sent ${formatAgo(p.sent)}` : "sent if it doesn't pass soon"}</span>
          </li>
        ))}
      </ul>
    </div>
  );
}

function Sent({ log }: { log: AlertRecord[] }) {
  const [all, setAll] = useState(false);
  const shown = all ? log : log.slice(0, 5);
  return (
    <div className="stack" style={{ gap: 6 }}>
      <div style={{ fontWeight: 600 }}>Sent lately</div>
      <ul aria-label="Sent lately" className="stack" style={plainList(8)}>
        {shown.map((r) => (
          <li key={r.id} className="small">
            <div>
              <span style={{ fontWeight: 550 }}>{r.title}</span> <span className="faint">· {formatAgo(r.time)}</span>
              {r.test && (
                <>
                  {" "}
                  <Badge tone="neutral">Test</Badge>
                </>
              )}
            </div>
            {r.results.map((x) => (
              <div key={x.channel} className={x.sent ? "faint" : undefined} style={x.sent ? undefined : toneText(x.trying ? "warn" : "bad")}>
                {x.sent ? `Sent to ${x.label}` : x.trying ? `Trying again to ${x.label}: ${x.error}` : `Not sent to ${x.label}: ${x.error}`}
              </div>
            ))}
          </li>
        ))}
      </ul>
      {log.length > 5 && (
        <div>
          <Button size="sm" variant="ghost" onClick={() => setAll(!all)}>
            {all ? "Show fewer" : `Show all ${log.length}`}
          </Button>
        </div>
      )}
    </div>
  );
}

/** newTopic suggests an ntfy topic that's hard to guess: anyone who knows
 * a topic on a public server can read it. */
function newTopic() {
  const b = new Uint8Array(6);
  crypto.getRandomValues(b);
  return "tritondrive-" + Array.from(b, (x) => x.toString(16).padStart(2, "0")).join("");
}

const securityOptions = [
  { value: "starttls", label: "STARTTLS (port 587)" },
  { value: "tls", label: "TLS (port 465)" },
  { value: "none", label: "None (port 25, no sign-in)" },
];

const formatOptions = [
  { value: "json", label: "JSON (Home Assistant, n8n and others)" },
  { value: "discord", label: "Discord" },
  { value: "slack", label: "Slack (or Mattermost)" },
];

const keptNote: Record<AlertKind, string> = {
  email: "The password is kept on this machine without encryption, so alerts still go out while TritonDrive is locked. Use an app password made just for this.",
  ntfy: "The topic and token are kept on this machine without encryption, so alerts still go out while TritonDrive is locked. Anyone who knows the topic can read it: keep it hard to guess.",
  webhook: "The address is kept on this machine without encryption, so alerts still go out while TritonDrive is locked.",
};

/** ChannelDialog adds a destination, or changes one. Secrets left empty
 * keep the saved ones. */
function ChannelDialog({ channel, onClose, onSaved }: { channel?: AlertChannel; onClose: () => void; onSaved: () => void }) {
  const [kind, setKind] = useState<AlertKind>(channel?.kind ?? "email");
  const [to, setTo] = useState(channel?.to?.join(", ") ?? "");
  const [from, setFrom] = useState(channel?.from ?? "");
  const [host, setHost] = useState(channel?.host ?? "");
  const [port, setPort] = useState(channel?.port ? String(channel.port) : "");
  const [security, setSecurity] = useState<string>(channel?.security ?? "starttls");
  const [username, setUsername] = useState(channel?.username ?? "");
  const [password, setPassword] = useState("");
  const [server, setServer] = useState(channel?.kind === "ntfy" && channel.server !== "https://ntfy.sh" ? (channel.server ?? "") : "");
  const [topic, setTopic] = useState(channel?.topic ?? newTopic());
  const [token, setToken] = useState("");
  const [url, setURL] = useState(channel?.url ?? "");
  const [format, setFormat] = useState<string>(channel?.format ?? "json");
  const [urgentOnly, setUrgentOnly] = useState(channel?.urgent_only ?? false);
  const [tested, setTested] = useState(false);
  const act = useAction();
  const trial = useAction();
  const toast = useToast();
  const input = (): AlertInput => {
    const c: AlertInput = { kind, urgent_only: urgentOnly };
    if (channel) c.id = channel.id;
    if (kind === "email") {
      Object.assign(c, {
        to: to.split(",").map((s) => s.trim()).filter(Boolean),
        from: from.trim(),
        host: host.trim(),
        security,
        port: Number(port) || undefined,
        username: security === "none" ? "" : username.trim(),
        password: security === "none" ? "" : password,
      });
    } else if (kind === "ntfy") {
      Object.assign(c, { server: server.trim(), topic: topic.trim(), token: token.trim() });
    } else {
      Object.assign(c, { url: url.trim(), format });
    }
    return c;
  };
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const ok = await act.run(async () => {
      if (channel) await api.changeAlert(channel.id, input());
      else await api.addAlert(input());
    });
    if (ok) {
      toast("ok", channel ? "Saved" : "Alerts go there now");
      onSaved();
      onClose();
    }
  };
  const sendTest = async () => {
    setTested(false);
    if (await trial.run(() => api.testAlert(input()))) setTested(true);
  };
  const keep = "Leave empty to keep the saved one.";
  return (
    <Modal
      title={channel ? `Change ${channel.label}` : "Add an alert destination"}
      icon={kindIcon[kind]}
      description="TritonDrive tells you here when something needs you."
      onClose={onClose}
    >
      <form onSubmit={submit}>
        <div className="modal-body stack" style={{ gap: 12 }}>
          {!channel && (
            <div className="segmented" role="group" aria-label="Send alerts by">
              {(["email", "ntfy", "webhook"] as const).map((k) => {
                const Icon = kindIcon[k];
                return (
                  <button
                    key={k}
                    type="button"
                    aria-pressed={kind === k}
                    onClick={() => {
                      setKind(k);
                      setTested(false);
                      trial.setError(null);
                    }}
                  >
                    <Icon size={14} aria-hidden />
                    {k === "email" ? "Email" : k === "ntfy" ? "ntfy (phone)" : "Webhook"}
                  </button>
                );
              })}
            </div>
          )}
          {kind === "email" && (
            <>
              <TextField label="Send to" value={to} onChange={setTo} required autoFocus placeholder="you@example.com" help="Separate addresses with commas." />
              <TextField label="From" value={from} onChange={setFrom} required placeholder="nas@example.com" help="Your mail server may want one of your own addresses here." />
              <TextField label="Mail server" value={host} onChange={setHost} required placeholder="smtp.example.com" />
              <div style={{ display: "grid", gridTemplateColumns: "minmax(0, 2fr) minmax(0, 1fr)", gap: 12 }}>
                <SelectField label="Encryption" value={security} onChange={setSecurity} options={securityOptions} />
                <TextField label="Port" value={port} onChange={setPort} placeholder={{ starttls: "587", tls: "465", none: "25" }[security]} />
              </div>
              {security !== "none" && (
                <>
                  <TextField label="User name" value={username} onChange={setUsername} autoComplete="off" help="If your mail server asks you to sign in." />
                  <TextField
                    label="Password"
                    type="password"
                    value={password}
                    onChange={setPassword}
                    autoComplete="new-password"
                    help={channel?.password_set ? keep : undefined}
                  />
                </>
              )}
            </>
          )}
          {kind === "ntfy" && (
            <>
              <TextField label="Topic" value={topic} onChange={setTopic} required mono help="In the ntfy app, subscribe to this topic." />
              <TextField label="Server" value={server} onChange={setServer} placeholder="https://ntfy.sh" help="Leave empty for ntfy.sh, or enter your own." />
              <TextField
                label="Access token"
                type="password"
                value={token}
                onChange={setToken}
                autoComplete="new-password"
                help={channel?.token_set ? keep : "Only if your ntfy server asks for one."}
              />
            </>
          )}
          {kind === "webhook" && (
            <>
              <TextField
                label="Address"
                value={url}
                onChange={setURL}
                required
                autoFocus
                mono
                placeholder="https://"
                help={channel ? "Leave it as it is to keep the saved one." : undefined}
              />
              <SelectField label="Format" value={format} onChange={setFormat} options={formatOptions} />
            </>
          )}
          <Checkbox
            label="Urgent alerts only"
            checked={urgentOnly}
            onChange={setUrgentOnly}
            help="TritonDrive locked, files lost, an account refusing its sign-in, the pool's records not saved."
          />
          <p className="muted small" style={{ margin: 0 }}>
            {keptNote[kind]}
          </p>
          {tested && <Notice kind="ok">Test sent. Check that it arrived.</Notice>}
          <ErrorBanner error={trial.error ?? act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          <Button type="button" icon={Send} loading={trial.busy} onClick={sendTest}>
            Send a test
          </Button>
          <Button type="submit" variant="primary" loading={act.busy}>
            {channel ? "Save" : "Add"}
          </Button>
        </div>
      </form>
    </Modal>
  );
}
