import { type ReactNode, useEffect, useState } from "react";
import { Activity, Gauge } from "lucide-react";
import { api, type AccountPerformance, type Performance, type SpeedPoint, type SpeedTest, type SpeedWindow } from "./api";
import { Button, Card, message, useLoad, useToast } from "./components";
import { formatAgo, formatBytes, formatLatency, formatSpeed } from "./format";

/** usePerformance loads the speed figures and refreshes them while the page
 * is open. */
export function usePerformance(intervalMs = 15000) {
  const perf = useLoad(() => api.performance());
  const { reload } = perf;
  useEffect(() => {
    const t = window.setInterval(reload, intervalMs);
    return () => window.clearInterval(t);
  }, [reload, intervalMs]);
  return perf;
}

/** Figures are the speeds to show for an account, and where they come from. */
export interface Figures {
  download: number;
  upload: number;
  latency: number;
  /** "last 5 minutes", "last hour" or "speed test, 3 min ago". */
  source: string;
  errors: number;
  throttled: number;
}

function hasTraffic(w: SpeedWindow) {
  return w.download_bps > 0 || w.upload_bps > 0 || w.latency_p50 > 0;
}

/** figuresOf picks recent traffic when there is some, else the last hour's,
 * else the latest speed test; null when there is nothing to show. */
export function figuresOf(a: AccountPerformance, now = Date.now()): Figures | null {
  for (const [w, source] of [
    [a.recent, "last 5 minutes"],
    [a.hour, "last hour"],
  ] as const) {
    if (hasTraffic(w)) return { download: w.download_bps, upload: w.upload_bps, latency: w.latency_p50, source, errors: w.errors, throttled: w.throttled };
  }
  const t = a.speed_test;
  if (t && !t.error) {
    return { download: t.download_bps, upload: t.upload_bps, latency: t.latency, source: `speed test, ${formatAgo(t.at, now)}`, errors: 0, throttled: 0 };
  }
  return null;
}

/** Sparkline draws download and upload speed per minute over the last hour. */
export function Sparkline({ points, height = 34 }: { points: SpeedPoint[]; height?: number }) {
  const max = Math.max(1, ...points.map((p) => Math.max(p.download_bps, p.upload_bps)));
  const w = 120;
  const line = (key: "download_bps" | "upload_bps") =>
    points.map((p, i) => `${((i / Math.max(points.length - 1, 1)) * w).toFixed(1)},${(height - 2 - (p[key] / max) * (height - 4)).toFixed(1)}`).join(" ");
  const busy = points.some((p) => p.download_bps > 0 || p.upload_bps > 0);
  return (
    <svg className="sparkline" viewBox={`0 0 ${w} ${height}`} preserveAspectRatio="none" role="img" aria-label="Download and upload speed per minute over the last hour" style={{ height }}>
      <line x1="0" x2={w} y1={height - 1} y2={height - 1} className="sparkline-base" />
      {busy && <polyline points={line("download_bps")} className="sparkline-down" />}
      {busy && <polyline points={line("upload_bps")} className="sparkline-up" />}
    </svg>
  );
}

