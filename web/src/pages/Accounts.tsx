import { type FormEvent, useState } from "react";
import { api, type Account, type Probe, type Provider } from "../api";
import { Checkbox, Confirm, Empty, ErrorBanner, Modal, Notice, PageHeader, TextField, Usage, useAction, useLoad } from "../components";
import { formatBytes, formatFree, formatTime, parseSize } from "../format";

/** Accounts registers cloud storage accounts and shows their space. */
export function Accounts({ query }: { query: URLSearchParams }) {
  const accounts = useLoad(() => api.accounts());
  const providers = useLoad(() => api.providers());
  const [adding, setAdding] = useState(false);
  const [deleting, setDeleting] = useState<Account | null>(null);
  const [editing, setEditing] = useState<Account | null>(null);
  const act = useAction();
  const added = query.get("added");
  const failed = query.get("error");

  const refresh = (a: Account) =>
    act.run(async () => {
      const fresh = await api.refreshAccount(a.name);
      accounts.setData((list) => (list ?? []).map((x) => (x.name === a.name ? fresh : x)));
    });

  return (
    <>
      <PageHeader
        title="Cloud accounts"
        subtitle="The storage your NAS is built from. Each account is a separate failure domain: redundancy spreads copies across them."
        actions={
          <button className="primary" onClick={() => setAdding(true)}>
            Add account
          </button>
        }
      />
      {added && <Notice kind="ok">Account “{added}” was added.</Notice>}
      <ErrorBanner error={failed ?? accounts.error ?? act.error} />
      {accounts.data && accounts.data.length === 0 && (
        <Empty>
          No accounts yet. Add Google Drive accounts, S3-compatible buckets or local folders, then create a storage pool from them.
        </Empty>
      )}
      {accounts.data && accounts.data.length > 0 && (
        <div className="list">
          {accounts.data.map((a) => (
            <div key={a.name} className="card row">
              <div className="grow">
                <div className="title">
                  <strong>{a.name}</strong>
                  <span className="pill neutral">{providers.data?.find((p) => p.id === a.provider)?.label ?? a.provider}</span>
                  {a.in_pool && <span className={`pill ${a.draining ? "degraded" : "healthy"}`}>{a.draining ? "Draining" : "In pool"}</span>}
                  {a.in_pool && !a.healthy && <span className="pill attention">Unreachable</span>}
                </div>
                <small className="muted">{a.domain}</small>
                <Usage used={a.used} total={a.total} />
                <div className="facts">
                  <span>Free: {formatFree(a.free)}</span>
                  {a.quota > 0 && <span>Pool limit: {formatBytes(a.quota)}</span>}
                  {a.in_pool && <span>Pool data here: {formatBytes(a.stored)}</span>}
                  <span>Checked: {formatTime(a.checked)}</span>
                </div>
                {a.error && <small className="error-text">Last check failed: {a.error}</small>}
              </div>
              <div className="actions">
                <button onClick={() => refresh(a)} disabled={act.busy}>
                  Refresh
                </button>
                <button onClick={() => setEditing(a)}>Limit</button>
                {!a.in_pool && (
                  <button className="danger" onClick={() => setDeleting(a)}>
                    Remove
                  </button>
                )}
              </div>
            </div>
          ))}
        </div>
      )}
      {adding && providers.data && (
        <AddAccount
          providers={providers.data}
          onClose={() => setAdding(false)}
          onAdded={() => {
            setAdding(false);
            accounts.reload();
          }}
        />
      )}
      {editing && <QuotaDialog account={editing} onClose={() => setEditing(null)} onSaved={accounts.reload} />}
      {deleting && (
        <Confirm
          title={`Remove ${deleting.name}?`}
          confirmLabel="Remove account"
          onClose={() => setDeleting(null)}
          onConfirm={async () => {
            await api.deleteAccount(deleting.name);
            accounts.reload();
          }}
        >
          TritonDrive forgets this account and its credentials. Nothing stored in the account is deleted.
        </Confirm>
      )}
    </>
  );
}

function QuotaDialog({ account, onClose, onSaved }: { account: Account; onClose: () => void; onSaved: () => void }) {
  const [text, setText] = useState(account.quota > 0 ? formatBytes(account.quota) : "");
  const act = useAction();
  const save = async (e: FormEvent) => {
    e.preventDefault();
    const quota = parseSize(text);
    if (quota === null) {
      act.setError("Enter a size such as 500 GB, or leave it empty for no limit.");
      return;
    }
    if (await act.run(() => api.setAccountQuota(account.name, quota))) {
      onSaved();
      onClose();
    }
  };
  return (
    <Modal title={`Limit for ${account.name}`} onClose={onClose}>
      <form onSubmit={save}>
        <div className="modal-body">
          <TextField label="Most the pool may store here" value={text} onChange={setText} placeholder="No limit" help="For example 500 GB. Leave empty to use all the free space." />
        </div>
        <ErrorBanner error={act.error} />
        <div className="modal-foot">
          <button type="button" onClick={onClose}>
            Cancel
          </button>
          <button className="primary" disabled={act.busy}>
            Save
          </button>
        </div>
      </form>
    </Modal>
  );
}

/** AddAccount picks a provider, then fills in its settings or signs in. */
export function AddAccount({ providers, onClose, onAdded }: { providers: Provider[]; onClose: () => void; onAdded: () => void }) {
  const [provider, setProvider] = useState<Provider | null>(null);
  const [name, setName] = useState("");
  const [settings, setSettings] = useState<Record<string, string>>({});
  const [quota, setQuota] = useState("");
  const [probe, setProbe] = useState<Probe | null>(null);
  const act = useAction();

  if (!provider) {
    return (
      <Modal title="Add a cloud account" onClose={onClose}>
        <div className="modal-body choices">
          {providers.map((p) => (
            <button key={p.id} className="choice" onClick={() => setProvider(p)}>
              <strong>{p.label}</strong>
              <small className="muted">{p.description}</small>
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
    if (await act.run(() => api.addAccount(name.trim(), provider.id, values(), limit()))) onAdded();
  };

  return (
    <Modal title={`Add ${provider.label}`} onClose={onClose}>
      <form onSubmit={submit}>
        <div className="modal-body">
          <p className="muted">{provider.description}</p>
          <TextField label="Account name" value={name} onChange={setName} required autoFocus placeholder="e.g. gdrive-alex" help="A short name for this account. It cannot be changed later." />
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
          {provider.oauth && <Notice>You will be sent to Google to sign in and allow access, then brought back here.</Notice>}
          {probe && (
            <Notice kind="ok">
              Connected.{" "}
              {probe.total > 0 ? `${formatBytes(probe.free)} free of ${formatBytes(probe.total)}.` : "The provider reports no capacity limit."}
              {probe.pools && probe.pools.length > 0 && ` It already holds a TritonDrive pool, which you can import from the Storage pool page.`}
            </Notice>
          )}
        </div>
        <ErrorBanner error={act.error} />
        <div className="modal-foot">
          <button type="button" onClick={() => setProvider(null)}>
            Back
          </button>
          {!provider.oauth && (
            <button type="button" onClick={test} disabled={act.busy}>
              Test connection
            </button>
          )}
          <button className="primary" disabled={act.busy}>
            {act.busy ? "Working…" : provider.oauth ? "Sign in with Google" : "Add account"}
          </button>
        </div>
      </form>
    </Modal>
  );
}
