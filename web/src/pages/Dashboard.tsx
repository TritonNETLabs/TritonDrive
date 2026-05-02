import { api } from "../api";
import { ErrorBanner, Health, PageHeader, Usage, useLoad } from "../components";
import { formatBytes, formatFree, formatTime } from "../format";

/** Dashboard is the overview, with a getting-started checklist until the
 * NAS is fully set up. */
export function Dashboard() {
  const { data, error } = useLoad(async () => {
    const [accounts, pool, volumes, shares] = await Promise.all([api.accounts(), api.pool(), api.volumes(), api.shares()]);
    return { accounts, pool, volumes, shares };
  });
  if (!data) {
    return (
      <>
        <PageHeader title="Overview" />
        <ErrorBanner error={error} />
      </>
    );
  }
  const { accounts, pool, volumes, shares } = data;
  const steps = [
    { done: accounts.length > 0, label: "Register your cloud storage accounts", hint: "Google Drive, S3-compatible buckets or local folders.", href: "#/accounts" },
    { done: pool.exists, label: "Create the storage pool", hint: "Combine the accounts into one pool with redundancy.", href: "#/pool" },
    { done: volumes.length > 0, label: "Create a volume", hint: "Choose how many account failures it should survive.", href: "#/volumes" },
    { done: shares.length > 0, label: "Share a folder", hint: "Map it as a network drive over WebDAV, or use SFTP.", href: "#/shares" },
  ];
  const remaining = steps.filter((s) => !s.done).length;
  const capacity = accounts.filter((a) => a.in_pool).reduce((n, a) => n + Math.max(0, a.total), 0);
  const free = accounts.filter((a) => a.in_pool && a.free >= 0).reduce((n, a) => n + a.free, 0);
  const used = volumes.reduce((n, v) => n + v.used, 0);

  return (
    <>
      <PageHeader title="Overview" subtitle={pool.exists ? `Pool “${pool.name}”` : "Let's set up your NAS."} />
      <ErrorBanner error={error} />
      {remaining > 0 && (
        <section className="card">
          <h2>Getting started</h2>
          <ol className="steps">
            {steps.map((s) => (
              <li key={s.label} className={s.done ? "done" : ""}>
                <a href={s.href}>{s.label}</a>
                <small className="muted">{s.hint}</small>
              </li>
            ))}
          </ol>
        </section>
      )}
      <div className="tiles">
        <div className="tile">
          <small className="muted">Pool health</small>
          {pool.exists ? <Health health={pool.health} /> : <span className="muted">No pool</span>}
          {pool.degraded_blocks > 0 && <small>{pool.degraded_blocks} blocks being repaired</small>}
        </div>
        <div className="tile">
          <small className="muted">Accounts</small>
          <strong>{accounts.length}</strong>
          <small>{accounts.filter((a) => a.in_pool).length} in the pool</small>
        </div>
        <div className="tile">
          <small className="muted">Files stored</small>
          <strong>{formatBytes(used)}</strong>
          <small>
            {volumes.length} volume{volumes.length === 1 ? "" : "s"}
          </small>
        </div>
        <div className="tile">
          <small className="muted">Free in pool accounts</small>
          <strong>{capacity > 0 ? formatBytes(free) : formatFree(-1)}</strong>
          <small>Last snapshot: {formatTime(pool.last_snapshot)}</small>
        </div>
      </div>
      {volumes.length > 0 && (
        <section className="card">
          <h2>Volumes</h2>
          <table>
            <tbody>
              {volumes.map((v) => (
                <tr key={v.name}>
                  <td>
                    <a href={`#/files/${encodeURIComponent(v.name)}`}>{v.name}</a>
                  </td>
                  <td className="muted">{v.profile}</td>
                  <td className="grow">
                    <Usage used={v.used} total={v.quota > 0 ? v.quota : v.free >= 0 ? v.used + v.free : 0} />
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </section>
      )}
    </>
  );
}
