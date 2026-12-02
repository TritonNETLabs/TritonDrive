import { useEffect, useState } from "react";
import { Download, History, RefreshCw } from "lucide-react";
import { api, type AuditChange, type AuditEntry, type AuditFilter, type User } from "../api";
import { Badge, Button, Card, Empty, ErrorBanner, Loading, PageHeader, SelectField, TextField, message, useAction, useLoad } from "../components";
import { browserName, formatAgo, formatTime } from "../format";

/** The activity log (ADR-0059): who changed what, and when. */

export const areaLabel: Record<string, string> = {
  "sign-ins": "Sign-ins",
  users: "Users",
  shares: "Shares",
  volumes: "Volumes",
  disks: "Disks",
  storage: "Storage",
  security: "Security",
  alerts: "Alerts",
};

const protocolLabel: Record<string, string> = { web: "Web app", webdav: "WebDAV", sftp: "SFTP", smb: "SMB", nfs: "NFS", s3: "S3", cli: "Command line" };

/** who says who made a change: someone with access to the node, on its
 * command line, or TritonDrive itself. inSentence starts it small. */
export function who(e: AuditEntry, inSentence = false): string {
  if (e.by) return e.by;
  if (e.protocol === "cli") return inSentence ? "someone on the node" : "Someone on the node";
  return "TritonDrive";
}

/** where says where a change came from: "Web app · 192.0.2.7 · Firefox on Windows". */
export function where(e: AuditEntry): string {
  const parts: string[] = [];
  if (e.protocol) parts.push(protocolLabel[e.protocol] ?? e.protocol);
  if (e.address) parts.push(e.address);
  if (e.agent && e.protocol === "web") parts.push(browserName(e.agent));
  return parts.join(" · ");
}

/** changeText says one change: the new value of something added, or old → new. */
export function changeText(c: AuditChange): string {
  if (!c.from && !c.to) return "changed";
  if (!c.from) return c.to!;
  return `${c.from} → ${c.to || "none"}`;
}

/** dayStart turns a date field's value into when that day starts here, or
 * with next when the day after starts. */
export function dayStart(day: string, next = false): string | undefined {
  const [y, m, d] = day.split("-").map(Number);
  if (!y || !m || !d) return undefined;
  return new Date(y, m - 1, d + (next ? 1 : 0)).toISOString();
}

function when(iso: string): string {
  return new Date(iso).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });
}

function Changes({ changes }: { changes: AuditChange[] }) {
  if (!changes.length) return null;
  return (
    <ul className="changes">
      {changes.map((c, i) => (
        <li key={i}>
          <span className="faint">{c.what}:</span> {changeText(c)}
        </li>
      ))}
    </ul>
  );
}

/** Activity is the administrators' activity log: every change, the newest
 * first, with filters, a page at a time, and a spreadsheet to download. */
