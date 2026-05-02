import { type FormEvent, useEffect, useState } from "react";
import { api, type Account, type FoundPool, type ImportReport } from "../api";
import { Checkbox, Confirm, Empty, ErrorBanner, Health, Notice, PageHeader, TextField, Usage, useAction, useLoad } from "../components";
import { formatBytes, formatFree, formatTime } from "../format";

/** Pool creates, imports and runs the storage pool. */
export function Pool({ onChange }: { onChange: () => void }) {
  const pool = useLoad(() => api.pool());
  const accounts = useLoad(() => api.accounts());
  const profiles = useLoad(() => api.profiles());
  const act = useAction();
  const [removing, setRemoving] = useState<Account | null>(null);

  const reload = () => {
    pool.reload();
    accounts.reload();
    profiles.reload();
  };
  // While background jobs run, keep the page fresh.
  const running = pool.data?.jobs?.some((j) => j.running);
  useEffect(() => {
    if (!running) return;
    const t = setInterval(() => {
      pool.reload();
      accounts.reload();
    }, 3000);
    return () => clearInterval(t);
  }, [running]);

  if (!pool.data || !accounts.data) {
    return (
      <>
        <PageHeader title="Storage pool" />
        <ErrorBanner error={pool.error ?? accounts.error} />
      </>
    );
  }
  if (!pool.data.exists) {
    return (
      <NoPool
        accounts={accounts.data}
        onCreated={() => {
          reload();
          onChange();
        }}
      />
    );
  }
  const p = pool.data;
  const outside = accounts.data.filter((a) => !a.in_pool);
  const run = (fn: () => Promise<unknown>) => act.run(fn).then(reload);
  return (
    <>
      <PageHeader
        title={`Storage pool “${p.name}”`}
        subtitle={<>Created {formatTime(p.created)} · ID {p.id}</>}
        actions={
          <>
            <button onClick={() => run(api.snapshot)} disabled={act.busy}>
              Snapshot now
            </button>
            <button onClick={() => run(() => api.scrub(false))} disabled={act.busy}>
              Check
            </button>
            <button onClick={() => run(() => api.scrub(true))} disabled={act.busy}>
              Deep check
            </button>
          </>
        }
      />
      <ErrorBanner error={act.error ?? pool.error} />
      <div className="tiles">
        <div className="tile">
          <small className="muted">Health</small>
          <Health health={p.health} />
          {p.degraded_blocks > 0 && <small>{p.degraded_blocks} blocks missing a copy; {p.repair_queue} queued for repair</small>}
        </div>
        <div className="tile">
          <small className="muted">Data</small>
          <strong>{formatBytes(p.logical_bytes)}</strong>
          <small>
            {formatBytes(p.stored_bytes)} stored with redundancy · {p.blocks} blocks
          </small>
        </div>
        <div className="tile">
          <small className="muted">Last check</small>
          <strong>{formatTime(p.last_light_scrub)}</strong>
          <small>Deep: {formatTime(p.last_deep_scrub)}</small>
        </div>
        <div className="tile">
          <small className="muted">Metadata snapshot</small>
          <strong>{formatTime(p.last_snapshot)}</strong>
          <small>Lets the pool be imported on another machine.</small>
        </div>
      </div>
      {p.jobs && p.jobs.length > 0 && (
        <section className="card">
          <h2>Background work</h2>
          <ul className="plain">
            {p.jobs.map((j) => (
              <li key={j.name + j.started}>
                <strong>{j.name.replace(":", " ")}</strong> — {j.running ? "running…" : j.error ? `failed: ${j.error}` : `finished ${formatTime(j.finished)}`}
              </li>
            ))}
          </ul>
        </section>
      )}
      <section className="card">
        <h2>Accounts in the pool</h2>
        <table>
          <thead>
            <tr>
              <th>Account</th>
              <th>Space</th>
              <th>Pool data</th>
              <th>State</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {(p.accounts ?? []).map((a) => (
              <tr key={a.name}>
                <td>
                  <strong>{a.name}</strong>
                  <br />
                  <small className="muted">{a.domain}</small>
                </td>
                <td className="grow">
                  <Usage used={a.used} total={a.total} />
                </td>
                <td>
                  {formatBytes(a.stored)}
                  <br />
                  <small className="muted">{a.shards} shards</small>
                </td>
                <td>{a.draining ? <span className="pill degraded">{a.shards > 0 ? "Draining…" : "Drained"}</span> : a.healthy ? <span className="pill healthy">OK</span> : <span className="pill attention">Unreachable</span>}</td>
                <td className="actions">
                  {!a.draining && (
                    <button onClick={() => run(() => api.drain(a.name, true))} disabled={act.busy} title="Move this account's data to the others so it can be removed">
                      Drain
                    </button>
                  )}
                  {a.draining && (
                    <>
                      <button onClick={() => run(() => api.drain(a.name, false))} disabled={act.busy}>
                        Stop draining
                      </button>
                      <button className="danger" disabled={a.shards > 0} onClick={() => setRemoving(a)}>
                        Remove
                      </button>
                    </>
                  )}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
        {outside.length > 0 && (
          <div className="add-row">
            <span className="muted">Add to the pool:</span>
            {outside.map((a) => (
              <button key={a.name} onClick={() => run(() => api.addToPool(a.name))} disabled={act.busy}>
                + {a.name}
              </button>
            ))}
          </div>
        )}
      </section>
      <section className="card">
        <h2>Redundancy profiles</h2>
        <p className="muted">Each volume chooses one. Profiles that need more accounts than the pool has become available as you add accounts.</p>
        <table>
          <thead>
            <tr>
              <th>Profile</th>
              <th>Survives losing</th>
              <th>Space used per GB</th>
              <th>Room for data</th>
            </tr>
          </thead>
          <tbody>
            {(profiles.data ?? []).map((pr) => (
              <tr key={pr.name} className={pr.available ? "" : "disabled"}>
                <td>
                  <strong>{pr.label}</strong> <small className="muted">({pr.name})</small>
                  <br />
                  <small className="muted">{pr.description}</small>
                </td>
                <td>
                  {pr.survives} account{pr.survives === 1 ? "" : "s"}
                </td>
                <td>{pr.overhead.toFixed(1)} GB</td>
                <td>{pr.available ? formatFree(pr.free_data) : `needs ${pr.needs} accounts`}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </section>
      {removing && (
        <Confirm
          title={`Remove ${removing.name} from the pool?`}
          confirmLabel="Remove from pool"
          onClose={() => setRemoving(null)}
          onConfirm={async () => {
            await api.removeFromPool(removing.name);
            reload();
          }}
        >
          The account holds no pool data any more. It stays registered and can be added back later.
        </Confirm>
      )}
    </>
  );
}

function NoPool({ accounts, onCreated }: { accounts: Account[]; onCreated: () => void }) {
  const [name, setName] = useState("home");
  const [chosen, setChosen] = useState<string[]>(() => accounts.map((a) => a.name));
  const [found, setFound] = useState<FoundPool[] | null>(null);
  const [report, setReport] = useState<ImportReport | null>(null);
  const act = useAction();
  const toggle = (n: string, on: boolean) => setChosen((c) => (on ? [...c, n] : c.filter((x) => x !== n)));

  if (accounts.length === 0) {
    return (
      <>
        <PageHeader title="Storage pool" />
        <Empty>
          A pool is built from cloud accounts. <a href="#/accounts">Add your accounts</a> first.
        </Empty>
      </>
    );
  }
  const create = async (e: FormEvent) => {
    e.preventDefault();
    if (await act.run(() => api.createPool(name.trim(), chosen))) onCreated();
  };
  const redundancy =
    chosen.length >= 6 ? "up to double parity (survives two account losses)" : chosen.length >= 3 ? "mirroring or parity (survives one account loss, or two with a triple mirror)" : chosen.length === 2 ? "mirroring (survives one account loss)" : "no redundancy until you add more accounts";

  return (
    <>
      <PageHeader title="Storage pool" subtitle="Combine your accounts into one pool. Volumes live on the pool." />
      {report && (
        <Notice kind="ok">
          Imported pool “{report.name}”: {report.volumes} volumes, {report.shares} shares and {report.users} users restored.
          <button onClick={onCreated}>Continue</button>
        </Notice>
      )}
      <ErrorBanner error={act.error} />
      <section className="card">
        <h2>Create a new pool</h2>
        <form onSubmit={create}>
          <TextField label="Pool name" value={name} onChange={setName} required />
          <fieldset>
            <legend>Accounts</legend>
            {accounts.map((a) => (
              <Checkbox key={a.name} checked={chosen.includes(a.name)} onChange={(v) => toggle(a.name, v)} label={<strong>{a.name}</strong>} help={`${a.domain} · ${formatFree(a.free)} free`} />
            ))}
          </fieldset>
          <p className="muted">
            With {chosen.length} account{chosen.length === 1 ? "" : "s"} volumes can use {redundancy}.
          </p>
          <button className="primary" disabled={act.busy || chosen.length === 0}>
            {act.busy ? "Creating…" : "Create pool"}
          </button>
        </form>
      </section>
      <section className="card">
        <h2>Import an existing pool</h2>
        <p className="muted">
          Moving to a new machine? Register the pool's accounts here under the same names, then import it. Volumes, files, shares and share users come back from the pool's latest metadata snapshot. The machine needs the pool's recovery key.
        </p>
        <div className="actions">
          <button onClick={() => act.run(async () => setFound(await api.scanPools(chosen)))} disabled={act.busy || chosen.length === 0}>
            Look for pools in the selected accounts
          </button>
        </div>
        {found && found.length === 0 && <p className="muted">No TritonDrive pool was found in those accounts.</p>}
        {found?.map((f) => (
          <div key={f.id} className="card row inset">
            <div className="grow">
              <strong>{f.name}</strong> <small className="muted">{f.id}</small>
              <br />
              <small className="muted">
                Last snapshot {formatTime(f.last_snapshot)} · accounts {(f.accounts ?? []).join(", ")}
              </small>
            </div>
            <button className="primary" disabled={act.busy} onClick={() => act.run(async () => setReport(await api.importPool(f.id, chosen)))}>
              Import
            </button>
          </div>
        ))}
      </section>
    </>
  );
}
