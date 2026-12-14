import { CircleStop, Database, HardDrive, Scale } from "lucide-react";
import { api, type Account, type AccountRest, type PoolStatus, type RebalanceRun } from "../api";
import { Alert, Badge, Button, Card, ErrorBanner, ProviderIcon, Stat, UsageMeter, useAction, useToast } from "../components";
import { formatAgo, formatBytes, formatFree } from "../format";

// The pool's room for data and rebalancing (ADR-0037).

/** gainOf is the room rebalancing would add: 0 when none, or when no limit is known. */
export function gainOf(room: number, after: number): number {
  return room < 0 || after < 0 ? 0 : Math.max(0, after - room);
}

/** Gains under this are rounding, not worth a run. */
const worthIt = 1 << 20;

/** utcTime renders a time as UTC: "00:00 UTC", with the date when it is not today. */
export function utcTime(iso: string, now = new Date()): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "—";
  const time = `${d.toISOString().slice(11, 16)} UTC`;
  if (d.toISOString().slice(0, 10) === now.toISOString().slice(0, 10)) return time;
  return `${d.toLocaleDateString(undefined, { month: "short", day: "numeric", timeZone: "UTC" })}, ${time}`;
}

/** restText says why an account takes no new data for now. */
export function restText(rest: AccountRest): string {
  return rest.reason === "daily-limit"
    ? `Daily upload limit reached: it takes no new data until ${utcTime(rest.until)}. New data goes to the other accounts, if there are enough of them`
    : `Refusing uploads: tried again at ${utcTime(rest.until)}`;
}

/** lastRun says how the last rebalancing run ended. */
export function lastRun(r: RebalanceRun): string {
  const when = formatAgo(r.finished);
  const who = r.auto ? "Automatic rebalancing" : "Rebalancing";
  if (r.error) return `${who} failed ${when}: ${r.error}`;
  switch (r.stopped) {
    case "balanced":
      return `${who} finished ${when}, after moving ${formatBytes(r.moved)}.`;
    case "daily-limits":
      return `${who} stopped for the day ${when}, at the accounts' daily limits, after moving ${formatBytes(r.moved)}.`;
    case "stuck":
      return `${who} moved ${formatBytes(r.moved)} ${when}; the rest has nowhere to go.`;
    default:
      return `${who} was stopped ${when}, after moving ${formatBytes(r.moved)}.`;
  }
}

/** SpaceBar is an account's space: the pool's data, the owner's files, the
 * reserve kept for them, and what is free. */
export function SpaceBar({ account: a }: { account: Account }) {
  if (a.total <= 0) {
    return (
      <div className="meter thin" title="The provider reports no capacity limit">
        <span className="pool" style={{ width: a.stored > 0 ? "4%" : 0 }} />
      </div>
    );
  }
  const pct = (n: number) => `${Math.min(100, Math.max(0, (n / a.total) * 100))}%`;
  const owner = Math.max(0, a.used - a.stored);
  const reserve = Math.min(a.reserve, Math.max(0, a.total - a.used));
  return (
    <div
      className="meter thin"
      role="meter"
      aria-valuemin={0}
      aria-valuemax={a.total}
      aria-valuenow={a.used}
      aria-label={`${a.name}: ${formatBytes(a.stored)} pool data, ${formatBytes(owner)} owner's files, ${formatBytes(reserve)} kept free for the owner, of ${formatBytes(a.total)}`}
    >
      <span className="pool" style={{ width: pct(a.stored) }} />
      <span className="other" style={{ width: pct(owner) }} />
      <span className="reserve" style={{ width: pct(reserve) }} />
    </div>
  );
}

/** TodayLine is what an account moved today against its daily limits. */
export function TodayLine({ account: a }: { account: Account }) {
  const up = a.today?.bytes_up ?? 0;
  const down = a.today?.bytes_down ?? 0;
  return (
    <div>
      {a.daily_upload > 0 && <UsageMeter used={up} total={a.daily_upload} thin />}
      <div className="faint small" style={{ marginTop: a.daily_upload > 0 ? 4 : 0 }}>
        ↑ {formatBytes(up)}
        {a.daily_upload > 0 ? ` of ${formatBytes(a.daily_upload)}` : ""} · ↓ {formatBytes(down)}
        {a.daily_download > 0 ? ` of ${formatBytes(a.daily_download)}` : ""}
      </div>
    </div>
  );
}