export function Activity() {
  const [person, setPerson] = useState("");
  const [area, setArea] = useState("");
  const [from, setFrom] = useState("");
  const [to, setTo] = useState("");
  const [search, setSearch] = useState("");
  // The filter in use: typing waits a moment before it asks again.
  const [filter, setFilter] = useState<AuditFilter>({});
  const [shown, setShown] = useState(0);
  const [entries, setEntries] = useState<AuditEntry[] | null>(null);
  const [more, setMore] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const older = useAction();

  useEffect(() => {
    const f: AuditFilter = { by: person.trim() || undefined, area: area || undefined, q: search.trim() || undefined, since: dayStart(from), until: dayStart(to, true) };
    const t = setTimeout(() => setFilter((was) => (JSON.stringify(was) === JSON.stringify(f) ? was : f)), 300);
    return () => clearTimeout(t);
  }, [person, area, from, to, search]);
  useEffect(() => {
    let stale = false;
    api.audit(filter).then(
      (p) => {
        if (stale) return;
        setEntries(p.entries);
        setMore(p.more);
        setError(null);
      },
      (e) => {
        if (!stale) setError(message(e));
      },
    );
    return () => {
      stale = true;
    };
  }, [filter, shown]);

  const showOlder = () =>
    older.run(async () => {
      const last = entries?.[entries.length - 1];
      const p = await api.audit(filter, last?.id);
      setEntries((es) => [...(es ?? []), ...p.entries]);
      setMore(p.more);
    });
  const filtered = Object.values(filter).some(Boolean);

  return (
    <>
      <PageHeader
        title="Activity log"
        subtitle="Who changed what, and when, over the last year: users, shares, volumes, disks, storage, security and sign-ins. Changes to files themselves aren't listed."
        actions={
          <>
            <Button icon={RefreshCw} onClick={() => setShown((n) => n + 1)}>
              Refresh
            </Button>
            <a className="btn" href={api.auditCSVURL(filter)} download>
              <Download size={16} aria-hidden />
              Download CSV
            </a>
          </>
        }
      />
      <div className="stack">
        <Card>
          <div className="card-body filters" role="search" aria-label="Filter the activity log">
            <TextField label="Person" value={person} onChange={setPerson} placeholder="Anyone" />
            <SelectField label="Area" value={area} onChange={setArea} options={[{ value: "", label: "Everything" }, ...Object.entries(areaLabel).map(([value, label]) => ({ value, label }))]} />
            <TextField label="From" type="date" value={from} onChange={setFrom} />
            <TextField label="To" type="date" value={to} onChange={setTo} />
            <TextField label="Search" value={search} onChange={setSearch} placeholder="Words in the entry" />
          </div>
        </Card>
        <ErrorBanner error={error ?? older.error} />
        {!entries && !error && <Loading rows={4} />}
        {entries?.length === 0 && (
          <Empty icon={History} title={filtered ? "Nothing matches" : "Nothing yet"}>
            {filtered ? "Try fewer filters, or other words." : "Changes show up here as soon as someone makes one."}
          </Empty>
        )}
        {!!entries?.length && (
          <Card>
            <div className="table-wrap">
              <table className="activity" aria-label="Activity log">
                <thead>
                  <tr>
                    <th>When</th>
                    <th>Who</th>
                    <th>What happened</th>
                    <th>Area</th>
                  </tr>
                </thead>
                <tbody>
                  {entries.map((e) => (
                    <tr key={e.id}>
                      <td className="when small nowrap" title={formatTime(e.time)}>
                        {when(e.time)}
                      </td>
                      <td className="who">
                        <div style={{ fontWeight: 600 }}>{who(e)}</div>
                        <div className="faint small">{where(e)}</div>
                      </td>
                      <td className="what">
                        <div>{e.text}</div>
                        <Changes changes={e.changes} />
                      </td>
                      <td className="area">
                        <Badge>{areaLabel[e.area] ?? e.area}</Badge>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </Card>
        )}
        {more && (
          <div>
            <Button loading={older.busy} onClick={showOlder}>
              Show older
            </Button>
          </div>
        )}
      </div>
    </>
  );
}

/** MyActivity lists sign-ins and changes to the signed-in user's account
 * in the last 30 days: theirs, and what administrators did to it. */
export function MyActivity({ user }: { user: User }) {
  const list = useLoad(() => api.myActivity());
  const [all, setAll] = useState(false);
  const es = list.data ?? [];
  const shown = all ? es : es.slice(0, 10);
  return (
    <div className="stack" style={{ gap: 12 }}>
      <ErrorBanner error={list.error} />
      {list.data && es.length === 0 && (
        <p className="muted small" style={{ margin: 0 }}>
          Nothing in the last 30 days.
        </p>
      )}
      {!!es.length && (
        <table aria-label="Recent activity on your account">
          <tbody>
            {shown.map((e) => (
              <tr key={e.id}>
                <td>
                  <div>
                    {e.text}
                    {e.by !== user.name && <span className="muted"> By {who(e, true)}.</span>}
                  </div>
                  <Changes changes={e.changes} />
                  <div className="faint small">{where(e)}</div>
                </td>
                <td className="muted small nowrap" style={{ verticalAlign: "top" }} title={formatTime(e.time)}>
                  {formatAgo(e.time)}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {es.length > 10 && !all && (
        <div>
          <Button size="sm" onClick={() => setAll(true)}>
            Show all {es.length}
          </Button>
        </div>
      )}
      {!!es.length && (
        <p className="faint small" style={{ margin: 0 }}>
          Something here you didn't do? Change your password and sign out everywhere else, then tell an administrator.
        </p>
      )}
    </div>
  );
}
