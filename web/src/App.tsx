import { Fragment, useCallback, useEffect, useState } from "react";
import { Cloud, Database, FolderOpen, HardDrive, History, Layers, LayoutDashboard, Link2, LogOut, type LucideIcon, Menu as MenuIcon, Monitor, Moon, Settings as SettingsIcon, Share2, Sun } from "lucide-react";
import { api, type PoolStatus, type Security, type State } from "./api";
import { Alert, Avatar, Button, Logo, healthToneOf, message } from "./components";
import { formatAgo } from "./format";
import { useRoute } from "./router";
import { type Theme, useTheme } from "./theme";
import { Locked, Login, Setup } from "./pages/Auth";
import { Dashboard } from "./pages/Dashboard";
import { Accounts } from "./pages/Accounts";
import { Pool } from "./pages/Pool";
import { Volumes } from "./pages/Volumes";
import { Files } from "./pages/Files";
import { Trash } from "./pages/Trash";
import { Shares } from "./pages/Shares";
import { Disks } from "./pages/Disks";
import { MyShares } from "./pages/MyShares";
import { PublicLinks } from "./pages/Links";
import { Settings } from "./pages/Settings";
import { Activity } from "./pages/Activity";
import { ImportedLevel } from "./pages/Security";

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
  {
    group: "Sharing",
    items: [
      { page: "shares", label: "Shares & users", icon: Share2 },
      { page: "links", label: "Public links", icon: Link2 },
      { page: "disks", label: "Disks", icon: HardDrive },
    ],
  },
  {
    group: "System",
    items: [
      { page: "activity", label: "Activity log", icon: History },
      { page: "settings", label: "Settings", icon: SettingsIcon },
    ],
  },
];

/** shareUserNav is the menu of people who are not administrators. */
const shareUserNav: typeof nav = [
  { group: "Sharing", items: [{ page: "", label: "My shares", icon: FolderOpen }] },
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
  if (state.locked) {
    return <Locked state={state} onDone={refresh} />;
  }
  if (state.setup_needed) {
    return <Setup onDone={refresh} />;
  }
  if (!state.user) {
    return <Login onDone={refresh} signIn={state.sign_in} error={route.query.get("error")} />;
  }
  return <Shell state={state} route={route} onChange={refresh} theme={theme} setTheme={setTheme} />;
}

function Shell({ state, route, onChange, theme, setTheme }: { state: State; route: ReturnType<typeof useRoute>; onChange: () => void; theme: Theme; setTheme: (t: Theme) => void }) {
  const [open, setOpen] = useState(false);
  const [pool, setPool] = useState<PoolStatus | null>(null);
  const [sec, setSec] = useState<Security | null>(null);
  // shown counts security level changes: the page shows the new level.
  const [shown, setShown] = useState(0);
  const routeKey = route.page + "/" + route.args.join("/");

  const loadSecurity = useCallback(() => {
    if (state.user?.admin) api.security().then(setSec, () => setSec(null));
  }, [state.user?.admin]);
  // The pool status in the sidebar, and an imported pool's old security
  // level, follow navigation; navigating closes the drawer.
  useEffect(() => {
    setOpen(false);
    if (state.user?.admin) api.pool().then(setPool, () => setPool(null));
    loadSecurity();
  }, [routeKey, state.user?.admin, loadSecurity]);

  const user = state.user!;
  const smb = state.smb ?? false;
  const nfsPort = state.nfs_port ?? 0;
  const nfsLocks = state.nfs_locks ?? false;
  const s3 = state.s3 || undefined;
  const settings = (
    <Settings user={user} signIn={state.sign_in} smb={smb} s3={s3} query={route.query} onSignOut={onChange} onSecurity={loadSecurity} theme={theme} setTheme={setTheme} />
  );
  let page;
  if (!user.admin) {
    page =
      route.page === "settings" ? (
        settings
      ) : route.page === "my" ? (
        <Files key={route.args[0] ?? ""} share={route.args[0] ?? ""} path={route.query.get("path") ?? "/"} />
      ) : route.page === "my-trash" ? (
        <Trash key={route.args[0] ?? ""} share={route.args[0] ?? ""} />
      ) : (
        <MyShares user={user} sftpPort={state.sftp_port} smb={smb} s3={s3} nfsLocks={nfsLocks} ssoName={state.sign_in.sso} />
      );
  } else switch (route.page) {
    case "accounts":
      page = <Accounts query={route.query} />;
      break;
    case "pool":
      page = <Pool onChange={onChange} />;
      break;
    case "volumes":
      page = <Volumes signIn={state.sign_in} />;
      break;
    case "files":
      page = <Files key={route.args[0] ?? ""} volume={route.args[0] ?? ""} path={route.query.get("path") ?? "/"} snapshot={Number(route.query.get("snapshot")) || undefined} />;
      break;
    case "trash":
      page = <Trash key={route.args[0] ?? ""} volume={route.args[0] ?? ""} />;
      break;
    case "shares":
      page = <Shares sftpPort={state.sftp_port} nfsPort={nfsPort} nfsLocks={nfsLocks} smb={smb} s3={s3} signIn={state.sign_in} />;
      break;
    case "links":
      page = <PublicLinks />;
      break;
    case "disks":
      page = <Disks nvmePort={state.nvme_port ?? 0} />;
      break;
    case "activity":
      page = <Activity />;
      break;
    case "settings":
      page = settings;
      break;
    default:
      page = <Dashboard />;
  }
  const current = route.page === "files" || route.page === "trash" ? "volumes" : route.page === "my" || route.page === "my-trash" ? "" : route.page;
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
          {(user.admin ? nav : shareUserNav).map((g) => (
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
          {!user.admin ? null : pool?.exists ? (
            <a className="pool-pill" href="#/pool">
              <span className={`dot ${healthToneOf(pool.health)}`} />
              <span style={{ minWidth: 0 }}>
                <span className="truncate" style={{ display: "block", fontWeight: 600, fontSize: 13 }}>
                  {pool.health === "healthy" ? "Pool healthy" : pool.health === "degraded" ? "Pool repairing" : pool.health === "lost" ? "Files lost" : "Pool needs attention"}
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
            <Avatar name={user.name} />
            <div style={{ minWidth: 0, flex: 1 }}>
              <div className="truncate" style={{ fontWeight: 600, fontSize: 13 }}>
                {user.name}
              </div>
              <div className="faint small">{user.admin ? "Administrator" : "Share user"}</div>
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
          <div className="content-inner">
            {user.admin && sec?.imported && (
              <ImportedLevel
                sec={sec}
                signIn={state.sign_in}
                onChanged={() => {
                  loadSecurity();
                  setShown((n) => n + 1);
                }}
              />
            )}
            <Fragment key={shown}>{page}</Fragment>
          </div>
        </main>
      </div>
    </div>
  );
}