/** SpaceCard shows the pool's data, its room for more and what rebalancing
 * would add; it starts and stops rebalancing, and picks the accounts
 * automatic rebalancing may use. */
export function SpaceCard({ pool, onChanged }: { pool: PoolStatus; onChanged: () => void }) {
  const act = useAction();
  const toast = useToast();
  const sp = pool.space;
  if (!sp) return null;
  const members = pool.accounts ?? [];
  const gain = gainOf(sp.room, sp.after);
  const autoGain = gainOf(sp.room, sp.auto_after);
  const run = sp.rebalance;
  const ticked = members.filter((a) => a.auto_rebalance);
  // Members that report no size and have none set: the pool cannot count
  // their room, so neither can rebalancing (ADR-0014).
  const unsized = members.filter((a) => a.needs_size);

  const go = (fn: () => Promise<unknown>, done: string) =>
    act
      .run(async () => {
        await fn();
        toast("ok", done);
      })
      .then(onChanged);
  const setAuto = (a: Account, on: boolean) =>
    go(() => api.updateAccount(a.name, { auto_rebalance: on }), on ? `${a.name} may be rebalanced automatically` : `${a.name} is left out of automatic rebalancing`);

  return (
    <Card title="Space" subtitle="Your data, the room for more, and what rebalancing would add.">
      <div className="card-body stack" style={{ gap: 14 }}>
        <ErrorBanner error={act.error} />
        <div className="stats" style={{ margin: 0 }}>
          <Stat icon={Database} label="Your data" value={formatBytes(pool.logical_bytes)} hint={`${formatBytes(pool.stored_bytes)} with redundancy`} />
          <Stat icon={HardDrive} label="Room for more data" value={formatFree(sp.room)} hint={`for ${sp.profile} volumes`} tone="neutral" />
          <Stat
            icon={Scale}
            label="Rebalancing could add"
            value={gain >= worthIt ? `+${formatBytes(gain)}` : "Nothing"}
            tone={gain >= worthIt ? "ok" : "neutral"}
            hint={
              gain >= worthIt
                ? `moves ${formatBytes(sp.to_move)}${sp.days > 1 ? `, about ${sp.days} days within the daily limits` : ""}`
                : unsized.length > 0
                  ? "until every account has a size"
                  : "the data is spread as well as it can be"
            }
          />
        </div>
        {unsized.length > 0 && (
          <Alert tone="warn" title={`${unsized.map((a) => a.name).join(", ")} ${unsized.length === 1 ? "has" : "have"} no size.`}>
            {unsized.length === 1 ? "It reports" : "They report"} none, so the pool can't count {unsized.length === 1 ? "its" : "their"} room
            {sp.room < 0 ? ", which leaves the pool's room unlimited and nothing for rebalancing to even out" : ", and rebalancing would fill them as if they never ran out"}. Set the most the
            pool may store in each under Cloud accounts, in its Limits.
          </Alert>
        )}

        {run?.running ? (
          <div className="stack" style={{ gap: 6 }}>
            <div className="spread">
              <span style={{ fontWeight: 550 }}>
                {run.auto ? "Automatic rebalancing" : "Rebalancing"}: {formatBytes(run.moved)} of {formatBytes(run.to_move)} moved
              </span>
              <span className="row" style={{ gap: 8 }}>
                {run.auto && (
                  <Button size="sm" icon={Scale} onClick={() => go(api.rebalance, "Rebalancing every account")} disabled={act.busy}>
                    Rebalance every account
                  </Button>
                )}
                <Button size="sm" icon={CircleStop} onClick={() => go(api.stopRebalance, "Rebalancing stopped")} disabled={act.busy}>
                  Stop
                </Button>
              </span>
            </div>
            <div className="progress" role="progressbar" aria-label="Rebalancing" aria-valuemin={0} aria-valuemax={Math.max(run.to_move, 1)} aria-valuenow={run.moved}>
              <span style={{ width: `${run.to_move > 0 ? Math.min(100, (run.moved / run.to_move) * 100) : 0}%` }} />
            </div>
            {run.paused_until && (
              <span className="muted small">Paused until {utcTime(run.paused_until)}: the accounts reached today's share of their daily limits.</span>
            )}
          </div>
        ) : (
          <div className="row" style={{ gap: 12, flexWrap: "wrap" }}>
            <Button variant={gain >= worthIt ? "primary" : undefined} icon={Scale} onClick={() => go(api.rebalance, "Rebalancing started")} loading={act.busy}>
              Rebalance now
            </Button>
            <span className="muted small" style={{ flex: 1, minWidth: 220 }}>
              {gain >= worthIt
                ? "Moves data between all the pool's accounts. It stops at 90% of an account's daily limits and goes on the next UTC day."
                : "Nothing to move now."}
              {run && !run.running && <> {lastRun(run)}</>}
            </span>
          </div>
        )}

        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th style={{ width: 56 }}>Auto</th>
                <th>Account</th>
                <th style={{ width: "38%" }}>Space</th>
                <th>Today (UTC)</th>
              </tr>
            </thead>
            <tbody>
              {members.map((a) => (
                <tr key={a.name}>
                  <td>
                    <input
                      type="checkbox"
                      aria-label={`Automatic rebalancing for ${a.name}`}
                      checked={a.auto_rebalance}
                      disabled={act.busy || a.draining}
                      onChange={(e) => setAuto(a, e.target.checked)}
                    />
                  </td>
                  <td>
                    <div className="row">
                      <ProviderIcon provider={a.provider} size={16} />
                      <span style={{ fontWeight: 600 }}>{a.name}</span>
                    </div>
                  </td>
                  <td>
                    <SpaceBar account={a} />
                    <div className="faint small" style={{ marginTop: 4 }}>
                      {formatBytes(a.stored)} pool data
                      {a.total > 0 && ` · ${formatBytes(Math.max(0, a.used - a.stored))} owner's files · ${formatBytes(a.free)} free`}
                      {a.quota > 0 && ` · the pool may store ${formatBytes(a.quota)}`}
                      {a.needs_size && " · no size set"}
                      {gain >= worthIt && Math.abs(a.target - a.stored) > Math.max(worthIt, a.stored / 100) && !a.draining && ` · ${formatBytes(a.target)} after rebalancing`}
                    </div>
                  </td>
                  <td>
                    <TodayLine account={a} />
                    {a.rest && (
                      <Badge tone="warn" dot title={restText(a.rest)}>
                        {a.rest.reason === "daily-limit" ? `Resting until ${utcTime(a.rest.until)}` : "Refusing uploads"}
                      </Badge>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
        <div className="legend" aria-hidden>
          <span>
            <i style={{ background: "var(--meter-pool)" }} />
            Pool data
          </span>
          <span>
            <i style={{ background: "var(--meter-other)" }} />
            Owner's own files
          </span>
          <span>
            <i className="reserve-swatch" />
            Kept free for the owner
          </span>
        </div>

        <Alert tone={ticked.length >= 2 ? "warn" : "info"} title="Automatic rebalancing">
          {ticked.length >= 2 ? (
            <>
              Moves data only between the ticked accounts{autoGain >= worthIt ? `, and could add +${formatBytes(autoGain)} of room` : ""}. It checks as soon as you tick an account and every hour after, uses at most a quarter of each
              account's daily upload and download limits, and stops for the day when one is reached, so a big move can take several days
              {sp.auto_days > 1 ? ` (about ${sp.auto_days} for this one)` : ""}.
            </>
          ) : ticked.length === 1 ? (
            <>Tick at least one more account: automatic rebalancing moves data between ticked accounts.</>
          ) : (
            <>Tick accounts to let TritonDrive rebalance them on its own: as soon as you tick them and every hour after, when it would add room, within a quarter of their daily limits.</>
          )}{" "}
          When an account reaches its daily upload limit, new data goes to the other accounts until the next UTC day. If there aren't enough of them for
          a volume's protection, new files to it can't be saved until then: nothing is ever saved with fewer copies.
        </Alert>
      </div>
    </Card>
  );
}