/** SpeedTestButton measures an account now. */
export function SpeedTestButton({ name, size, onDone }: { name: string; size?: "sm"; onDone?: (t: SpeedTest) => void }) {
  const [busy, setBusy] = useState(false);
  const toast = useToast();
  const run = async () => {
    setBusy(true);
    try {
      const t = await api.speedTest(name);
      if (t.error) toast("bad", `Speed test of ${name} failed`, t.error);
      else toast("ok", `${name}: ↓ ${formatSpeed(t.download_bps)} · ↑ ${formatSpeed(t.upload_bps)}`, `Response time ${formatLatency(t.latency)}`);
      onDone?.(t);
    } catch (e) {
      toast("bad", `Speed test of ${name} failed`, message(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Button size={size} icon={Gauge} loading={busy} onClick={run} title="Upload and download a few test blocks to measure this account">
      {busy ? "Testing…" : "Test speed"}
    </Button>
  );
}

/** AccountSpeed is the speed section of an account's card: recent traffic
 * with a sparkline, and the latest speed test. */
export function AccountSpeed({ perf, onTested }: { perf?: AccountPerformance; onTested: () => void }) {
  if (!perf) return null;
  const traffic = hasTraffic(perf.recent) ? perf.recent : hasTraffic(perf.hour) ? perf.hour : null;
  const label = traffic === perf.recent ? "last 5 minutes" : "last hour";
  const t = perf.speed_test;
  return (
    <div className="speed">
      <div className="spread" style={{ alignItems: "baseline" }}>
        <span className="fact-label">Speed</span>
        <span className="faint small">{traffic ? `From traffic, ${label}` : "No traffic in the last hour"}</span>
      </div>
      {traffic && (
        <>
          <div className="facts" style={{ marginTop: 6 }}>
            <Fact label="Download" value={formatSpeed(traffic.download_bps)} />
            <Fact label="Upload" value={formatSpeed(traffic.upload_bps)} />
            <Fact label="Response" value={formatLatency(traffic.latency_p50)} />
          </div>
          <Sparkline points={perf.history} />
          {(traffic.errors > 0 || traffic.throttled > 0) && (
            <div className="small" style={{ color: "var(--warn-text)" }}>
              {traffic.errors > 0 && `${traffic.errors} failed request${traffic.errors === 1 ? "" : "s"}`}
              {traffic.errors > 0 && traffic.throttled > 0 && " · "}
              {traffic.throttled > 0 && `throttled ${traffic.throttled} time${traffic.throttled === 1 ? "" : "s"} by the provider`}
            </div>
          )}
        </>
      )}
      <div className="spread speed-test">
        <span className="small">
          {!t && <span className="muted">Not tested yet</span>}
          {t?.error && <span style={{ color: "var(--bad-text)" }}>Speed test failed {formatAgo(t.at)}: {t.error}</span>}
          {t && !t.error && (
            <span className="muted">
              Speed test {formatAgo(t.at)}: <strong className="nowrap">↓ {formatSpeed(t.download_bps)}</strong> · <strong className="nowrap">↑ {formatSpeed(t.upload_bps)}</strong> · {formatLatency(t.latency)}
            </span>
          )}
        </span>
        <SpeedTestButton name={perf.name} size="sm" onDone={onTested} />
      </div>
    </div>
  );
}

/** SpeedCell is an account's speed in a table cell: download and upload,
 * response time and where the figures come from, or a speed test button
 * when there are none. */
export function SpeedCell({ perf, onTested }: { perf?: AccountPerformance; onTested: () => void }) {
  if (!perf) return <span className="faint">—</span>;
  const f = figuresOf(perf);
  if (!f) return <SpeedTestButton name={perf.name} size="sm" onDone={onTested} />;
  return (
    <div title={`Response time ${formatLatency(f.latency)}`}>
      <span>↓ {formatSpeed(f.download)}</span> <span className="faint">·</span> <span>↑ {formatSpeed(f.upload)}</span>
      <div className="faint small">
        {formatLatency(f.latency)} · {f.source}
      </div>
    </div>
  );
}

/** PoolSpeed summarises how fast the pool serves blocks, the cache, and,
 * when accounts are given, each account's speed in short. */
export function PoolSpeed({ perf, accounts, action }: { perf: Performance; accounts?: AccountPerformance[]; action?: ReactNode }) {
  const w = hasTraffic(perf.pool.recent) ? perf.pool.recent : perf.pool.hour;
  const label = w === perf.pool.recent ? "last 5 minutes" : "last hour";
  const quiet = !hasTraffic(w);
  const c = perf.cache;
  return (
    <Card
      title={
        <span className="row" style={{ gap: 8 }}>
          <Activity size={16} aria-hidden />
          Speed
        </span>
      }
      subtitle={quiet ? "No reads or writes in the last hour. Run a speed test on an account to measure it." : `Reads and writes of the pool's blocks, ${label}, cache included.`}
      actions={action}
    >
      <div className="card-body stack" style={{ gap: 12 }}>
        <div className="facts">
          <Fact label="Read speed" value={formatSpeed(w.download_bps)} />
          <Fact label="Write speed" value={formatSpeed(w.upload_bps)} />
          <Fact label={`Moved, ${label}`} value={quiet ? "—" : `${formatBytes(w.bytes_down + w.bytes_up)}`} />
          {c && <Fact label="Cache hit rate" value={c.hits + c.misses > 0 ? `${Math.round(c.hit_ratio * 100)}%` : "—"} />}
        </div>
        {!quiet && (
          <div>
            <Sparkline points={perf.pool.history} />
            <div className="speed-legend">
              <span>
                <i style={{ background: "var(--accent)" }} />
                Read
              </span>
              <span>
                <i style={{ background: "var(--ok)" }} />
                Write
              </span>
              <span>per minute, last hour</span>
            </div>
          </div>
        )}
        {accounts && accounts.length > 0 && (
          <table className="compact" aria-label="Speed by account">
            <tbody>
              {accounts.map((a) => {
                const f = figuresOf(a);
                return (
                  <tr key={a.name}>
                    <td style={{ fontWeight: 550 }}>{a.name}</td>
                    <td className="nowrap">↓ {formatSpeed(f?.download)}</td>
                    <td className="nowrap">↑ {formatSpeed(f?.upload)}</td>
                    <td className="faint small">{f ? f.source : "not measured yet"}</td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        )}
      </div>
    </Card>
  );
}

function Fact({ label, value }: { label: string; value: string }) {
  return (
    <div>
      <div className="fact-label">{label}</div>
      <div className="fact-value">{value}</div>
    </div>
  );
}
