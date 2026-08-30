import { useState } from "react";
import { ChartColumn } from "lucide-react";
import { api, type Account, type Day } from "../api";
import { ErrorBanner, Loading, Modal, SelectField, useLoad } from "../components";
import { formatBytes, formatSpeed } from "../format";

// An account's traffic per UTC day (ADR-0037).

/** totalsOf sums days, with their average speeds weighted by the bytes moved. */
export function totalsOf(days: Day[]) {
  let up = 0;
  let down = 0;
  let upkeepUp = 0;
  let upkeepDown = 0;
  let upTime = 0;
  let downTime = 0;
  for (const d of days) {
    up += d.bytes_up;
    down += d.bytes_down;
    upkeepUp += d.upkeep_up;
    upkeepDown += d.upkeep_down;
    if (d.upload_bps > 0) upTime += d.bytes_up / d.upload_bps;
    if (d.download_bps > 0) downTime += d.bytes_down / d.download_bps;
  }
  return { up, down, upkeepUp, upkeepDown, uploadBps: upTime > 0 ? up / upTime : 0, downloadBps: downTime > 0 ? down / downTime : 0 };
}

/** TrafficChart draws a pair of bars a day: uploaded, then downloaded, each
 * split into your data and upkeep, with the daily upload limit as a line. */
export function TrafficChart({ days, uploadLimit }: { days: Day[]; uploadLimit: number }) {
  const h = 150;
  const max = Math.max(1, ...days.map((d) => Math.max(d.bytes_up, d.bytes_down)), uploadLimit > 0 ? uploadLimit : 0);
  const slot = 12;
  const w = days.length * slot;
  const y = (n: number) => h - (n / max) * (h - 4);
  return (
    <svg className="traffic-chart" viewBox={`0 0 ${w} ${h}`} preserveAspectRatio="none" role="img" aria-label="Uploaded and downloaded per UTC day" style={{ height: h }}>
      <line x1="0" x2={w} y1={h - 0.5} y2={h - 0.5} className="sparkline-base" />
      {days.map((d, i) => {
        const x = i * slot + 1;
        const own = (n: number, k: number) => Math.max(0, n - k);
        return (
          <g key={d.day}>
            <title>{`${d.day}: ↑ ${formatBytes(d.bytes_up)} (${formatBytes(d.upkeep_up)} upkeep), ↓ ${formatBytes(d.bytes_down)} (${formatBytes(d.upkeep_down)} upkeep)`}</title>
            <rect x={x} width={4.5} y={y(d.bytes_up)} height={h - y(own(d.bytes_up, d.upkeep_up))} className="bar-up" />
            <rect x={x} width={4.5} y={y(d.upkeep_up)} height={h - y(d.upkeep_up)} className="bar-upkeep-up" />
            <rect x={x + 5} width={4.5} y={y(d.bytes_down)} height={h - y(own(d.bytes_down, d.upkeep_down))} className="bar-down" />
            <rect x={x + 5} width={4.5} y={y(d.upkeep_down)} height={h - y(d.upkeep_down)} className="bar-upkeep-down" />
          </g>
        );
      })}
      {uploadLimit > 0 && <line x1="0" x2={w} y1={y(uploadLimit)} y2={y(uploadLimit)} className="limit-line" />}
    </svg>
  );
}

/** TrafficDialog shows an account's traffic per UTC day. */
export function TrafficDialog({ account, onClose }: { account: Account; onClose: () => void }) {
  const [days, setDays] = useState(30);
  const traffic = useLoad(() => api.traffic(account.name, days), [days]);
  const list = traffic.data ?? [];
  const t = totalsOf(list);
  const busy = [...list].reverse().filter((d) => d.bytes_up > 0 || d.bytes_down > 0 || d.requests > 0);
  return (
    <Modal
      wide
      title={`Traffic of ${account.name}`}
      description="Uploaded and downloaded each UTC day. Upkeep is what TritonDrive moved on its own: repairs, checks, rebalancing and snapshots."
      icon={ChartColumn}
      onClose={onClose}
    >
      <div className="modal-body stack" style={{ gap: 12 }}>
        <SelectField
          label="Show"
          value={String(days)}
          onChange={(v) => setDays(Number(v))}
          options={[
            { value: "30", label: "Last 30 days" },
            { value: "90", label: "Last 90 days" },
            { value: "365", label: "Last year" },
          ]}
        />
        <ErrorBanner error={traffic.error} />
        {!traffic.data && !traffic.error && <Loading rows={2} />}
        {traffic.data && (
          <>
            <TrafficChart days={list} uploadLimit={account.daily_upload} />
            <div className="legend">
              <span>
                <i className="bar-up" />
                Uploaded
              </span>
              <span>
                <i className="bar-upkeep-up" />
                Uploaded for upkeep
              </span>
              <span>
                <i className="bar-down" />
                Downloaded
              </span>
              <span>
                <i className="bar-upkeep-down" />
                Downloaded for upkeep
              </span>
              {account.daily_upload > 0 && (
                <span>
                  <i className="limit-swatch" />
                  Daily upload limit, {formatBytes(account.daily_upload)}
                </span>
              )}
            </div>
            <p className="muted small" style={{ margin: 0 }}>
              In all: ↑ {formatBytes(t.up)} ({formatBytes(t.upkeepUp)} upkeep) at {formatSpeed(t.uploadBps)} · ↓ {formatBytes(t.down)} ({formatBytes(t.upkeepDown)} upkeep) at{" "}
              {formatSpeed(t.downloadBps)}
            </p>
            {busy.length === 0 ? (
              <p className="muted small">No traffic in this period.</p>
            ) : (
              <div className="table-wrap">
                <table>
                  <thead>
                    <tr>
                      <th>Day (UTC)</th>
                      <th>Uploaded</th>
                      <th>Downloaded</th>
                      <th>Upload speed</th>
                      <th>Download speed</th>
                      <th title="Requests the provider refused for rate">Refused</th>
                    </tr>
                  </thead>
                  <tbody>
                    {busy.map((d) => (
                      <tr key={d.day}>
                        <td className="nowrap">{d.day}</td>
                        <td className="nowrap">
                          {formatBytes(d.bytes_up)}
                          {d.upkeep_up > 0 && <div className="faint small">{formatBytes(d.upkeep_up)} upkeep</div>}
                        </td>
                        <td className="nowrap">
                          {formatBytes(d.bytes_down)}
                          {d.upkeep_down > 0 && <div className="faint small">{formatBytes(d.upkeep_down)} upkeep</div>}
                        </td>
                        <td className="nowrap">{formatSpeed(d.upload_bps)}</td>
                        <td className="nowrap">{formatSpeed(d.download_bps)}</td>
                        <td>{d.throttled > 0 ? d.throttled.toLocaleString() : "—"}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </>
        )}
      </div>
    </Modal>
  );
}
