import { LogOut, RefreshCw, ShieldOff } from "lucide-react";
import { api, type SessionInfo, type SignIn, type User } from "../api";
import { Alert, Badge, Button, ErrorBanner, useAction, useLoad, useToast } from "../components";
import { browserName, formatAgo, minutesLeft } from "../format";

/** how says how a session began, when it wasn't with a password. */
function how(s: SessionInfo, signIn: SignIn) {
  if (s.kind === "sso") return `through ${signIn.sso ?? "single sign-on"}`;
  if (s.kind === "link") return "with a sign-in link";
  return "";
}

/** Sessions lists the browsers someone is signed in on (ADR-0057): each
 * with where from and when, and a way to sign it out; this browser too. */
export function Sessions({ user, signIn, onSignOut }: { user: User; signIn: SignIn; onSignOut: () => void }) {
  const list = useLoad(() => api.mySessions());
  const act = useAction();
  const toast = useToast();
  const others = (list.data ?? []).filter((s) => !s.current).length;
  const signOut = (s: SessionInfo) =>
    act.run(async () => {
      await api.signOutSession(s.id);
      toast("ok", `${browserName(s.agent)} is signed out`);
      list.reload();
    });
  const signOutOthers = () =>
    act.run(async () => {
      const r = await api.signOutOthers();
      toast("ok", r.signed_out === 1 ? "1 other browser is signed out" : `${r.signed_out} other browsers are signed out`);
      list.reload();
    });
  return (
    <div className="stack" style={{ gap: 12 }}>
      <p className="muted small" style={{ margin: 0 }}>
        Signed in as {user.name}
        {user.sso && signIn.sso ? ` through ${signIn.sso}` : ""}. Apps that use your shares sign in with a password, not here: change it to stop them.
      </p>
      <ErrorBanner error={act.error ?? list.error} />
      {!!list.data?.length && (
        <table aria-label="Where you're signed in">
          <tbody>
            {list.data.map((s) => {
              const name = browserName(s.agent);
              const began = how(s, signIn);
              return (
                <tr key={s.id}>
                  <td>
                    <div className="row" style={{ gap: 8 }}>
                      <span style={{ fontWeight: 600 }}>{name}</span>
                      {s.current && <Badge tone="accent">This browser</Badge>}
                    </div>
                    <div className="faint small">
                      {[s.address || "Address unknown", s.created ? `signed in ${formatAgo(s.created)}` : "", began].filter(Boolean).join(" · ")}
                    </div>
                  </td>
                  <td className="muted small">{s.current ? "Now" : s.used ? `Used ${formatAgo(s.used)}` : ""}</td>
                  <td className="actions-cell">
                    {!s.current && (
                      <Button size="sm" variant="ghost" icon={LogOut} aria-label={`Sign out ${name}${s.address ? ` at ${s.address}` : ""}`} onClick={() => signOut(s)}>
                        Sign out
                      </Button>
                    )}
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      )}
      <div className="row" style={{ gap: 8, flexWrap: "wrap" }}>
        <Button
          icon={LogOut}
          onClick={async () => {
            await api.logout();
            onSignOut();
          }}
        >
          Sign out
        </Button>
        {others > 0 && (
          <Button icon={LogOut} loading={act.busy} onClick={signOutOthers}>
            Sign out everywhere else
          </Button>
        )}
      </div>
    </div>
  );
}

const protocolName: Record<string, string> = { web: "Web app", webdav: "WebDAV", sftp: "SFTP" };

/** SignInProtection shows administrators what sign-in protection refuses
 * (ADR-0057) -- addresses blocked after many wrong passwords, accounts
 * refusing new places -- with a way to lift each, and the latest sign-ins
 * that went wrong. */
export function SignInProtection() {
  const p = useLoad(() => api.signInProtection());
  const act = useAction();
  const toast = useToast();
  const lift = (what: { address: string } | { name: string }, done: string) =>
    act.run(async () => {
      await api.unblock(what);
      toast("ok", done);
      p.reload();
    });
  const d = p.data;
  return (
    <div className="stack" style={{ gap: 12 }}>
      {d && (
        <p className="muted small" style={{ margin: 0 }}>
          After {d.limits.tries} wrong passwords from one address within {d.limits.window_minutes} minutes, TritonDrive refuses that address for {d.limits.block_minutes / 60 === 1 ? "an hour" : `${d.limits.block_minutes} minutes`}, even with the right password. An account that gets {d.limits.tries} wrong passwords
          from places it doesn't know refuses new places for {d.limits.protect_minutes} minutes. Where it signed in during the last {d.limits.place_days} days still works. The same wrong password again doesn't count.
        </p>
      )}
      <ErrorBanner error={act.error ?? p.error} />
      {d?.proxies.untrusted && (
        <Alert tone="warn" title="A proxy TritonDrive doesn't trust">
          Requests come through {d.proxies.untrusted}, so TritonDrive sees its address instead of people's, and blocking it would block everyone. The operations guide says how to trust it.
        </Alert>
      )}
      {d && d.blocked.length === 0 && d.protected.length === 0 && (
        <p className="small" style={{ margin: 0 }}>
          No address is blocked, and every account takes sign-ins from anywhere.
        </p>
      )}
      {!!d?.blocked.length && (
        <table aria-label="Blocked addresses">
          <tbody>
            {d.blocked.map((b) => (
              <tr key={b.address}>
                <td>
                  <div className="mono" style={{ fontWeight: 600 }}>
                    {b.address}
                  </div>
                  <div className="faint small">
                    Blocked for {minutesLeft(b.until)}. Last tried {b.name ? <strong>{b.name}</strong> : "a recovery key"}
                    {protocolName[b.protocol] ? ` over ${protocolName[b.protocol]}` : ""}.
                  </div>
                </td>
                <td className="actions-cell">
                  <Button size="sm" icon={ShieldOff} aria-label={`Unblock ${b.address}`} onClick={() => lift({ address: b.address }, `${b.address} may sign in again`)}>
                    Unblock
                  </Button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {!!d?.protected.length && (
        <table aria-label="Accounts refusing new places">
          <tbody>
            {d.protected.map((a) => (
              <tr key={a.name}>
                <td>
                  <div style={{ fontWeight: 600 }}>{a.name}</div>
                  <div className="faint small">Refuses sign-ins from new places for {minutesLeft(a.until)}.</div>
                </td>
                <td className="actions-cell">
                  <Button size="sm" icon={ShieldOff} aria-label={`Lift for ${a.name}`} onClick={() => lift({ name: a.name }, `${a.name} takes sign-ins from anywhere again`)}>
                    Lift
                  </Button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {d && (
        <div className="stack" style={{ gap: 6 }}>
          <div className="row" style={{ justifyContent: "space-between" }}>
            <strong className="small">Latest wrong passwords</strong>
            <Button size="sm" variant="ghost" icon={RefreshCw} onClick={p.reload}>
              Refresh
            </Button>
          </div>
          {d.recent.length === 0 ? (
            <p className="muted small" style={{ margin: 0 }}>
              None since TritonDrive started.
            </p>
          ) : (
            <table aria-label="Latest wrong passwords">
              <tbody>
                {d.recent.slice(0, 20).map((r, i) => (
                  <tr key={i}>
                    <td className="small">{r.name || "A recovery key"}</td>
                    <td className="small mono">{r.address || "Address unknown"}</td>
                    <td className="muted small">{protocolName[r.protocol] ?? r.protocol}</td>
                    <td className="muted small">{r.refused ? "Refused" : "Wrong password"}</td>
                    <td className="muted small">{formatAgo(r.time)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </div>
      )}
      {d && d.proxies.trusted.length > 0 && (
        <p className="faint small" style={{ margin: 0 }}>
          Trusted proxies: {d.proxies.trusted.join(", ")}.
        </p>
      )}
    </div>
  );
}
