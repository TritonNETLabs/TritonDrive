import { type FormEvent, type ReactNode, useEffect, useState } from "react";
import { ChartColumn, ChevronRight, Cloud, Gauge, KeyRound, LogIn, Plug, Plus, RefreshCw, Trash2 } from "lucide-react";
import { api, type Account, type Probe, type Provider } from "../api";
import {
  Alert,
  Badge,
  Button,
  CapacityMeter,
  Checkbox,
  Confirm,
  Empty,
  ErrorBanner,
  Loading,
  Menu,
  Modal,
  PageHeader,
  ProviderIcon,
  TextField,
  providerIcon,
  useAction,
  useLoad,
  useToast,
} from "../components";
import { formatAgo, formatBytes, parseSize } from "../format";
import { AccountSpeed, usePerformance } from "../speed";
import { TroubleBadge, oauthProviders, secretRefused, troubleOf, troubleText } from "../trouble";
import { TodayLine, restText } from "./Space";
import { TrafficDialog } from "./Traffic";

function stateBadge(a: Account) {
  if (!a.in_pool) return <Badge>Not in pool</Badge>;
  if (troubleOf(a)) return <TroubleBadge account={a} />;
  if (a.draining) return <Badge tone="warn" dot>Draining</Badge>;
  return <Badge tone="ok" dot>In pool</Badge>;
}

