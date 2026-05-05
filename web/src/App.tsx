import { useCallback, useEffect, useState } from "react";
import { Cloud, Database, Layers, LayoutDashboard, LogOut, type LucideIcon, Menu as MenuIcon, Monitor, Moon, Settings as SettingsIcon, Share2, Sun } from "lucide-react";
import { api, type PoolStatus, type State } from "./api";
import { Alert, Avatar, Button, Logo, healthToneOf, message } from "./components";
import { formatAgo } from "./format";
import { useRoute } from "./router";
import { type Theme, useTheme } from "./theme";
import { Login, Setup } from "./pages/Auth";
import { Dashboard } from "./pages/Dashboard";
import { Accounts } from "./pages/Accounts";
import { Pool } from "./pages/Pool";
import { Volumes } from "./pages/Volumes";
import { Files } from "./pages/Files";
import { Shares } from "./pages/Shares";
import { Settings } from "./pages/Settings";

const nav: { group: string; items: { page: string; label: string; icon: LucideIcon }[] }[] = [
  {
    group: "Storage",
    items: [
      { page: "", label: "Overview", icon: LayoutDashboard },
      { page: "accounts", label: "Cloud accounts", icon: Cloud },
      { page: "pool", label: "Storage pool", icon: Layers },
      { page: "volumes", label: "Volumes", icon: Database },
    ],
  },
  { group: "Sharing", items: [{ page: "shares", label: "Shares & users", icon: Share2 }] },
  { group: "System", items: [{ page: "settings", label: "Settings", icon: SettingsIcon }] },
];

const themeOrder: Theme[] = ["system", "light", "dark"];
const themeIcon = { system: Monitor, light: Sun, dark: Moon };

export function App() {
  const [state, setState] = useState<State | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [theme, setTheme] = useTheme();
  const route = useRoute();

  const refresh = useCallback(async () => {
    try {
      setState(await api.state());
      setError(null);
    } catch (e) {
      setError(message(e));
    }
  }, []);
  useEffect(() => {
    refresh();
  }, [refresh]);

  if (error) {
    return (
      <main className="center">
        <div style={{ width: "min(460px, 100%)" }}>
          <Alert tone="bad" title="Can't reach the server.">
            Cannot reach the TritonDrive server: {error}
          </Alert>
          <Button onClick={refresh}>Try again</Button>
        </div>
      </main>
    );
  }
  if (!state) {
    return (
      <main className="center" aria-busy="true">
        <Logo />
      </main>
    );
  }
  if (state.setup_needed) {
    return <Setup onDone={refresh} />;
  }
  if (!state.user) {
    return <Login onDone={refresh} />;
  }
  return <Shell state={state} route={route} onChange={refresh} theme={theme} setTheme={setTheme} />;
}

function Shell({ state, route, onChange, theme, setTheme }: { state: State; route: ReturnType<typeof useRoute>; onChange: () => void; theme: Theme; setTheme: (t: Theme) => void }) {
  const [open, setOpen] = useState(false);
  const [pool, setPool] = useState<PoolStatus | null>(null);
  const routeKey = route.page + "/" + route.args.join("/");

  // The pool status in the sidebar follows navigation, and closes the drawer.
  useEffect(() => {
    setOpen(false);
    api.pool().then(setPool, () => setPool(null));
  }, [routeKey]);

  let page;
  switch (route.page) {
    case "accounts":
      page = <Accounts query={route.query} />;
      break;
    case "pool":
      page = <Pool onChange={onChange} />;
      break;
    case "volumes":
      page = <Volumes />;
      break;
    case "files":
      page = <Files volume={route.args[0] ?? ""} path={route.query.get("path") ?? "/"} />;
      break;
    case "shares":
      page = <Shares sftpPort={state.sftp_port} />;
      break;
    case "settings":
      page = <Settings user={state.user!} onSignOut={onChange} theme={theme} setTheme={setTheme} />;
      break;
    default:
      page = <Dashboard />;
  }
  const current = route.page === "files" ? "volumes" : route.page;
  const ThemeIcon = themeIcon[theme];
  const nextTheme = themeOrder[(themeOrder.indexOf(theme) + 1) % themeOrder.length];
  const signOut = async () => {
    await api.logout().catch(() => {});
    onChange();
  };

  return (
    <div className={`shell${open ? " open" : ""}`}>
      <aside className="sidebar" aria-label="Main">
        <div className="brand">
          <Logo />
          <div style={{ display: "flex", flexDirection: "column" }}>
            <span className="brand-name">TritonDrive</span>
            <span className="brand-version">{state.version}</span>
          </div>
        </div>
        <nav className="nav">
          {nav.map((g) => (
            <div key={g.group} style={{ display: "contents" }}>
              <div className="nav-label">{g.group}</div>
              {g.items.map((n) => (
                <a key={n.page} href={`#/${n.page}`} className={current === n.page ? "active" : ""} aria-current={current === n.page ? "page" : undefined}>
                  <n.icon size={17} aria-hidden />
                  {n.label}
                </a>
              ))}
            </div>
          ))}
        </nav>
        <div className="sidebar-foot">
          {pool?.exists ? (
            <a className="pool-pill" href="#/pool">
              <span className={`dot ${healthToneOf(pool.health)}`} />
              <span style={{ minWidth: 0 }}>
                <span className="truncate" style={{ display: "block", fontWeight: 600, fontSize: 13 }}>
                  {pool.health === "healthy" ? "Pool healthy" : pool.health === "degraded" ? "Pool repairing" : "Pool needs attention"}
                </span>
                <span className="faint small">Snapshot {formatAgo(pool.last_snapshot)}</span>
              </span>
            </a>
          ) : pool ? (
            <a className="pool-pill" href="#/pool">
              <span className="dot" />
              <span className="small muted">No storage pool yet</span>
            </a>
          ) : null}
          <div className="me">
            <Avatar name={state.user!.name} />
            <div style={{ minWidth: 0, flex: 1 }}>
              <div className="truncate" style={{ fontWeight: 600, fontSize: 13 }}>
                {state.user!.name}
              </div>
              <div className="faint small">Administrator</div>
            </div>
            <Button variant="ghost" size="sm" icon={ThemeIcon} aria-label={`Theme: ${theme}. Switch to ${nextTheme}`} title={`Theme: ${theme}`} onClick={() => setTheme(nextTheme)} />
            <Button variant="ghost" size="sm" icon={LogOut} aria-label="Sign out" title="Sign out" onClick={signOut} />
          </div>
        </div>
      </aside>
      <div className="scrim" onClick={() => setOpen(false)} />
      <div style={{ minWidth: 0 }}>
        <header className="topbar">
          <Button variant="ghost" size="sm" icon={MenuIcon} aria-label="Open navigation" onClick={() => setOpen(true)} />
          <Logo size={24} />
          <span className="brand-name">TritonDrive</span>
        </header>
        <main className="content">
          <div className="content-inner">{page}</div>
        </main>
      </div>
    </div>
  );
}
