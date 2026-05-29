import { ArrowRight, Check, Clock, Cloud, Database, HardDrive, Layers, Share2, ShieldAlert, ShieldCheck, Wrench } from "lucide-react";
import { api } from "../api";
import { Card, CapacityMeter, ErrorBanner, Health, LinkButton, Loading, PageHeader, ProviderIcon, Stat, UsageMeter, healthToneOf, useLoad } from "../components";
import { agoInSentence, formatAgo, formatBytes, formatFree, poolFree } from "../format";
import { PoolSpeed, usePerformance } from "../speed";

/** Dashboard is the overview, with a getting-started checklist until the
 * NAS is fully set up. */
export function Dashboard() {
  const { data, error } = useLoad(async () => {
    const [accounts, pool, volumes, shares] = await Promise.all([api.accounts(), api.pool(), api.volumes(), api.shares()]);
    return { accounts, pool, volumes, shares };
  });
  const perf = usePerformance();
  if (!data) {
    return (
      <>
        <PageHeader title="Overview" />
        <ErrorBanner error={error} />
        {!error && <Loading />}
      </>
    );
  }
  const { accounts, pool, volumes, shares } = data;
  const steps = [
    { done: accounts.length > 0, title: "Register your cloud storage accounts", hint: "Google Drive, S3-compatible buckets, or local folders.", href: "#/accounts", cta: "Add accounts" },
    { done: pool.exists, title: "Create the storage pool", hint: "Combine the accounts into one pool with redundancy.", href: "#/pool", cta: "Create pool" },
    { done: volumes.length > 0, title: "Create a volume", hint: "Choose how many account failures it should survive.", href: "#/volumes", cta: "Create volume" },
    { done: shares.length > 0, title: "Share a folder", hint: "Map it as a network drive over WebDAV, or use SFTP.", href: "#/shares", cta: "Create share" },
  ];
  const done = steps.filter((s) => s.done).length;
  const next = steps.find((s) => !s.done);
  const members = accounts.filter((a) => a.in_pool);
  const free = members.map(poolFree).filter((f) => f >= 0).reduce((n, f) => n + f, 0);
  const knownFree = members.some((a) => poolFree(a) >= 0);
  const used = volumes.reduce((n, v) => n + v.used, 0);
  const tone = healthToneOf(pool.health);

  return (
    <>
      <PageHeader
        title="Overview"
        subtitle={
          pool.exists
            ? `Pool “${pool.name}” · ${members.length} account${members.length === 1 ? "" : "s"} · ${volumes.length} volume${volumes.length === 1 ? "" : "s"}`
            : "Let's set up your NAS."
        }
        actions={volumes.length > 0 && <LinkButton href={`#/files/${encodeURIComponent(volumes[0].name)}`} icon={Database}>Browse files</LinkButton>}
      />
      <ErrorBanner error={error} />

      {next && (
        <Card
          title="Getting started"
          subtitle={`${done} of ${steps.length} steps done`}
          actions={<LinkButton href={next.href} variant="primary" size="sm" icon={ArrowRight}>{next.cta}</LinkButton>}
        >
          <div className="progress" style={{ borderRadius: 0 }}>
            <span style={{ width: `${(done / steps.length) * 100}%` }} />
          </div>
          <ol className="steps">
            {steps.map((s, i) => (
              <li key={s.title} className={s.done ? "done" : ""}>
                <span className="step-num">{s.done ? <Check size={14} aria-label="Done" /> : i + 1}</span>
                <div style={{ flex: 1, minWidth: 0 }}>
                  <a className="step-title" href={s.href} style={{ color: "inherit" }}>
                    {s.title}
                  </a>
                  <div className="muted small">{s.hint}</div>
                </div>
              </li>
            ))}
          </ol>
        </Card>
      )}

      {pool.exists && (
        <div className="card banner" style={{ marginTop: next ? 16 : 0 }}>
          <div className={`tile-icon ${tone}`}>{tone === "ok" ? <ShieldCheck size={18} aria-hidden /> : tone === "warn" ? <Wrench size={18} aria-hidden /> : <ShieldAlert size={18} aria-hidden />}</div>
          <div className="grow">
            <div className="banner-title">
              {tone === "ok"
                ? "Every block has its full redundancy"
                : tone === "warn"
                  ? `${pool.degraded_blocks} blocks are missing a copy and being repaired`
                  : "An account in the pool is unreachable or full"}
            </div>
            <div className="muted small">
              Last check {agoInSentence(pool.last_light_scrub)} · last metadata snapshot {agoInSentence(pool.last_snapshot)}
            </div>
          </div>
          <Health health={pool.health} />
        </div>
      )}

      <div className="stats" style={{ marginTop: pool.exists || next ? 16 : 0 }}>
        <Stat icon={Database} label="Files stored" value={formatBytes(used)} hint={`in ${volumes.length} volume${volumes.length === 1 ? "" : "s"}`} />
        <Stat icon={HardDrive} label="Free in the pool" value={knownFree ? formatBytes(free) : formatFree(-1)} hint={`raw, before redundancy · ${members.length} account${members.length === 1 ? "" : "s"}`} />
        <Stat icon={Cloud} label="Cloud accounts" value={accounts.length} hint={`${members.length} in the pool`} tone="neutral" />
        <Stat icon={Clock} label="Last snapshot" value={formatAgo(pool.last_snapshot)} hint="keeps the pool importable" tone="neutral" />
      </div>

      {pool.exists && perf.data && (
        <div style={{ marginBottom: 16 }}>
          <PoolSpeed
            perf={perf.data}
            accounts={perf.data.accounts.filter((a) => a.in_pool)}
            action={<LinkButton href="#/accounts" variant="ghost" size="sm">Test accounts</LinkButton>}
          />
        </div>
      )}

      {(members.length > 0 || volumes.length > 0) && (
        <div className="grid-2">
          <Card title="Capacity by account" subtitle="What the pool stores in each account, other use, and free space." actions={<LinkButton href="#/accounts" variant="ghost" size="sm">All accounts</LinkButton>}>
            <div className="card-body stack" style={{ gap: 14 }}>
              {members.length === 0 && <p className="muted">No accounts in the pool yet.</p>}
              {members.map((a) => (
                <div key={a.name}>
                  <div className="spread small" style={{ marginBottom: 6 }}>
                    <span className="row" style={{ gap: 8 }}>
                      <ProviderIcon provider={a.provider} size={15} />
                      <span style={{ fontWeight: 550 }}>{a.name}</span>
                    </span>
                    <span className="muted">{a.total > 0 ? `${formatBytes(a.free)} free of ${formatBytes(a.total)}` : "no limit reported"}</span>
                  </div>
                  <CapacityMeter total={a.total} used={a.used} pool={a.stored} thin />
                </div>
              ))}
              {members.length > 0 && (
                <div className="legend">
                  <span>
                    <i style={{ background: "var(--meter-pool)" }} />
                    Pool data
                  </span>
                  <span>
                    <i style={{ background: "var(--meter-other)" }} />
                    Other files
                  </span>
                  <span>
                    <i style={{ background: "var(--meter-track)", boxShadow: "inset 0 0 0 1px var(--border)" }} />
                    Free
                  </span>
                </div>
              )}
            </div>
          </Card>
          <Card title="Volumes" actions={<LinkButton href="#/volumes" variant="ghost" size="sm">Manage</LinkButton>}>
            {volumes.length === 0 ? (
              <div className="card-body muted">No volumes yet.</div>
            ) : (
              <table>
                <tbody>
                  {volumes.map((v) => (
                    <tr key={v.name}>
                      <td style={{ width: "40%" }}>
                        <a className="file-name dir" href={`#/files/${encodeURIComponent(v.name)}`}>
                          <Layers size={16} aria-hidden />
                          {v.name}
                        </a>
                      </td>
                      <td>
                        <UsageMeter used={v.used} total={v.quota > 0 ? v.quota : v.free >= 0 ? v.used + v.free : 0} thin />
                      </td>
                      <td className="muted small nowrap" style={{ textAlign: "right" }}>
                        {formatBytes(v.used)}
                        {v.quota > 0 && ` / ${formatBytes(v.quota)}`}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )}
            {shares.length > 0 && (
              <div className="card-foot small muted row">
                <Share2 size={14} aria-hidden />
                {shares.length} share{shares.length === 1 ? "" : "s"} ·<a href="#/shares">connection details</a>
              </div>
            )}
          </Card>
        </div>
      )}
    </>
  );
}