/** Accounts registers cloud storage accounts and shows their space. */
export function Accounts({ query }: { query: URLSearchParams }) {
  const accounts = useLoad(() => api.accounts());
  const providers = useLoad(() => api.providers());
  const perf = usePerformance();
  const perfOf = (name: string) => perf.data?.accounts.find((p) => p.name === name);
  const [adding, setAdding] = useState(false);
  const [deleting, setDeleting] = useState<Account | null>(null);
  const [editing, setEditing] = useState<Account | null>(null);
  const [viewing, setViewing] = useState<Account | null>(null);
  const [refreshing, setRefreshing] = useState<string | null>(null);
  const [rekeying, setRekeying] = useState<Account | null>(null);
  const [error, setError] = useState<string | null>(null);
  const toast = useToast();
  const added = query.get("added");
  const signedIn = query.get("signed_in");
  const failed = query.get("error");
  const label = (id: string) => providers.data?.find((p) => p.id === id)?.label ?? id;
  const providerOf = (a: Account) => providers.data?.find((p) => p.id === a.provider);
  /** renew is how an account gets new credentials, if it can (ADR-0042). */
  const renew = (a: Account) => {
    if (oauthProviders.includes(a.provider)) return { label: "Sign in again", icon: LogIn, onSelect: () => signInAgain(a) };
    if (providerOf(a)?.fields?.some((f) => f.credential)) return { label: a.provider === "s3" ? "Change key" : "Change credentials", icon: KeyRound, onSelect: () => setRekeying(a) };
    return null;
  };

  const signInAgain = async (a: Account) => {
    setError(null);
    try {
      const { url } = a.provider === "onedrive" ? await api.startMicrosoftAgain(a.name) : await api.startGoogleAgain(a.name);
      window.location.assign(url);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    }
  };

  // A Google or Microsoft account that reports no limit is added after the sign-in;
  // its size is asked for at once (ADR-0014).
  const [askedSize, setAskedSize] = useState(false);
  const addedAccount = accounts.data?.find((a) => a.name === added);
  useEffect(() => {
    if (!askedSize && addedAccount?.needs_size) {
      setAskedSize(true);
      setEditing(addedAccount);
    }
  }, [askedSize, addedAccount]);

  const refresh = async (a: Account) => {
    setRefreshing(a.name);
    setError(null);
    try {
      const fresh = await api.refreshAccount(a.name);
      accounts.setData((list) => (list ?? []).map((x) => (x.name === a.name ? fresh : x)));
      toast(fresh.error ? "bad" : "ok", fresh.error ? `${a.name} couldn't be reached` : `${a.name} refreshed`, fresh.error || undefined);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setRefreshing(null);
    }
  };

  return (
    <>
      <PageHeader
        title="Cloud accounts"
        subtitle="The storage your NAS is built from. Each account is a separate failure domain: redundancy spreads copies across them."
        actions={
          <Button variant="primary" icon={Plus} onClick={() => setAdding(true)}>
            Add account
          </Button>
        }
      />
      {added && <Alert tone="ok">Account “{added}” was added.</Alert>}
      {signedIn && <Alert tone="ok">“{signedIn}” is signed in again: TritonDrive uses its new access from now on.</Alert>}
      <ErrorBanner error={failed ?? accounts.error ?? error} />
      {!accounts.data && !accounts.error && <Loading rows={2} />}
      {accounts.data && accounts.data.length === 0 && (
        <Empty
          icon={Cloud}
          title="Add your first cloud account"
          action={
            <Button variant="primary" icon={Plus} onClick={() => setAdding(true)}>
              Add account
            </Button>
          }
        >
          Google Drive and OneDrive accounts, S3-compatible buckets, or local folders. Then combine them into a storage pool.
        </Empty>
      )}
      {accounts.data && accounts.data.length > 0 && (
        <div className="grid-auto">
          {accounts.data.map((a) => (
            <article key={a.name} className="card item-card" aria-label={a.name}>
              <div className="item-head">
                <div className="tile-icon neutral">
                  <ProviderIcon provider={a.provider} />
                </div>
                <div style={{ flex: 1, minWidth: 0 }}>
                  <div className="item-title truncate">{a.name}</div>
                  <div className="faint small truncate" title={a.domain}>
                    {label(a.provider)} · {a.domain}
                  </div>
                </div>
                {stateBadge(a)}
                <Menu
                  label={`Actions for ${a.name}`}
                  items={[
                    { label: "Refresh", icon: RefreshCw, onSelect: () => refresh(a) },
                    renew(a),
                    { label: "Limits", icon: Gauge, onSelect: () => setEditing(a) },
                    { label: "Traffic history", icon: ChartColumn, onSelect: () => setViewing(a) },
                    !a.in_pool && { label: "Remove account", icon: Trash2, danger: true, onSelect: () => setDeleting(a) },
                  ]}
                />
              </div>
              <div>
                <div className="spread" style={{ marginBottom: 8, alignItems: "baseline" }}>
                  <span>
                    <span style={{ fontSize: 20, fontWeight: 650, letterSpacing: "-0.02em" }}>{a.free >= 0 ? formatBytes(a.free) : "No limit"}</span>
                    <span className="muted small"> {a.free >= 0 ? "free" : "reported"}</span>
                  </span>
                  <span className="muted small">{a.total > 0 ? `${formatBytes(a.used)} of ${formatBytes(a.total)} used` : `${formatBytes(a.used)} used`}</span>
                </div>
                <CapacityMeter total={a.total} used={a.used} pool={a.in_pool ? a.stored : 0} />
                {(a.bin ?? 0) > 0 && (
                  <div className="muted small" style={{ marginTop: 6 }}>
                    {formatBytes(a.bin!)} of the used space is in the recycle bin. Microsoft empties it after 30 days.
                  </div>
                )}
              </div>
              <div className="facts">
                <div>
                  <div className="fact-label">Pool data</div>
                  <div className="fact-value">{a.in_pool ? formatBytes(a.stored) : "—"}</div>
                </div>
                <div>
                  <div className="fact-label">Pool may store</div>
                  <div className="fact-value">{a.quota > 0 ? formatBytes(a.quota) : a.needs_size ? "Not set" : "All it has free"}</div>
                </div>
                <div>
                  <div className="fact-label">Last checked</div>
                  <div className="fact-value">{refreshing === a.name ? "Checking…" : formatAgo(a.checked)}</div>
                </div>
              </div>
              <div>
                <div className="fact-label">Today (UTC)</div>
                <TodayLine account={a} />
              </div>
              {a.needs_size && (
                <Alert
                  tone="warn"
                  action={
                    <Button size="sm" onClick={() => setEditing(a)}>
                      Set a size
                    </Button>
                  }
                >
                  {noSize(a.provider)}. Set the most the pool may store here{a.in_pool ? ", so the pool can count its room" : " before adding it to the pool"}.
                </Alert>
              )}
              {a.in_pool && troubleOf(a) && (
                <Alert
                  tone={troubleOf(a)!.tone === "bad" ? "bad" : "warn"}
                  action={
                    a.problem?.kind === "refused" &&
                    (secretRefused(a) ? (
                      <Button size="sm" icon={KeyRound} onClick={() => (window.location.hash = "#/settings")}>
                        Open Settings
                      </Button>
                    ) : (
                      renew(a) && (
                        <Button size="sm" icon={renew(a)!.icon} onClick={renew(a)!.onSelect}>
                          {renew(a)!.label}
                        </Button>
                      )
                    ))
                  }
                >
                  {troubleText(a)}
                </Alert>
              )}
              {a.rest && <Alert tone="warn">{restText(a.rest)}.</Alert>}
              {a.error && (
                <Alert tone="bad">
                  Last check failed: {a.error}
                </Alert>
              )}
              <AccountSpeed perf={perfOf(a.name)} onTested={perf.reload} />
            </article>
          ))}
        </div>
      )}
      {adding && providers.data && (
        <AddAccount
          providers={providers.data}
          onClose={() => setAdding(false)}
          onAdded={(name) => {
            setAdding(false);
            toast("ok", `Account “${name}” added`);
            accounts.reload();
          }}
        />
      )}
      {editing && (
        <LimitsDialog account={editing} provider={providers.data?.find((p) => p.id === editing.provider)} onClose={() => setEditing(null)} onSaved={accounts.reload} />
      )}
      {viewing && <TrafficDialog account={viewing} onClose={() => setViewing(null)} />}
      {rekeying && providerOf(rekeying) && (
        <CredentialsDialog
          account={rekeying}
          provider={providerOf(rekeying)!}
          onClose={() => setRekeying(null)}
          onSaved={(fresh) => {
            accounts.setData((list) => (list ?? []).map((x) => (x.name === fresh.name ? fresh : x)));
            accounts.reload();
          }}
        />
      )}
      {deleting && (
        <Confirm
          title={`Remove ${deleting.name}?`}
          confirmLabel="Remove account"
          onClose={() => setDeleting(null)}
          onConfirm={async () => {
            await api.deleteAccount(deleting.name);
            toast("ok", `${deleting.name} removed`);
            accounts.reload();
          }}
        >
          TritonDrive forgets this account and its credentials. Nothing stored in the account is deleted.
        </Confirm>
      )}
    </>
  );
}

