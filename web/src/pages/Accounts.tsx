import { type FormEvent, useState } from "react";
import { ChartColumn, ChevronRight, Cloud, Gauge, Plug, Plus, RefreshCw, Trash2 } from "lucide-react";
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
import { formatAgo, formatBytes, formatFree, parseSize } from "../format";
import { AccountSpeed, usePerformance } from "../speed";
import { TodayLine, restText } from "./Space";
import { TrafficDialog } from "./Traffic";

function stateBadge(a: Account) {
  if (!a.in_pool) return <Badge>Not in pool</Badge>;
  if (!a.healthy) return <Badge tone="bad" dot>Unreachable</Badge>;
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
  const [error, setError] = useState<string | null>(null);
  const toast = useToast();
  const added = query.get("added");
  const failed = query.get("error");
  const label = (id: string) => providers.data?.find((p) => p.id === id)?.label ?? id;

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
          Google Drive accounts, S3-compatible buckets, or local folders. Then combine them into a storage pool.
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
              </div>
              <div className="facts">
                <div>
                  <div className="fact-label">Pool data</div>
                  <div className="fact-value">{a.in_pool ? formatBytes(a.stored) : "—"}</div>
                </div>
                <div>
                  <div className="fact-label">Storage limit</div>
                  <div className="fact-value">{a.quota > 0 ? formatBytes(a.quota) : "None"}</div>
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

/** LimitsDialog sets what the pool may store in an account, and the
 * provider's daily transfer limits (ADR-0037). */
function LimitsDialog({ account, provider, onClose, onSaved }: { account: Account; provider?: Provider; onClose: () => void; onSaved: () => void }) {
  const [quota, setQuota] = useState(sizeText(account.quota));
  const [up, setUp] = useState(sizeText(account.daily_upload));
  const [down, setDown] = useState(sizeText(account.daily_download));
  const act = useAction();
  const toast = useToast();
  const defaults =
    provider?.daily_upload || provider?.daily_download
      ? `${provider.label} allows ${formatBytes(provider.daily_upload ?? 0)} of uploads and about ${formatBytes(provider.daily_download ?? 0)} of downloads a day.`
      : "Leave them empty if the provider sets none.";
  const save = async (e: FormEvent) => {
    e.preventDefault();
    const sizes = [quota, up, down].map(parseSize);
    if (sizes.some((n) => n === null)) {
      act.setError("Enter sizes such as 500 GB, or leave a field empty for no limit.");
      return;
    }
    const [q, u, d] = sizes as number[];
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
          <TextField label="Most the pool may store here" value={quota} onChange={setQuota} placeholder="No limit" help="For example 500 GB. Leave it empty to use all the free space." autoFocus />
          <TextField label="Daily upload limit" value={up} onChange={setUp} placeholder="No limit" help={defaults} />
          <TextField label="Daily download limit" value={down} onChange={setDown} placeholder="No limit" />
          <p className="muted small" style={{ margin: 0 }}>
            Days run midnight to midnight UTC. When the account reaches its upload limit, new data goes to the other accounts until the next day. Rebalancing
            stops at 90% of a limit, keeping the rest for your files; automatic rebalancing at 25%.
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

/** AddAccount picks a provider, then fills in its settings or signs in. */
export function AddAccount({ providers, onClose, onAdded }: { providers: Provider[]; onClose: () => void; onAdded: (name: string) => void }) {
  const [provider, setProvider] = useState<Provider | null>(null);
  const [name, setName] = useState("");
  const [settings, setSettings] = useState<Record<string, string>>({});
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
  const limit = () => {
    const q = parseSize(quota);
    if (q === null) throw new Error("Enter the limit as a size such as 500 GB, or leave it empty.");
    return q;
  };
  const test = () => act.run(async () => setProbe(await api.testAccount(provider.id, values())));
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (provider.oauth) {
      await act.run(async () => {
        const { url } = await api.startGoogle(name.trim(), limit());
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
          <TextField label="Account name" value={name} onChange={setName} required autoFocus placeholder="gdrive-alex" help="A short name for this account. It can't be changed later." />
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
          <TextField label="Most the pool may store here" value={quota} onChange={setQuota} placeholder="No limit" help="Optional, for example 200 GB." />
          {provider.oauth && <Alert>You'll be sent to Google to sign in and allow access, then brought back here.</Alert>}
          {probe && (
            <Alert tone="ok" title="Connected.">
              {probe.total > 0 ? `${formatBytes(probe.free)} free of ${formatBytes(probe.total)}.` : `${formatFree(-1)}: the provider reports no capacity limit.`}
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
            {provider.oauth ? "Sign in with Google" : "Add account"}
          </Button>
        </div>
      </form>
    </Modal>
  );
}