/** sizeText shows a limit in a field: empty for none. */
function sizeText(n: number) {
  return n > 0 ? formatBytes(n) : "";
}

/** noSize says that an account reports no size of its own. */
function noSize(provider: string) {
  return provider === "gdrive" ? "Google reports no storage limit for this account" : provider === "s3" ? "S3 reports no size" : "This account reports no size";
}

const workspace = "For a Google Workspace account, Google reports the whole organisation's storage: set a size instead.";

/** chosenSize reads a SizeField: 0 for all the account has free. */
function chosenSize(reports: boolean, all: boolean, text: string): number {
  if (reports && all) return 0;
  const n = parseSize(text);
  if (n === null || n <= 0) throw new Error("Enter the most the pool may store here as a size, such as 500 GB.");
  return n;
}

/** SizeField asks how much the pool may store in an account: all it has
 * free, for an account that reports its size, or up to a size. An account
 * that reports none must be given a size (ADR-0014). */
function SizeField({
  reports,
  all,
  onAll,
  size,
  onSize,
  allHelp,
  sizeHelp,
  autoFocus,
}: {
  reports: boolean;
  all: boolean;
  onAll: (all: boolean) => void;
  size: string;
  onSize: (v: string) => void;
  allHelp: ReactNode;
  sizeHelp?: ReactNode;
  autoFocus?: boolean;
}) {
  if (!reports) {
    return <TextField label="Most the pool may store here" value={size} onChange={onSize} placeholder="500 GB" required help={sizeHelp} autoFocus={autoFocus} />;
  }
  const choices = [
    { all: true, title: "All the space the account has free", help: allHelp },
    { all: false, title: "Up to a size", help: "However much the account has, the pool stores no more than this." },
  ];
  return (
    <>
      <fieldset>
        <legend>How much the pool may store here</legend>
        <div className="choices">
          {choices.map((c) => (
            <label key={String(c.all)} className={`choice${all === c.all ? " selected" : ""}`}>
              <input type="radio" name="pool-size" checked={all === c.all} onChange={() => onAll(c.all)} />
              <span style={{ flex: 1, minWidth: 0 }}>
                <span className="choice-title">{c.title}</span>
                <small>{c.help}</small>
              </span>
            </label>
          ))}
        </div>
      </fieldset>
      {!all && <TextField label="Most the pool may store here" value={size} onChange={onSize} placeholder="500 GB" required autoFocus />}
    </>
  );
}

/** LimitsDialog sets what the pool may store in an account, and the
 * provider's daily transfer limits (ADR-0037). */
function LimitsDialog({ account, provider, onClose, onSaved }: { account: Account; provider?: Provider; onClose: () => void; onSaved: () => void }) {
  const reports = account.total > 0;
  const [all, setAll] = useState(account.quota <= 0);
  const [quota, setQuota] = useState(sizeText(account.quota));
  const [up, setUp] = useState(sizeText(account.daily_upload));
  const [down, setDown] = useState(sizeText(account.daily_download));
  const act = useAction();
  const toast = useToast();
  const defaults =
    provider?.daily_upload || provider?.daily_download
      ? `${provider.label} allows ${formatBytes(provider.daily_upload ?? 0)} of uploads and about ${formatBytes(provider.daily_download ?? 0)} of downloads a day.`
      : "Leave them empty if the provider sets none.";
  const reported = `${provider?.label ?? "The provider"} reports ${formatBytes(account.total)}, ${formatBytes(account.free)} free. A little of it, 2% and at least 1 GB, stays free for the owner.`;
  const save = async (e: FormEvent) => {
    e.preventDefault();
    let q: number;
    try {
      q = chosenSize(reports, all, quota);
    } catch (err) {
      act.setError(err instanceof Error ? err.message : String(err));
      return;
    }
    const sizes = [up, down].map(parseSize);
    if (sizes.some((n) => n === null)) {
      act.setError("Enter the daily limits as sizes such as 500 GB, or leave them empty for none.");
      return;
    }
    const [u, d] = sizes as number[];
    if (
      await act.run(async () => {
        await api.updateAccount(account.name, { quota: q, daily_upload: u, daily_download: d });
        toast("ok", `Limits of ${account.name} saved`);
      })
    ) {
      onSaved();
      onClose();
    }
  };
  return (
    <Modal title={`Limits for ${account.name}`} description="What the pool may store here, and how much the provider lets the account move in a day." icon={Gauge} onClose={onClose}>
      <form onSubmit={save}>
        <div className="modal-body">
          <SizeField
            reports={reports}
            all={all}
            onAll={setAll}
            size={quota}
            onSize={setQuota}
            allHelp={account.provider === "gdrive" ? `${reported} ${workspace}` : reported}
            sizeHelp={`${noSize(account.provider)}, so set how much TritonDrive may store in it, for example 500 GB.`}
            autoFocus
          />
          <TextField label="Daily upload limit" value={up} onChange={setUp} placeholder="No limit" help={defaults} />
          <TextField label="Daily download limit" value={down} onChange={setDown} placeholder="No limit" />
          <p className="muted small" style={{ margin: 0 }}>
            Days run midnight to midnight UTC. When the account reaches its upload limit, new data goes to the other accounts until the next day, if there are
            enough of them. Rebalancing stops at 90% of a limit, keeping the rest for your files; automatic rebalancing at 25%.
          </p>
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" loading={act.busy}>
            Save
          </Button>
        </div>
      </form>
    </Modal>
  );
}

/**
 * CredentialsDialog gives an account new credentials for the same storage:
 * an S3 account's new key (ADR-0042). TritonDrive checks them against the
 * account before saving, and the pool uses them at once.
 */
function CredentialsDialog({ account, provider, onClose, onSaved }: { account: Account; provider: Provider; onClose: () => void; onSaved: (a: Account) => void }) {
  const fields = (provider.fields ?? []).filter((f) => f.credential);
  const [values, setValues] = useState<Record<string, string>>(() => {
    const v: Record<string, string> = {};
    for (const f of fields) v[f.key] = f.kind === "secret" ? "" : (account.details?.[f.key] ?? "");
    return v;
  });
  const act = useAction();
  const toast = useToast();
  const what = account.provider === "s3" ? "key" : "credentials";
  const save = async (e: FormEvent) => {
    e.preventDefault();
    const out: { account?: Account } = {};
    if (await act.run(async () => (out.account = await api.changeCredentials(account.name, values))) && out.account) {
      toast("ok", `New ${what} for ${account.name} saved`);
      onSaved(out.account);
      onClose();
    }
  };
  return (
    <Modal
      title={account.provider === "s3" ? `New key for ${account.name}` : `New credentials for ${account.name}`}
      description={`For the same storage, ${account.domain}. TritonDrive checks them before saving${account.in_pool ? ", and the pool uses them at once" : ""}.`}
      icon={KeyRound}
      onClose={onClose}
    >
      <form onSubmit={save}>
        <div className="modal-body">
          {fields.map((f, i) => (
            <TextField
              key={f.key}
              label={f.label}
              type={f.kind === "secret" ? "password" : "text"}
              value={values[f.key] ?? ""}
              onChange={(v) => setValues((s) => ({ ...s, [f.key]: v }))}
              help={f.help}
              required
              autoComplete="off"
              autoFocus={i === 0}
            />
          ))}
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" loading={act.busy}>
            Save
          </Button>
        </div>
      </form>
    </Modal>
  );
}

/** AddAccount picks a provider, then fills in its settings or signs in. */
export function AddAccount({ providers, onClose, onAdded }: { providers: Provider[]; onClose: () => void; onAdded: (name: string) => void }) {
  const [provider, setProvider] = useState<Provider | null>(null);
  const [name, setName] = useState("");
  const [settings, setSettings] = useState<Record<string, string>>({});
  const [all, setAll] = useState(true);
  const [quota, setQuota] = useState("");
  const [probe, setProbe] = useState<Probe | null>(null);
  const act = useAction();

  if (!provider) {
    return (
      <Modal title="Add a cloud account" description="Choose where the storage lives. You can add as many accounts as you like." icon={Plus} onClose={onClose}>
        <div className="modal-body choices" style={{ paddingBottom: 20 }}>
          {providers.map((p) => (
            <button key={p.id} className="choice" onClick={() => setProvider(p)}>
              <div className="tile-icon neutral">
                <ProviderIcon provider={p.id} />
              </div>
              <span style={{ flex: 1 }}>
                <span className="choice-title">{p.label}</span>
                <small>{p.description}</small>
              </span>
              <ChevronRight size={18} className="faint" style={{ alignSelf: "center" }} aria-hidden />
            </button>
          ))}
        </div>
      </Modal>
    );
  }

  const set = (k: string, v: string) => {
    setSettings((s) => ({ ...s, [k]: v }));
    setProbe(null);
  };
  const values = () => {
    const out: Record<string, string> = {};
    for (const [k, v] of Object.entries(settings)) if (v !== "" && v !== "false") out[k] = v;
    return out;
  };
  const limit = () => chosenSize(provider.reports_size, all, quota);
  const allHelp =
    provider.id === "gdrive"
      ? `As much as Google reports free, less 2% (at least 1 GB) kept for the owner. If Google reports no limit, you'll be asked for a size. ${workspace}`
      : provider.id === "onedrive"
        ? "As much as Microsoft reports free, less 2% (at least 1 GB) kept for the owner. The account's Outlook.com mail uses the same space."
        : "As much as the account reports free, less 2% (at least 1 GB) kept for the owner.";
  const who = provider.id === "onedrive" ? "Microsoft" : "Google";
  const test = () => act.run(async () => setProbe(await api.testAccount(provider.id, values())));
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (provider.oauth) {
      await act.run(async () => {
        const { url } = provider.id === "onedrive" ? await api.startMicrosoft(name.trim(), limit()) : await api.startGoogle(name.trim(), limit());
        window.location.assign(url);
      });
      return;
    }
    if (await act.run(() => api.addAccount(name.trim(), provider.id, values(), limit()))) onAdded(name.trim());
  };

  return (
    <Modal title={`Add ${provider.label}`} description={provider.description} icon={providerIcon(provider.id)} onClose={onClose}>
      <form onSubmit={submit}>
        <div className="modal-body">
          <TextField label="Account name" value={name} onChange={setName} required autoFocus placeholder={provider.id === "onedrive" ? "onedrive-alex" : "gdrive-alex"} help="A short name for this account. It can't be changed later." />
          {(provider.fields ?? []).map((f) =>
            f.kind === "bool" ? (
              <Checkbox key={f.key} label={f.label} help={f.help} checked={settings[f.key] === "true"} onChange={(v) => set(f.key, v ? "true" : "false")} />
            ) : (
              <TextField
                key={f.key}
                label={f.label}
                type={f.kind === "secret" ? "password" : "text"}
                value={settings[f.key] ?? ""}
                onChange={(v) => set(f.key, v)}
                placeholder={f.placeholder}
                help={f.help}
                required={f.required}
                autoComplete="off"
              />
            ),
          )}
          <SizeField
            reports={provider.reports_size}
            all={all}
            onAll={setAll}
            size={quota}
            onSize={setQuota}
            allHelp={allHelp}
            sizeHelp={`${provider.label} reports no size, so set how much TritonDrive may store in the account, for example 500 GB.`}
          />
          {provider.oauth && <Alert>You'll be sent to {who} to sign in and allow access, then brought back here.</Alert>}
          {probe && (
            <Alert tone="ok" title="Connected.">
              {probe.total > 0 ? `${formatBytes(probe.free)} free of ${formatBytes(probe.total)}.` : "It reports no size, so the pool needs one."}
              {probe.pools && probe.pools.length > 0 && " It already holds a TritonDrive pool, which you can import from the Storage pool page."}
            </Alert>
          )}
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" variant="ghost" className="left" onClick={() => setProvider(null)}>
            Back
          </Button>
          {!provider.oauth && (
            <Button type="button" icon={Plug} onClick={test} disabled={act.busy}>
              Test connection
            </Button>
          )}
          <Button variant="primary" loading={act.busy}>
            {provider.oauth ? `Sign in with ${who}` : "Add account"}
          </Button>
        </div>
      </form>
    </Modal>
  );
}
