import { useCallback, useEffect, useState } from "react";
import { api, type State } from "./api";
import { ErrorBanner, message } from "./components";
import { useRoute } from "./router";
import { Setup, Login } from "./pages/Auth";
import { Dashboard } from "./pages/Dashboard";
import { Accounts } from "./pages/Accounts";
import { Pool } from "./pages/Pool";
import { Volumes } from "./pages/Volumes";
import { Files } from "./pages/Files";
import { Shares } from "./pages/Shares";
import { Settings } from "./pages/Settings";

const nav = [
  { page: "", label: "Overview" },
  { page: "accounts", label: "Cloud accounts" },
  { page: "pool", label: "Storage pool" },
  { page: "volumes", label: "Volumes" },
  { page: "shares", label: "Shares & users" },
  { page: "settings", label: "Settings" },
];

export function App() {
  const [state, setState] = useState<State | null>(null);
  const [error, setError] = useState<string | null>(null);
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
        <ErrorBanner error={`Cannot reach the TritonDrive server: ${error}`} />
        <button onClick={refresh}>Try again</button>
      </main>
    );
  }
  if (!state) {
    return <main className="center muted">Loading…</main>;
  }
  if (state.setup_needed) {
    return <Setup onDone={refresh} />;
  }
  if (!state.user) {
    return <Login onDone={refresh} />;
  }

  let page;
  switch (route.page) {
    case "accounts":
      page = <Accounts query={route.query} />;
      break;
    case "pool":
      page = <Pool onChange={refresh} />;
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
      page = <Settings user={state.user} onSignOut={refresh} />;
      break;
    default:
      page = <Dashboard />;
  }
  const current = route.page === "files" ? "volumes" : route.page;
  return (
    <div className="shell">
      <aside className="sidebar">
        <div className="brand">
          <span className="logo" aria-hidden />
          <div>
            <strong>TritonDrive</strong>
            <small className="muted">{state.version}</small>
          </div>
        </div>
        <nav>
          {nav.map((n) => (
            <a key={n.page} href={`#/${n.page}`} className={current === n.page ? "active" : ""}>
              {n.label}
            </a>
          ))}
        </nav>
        <div className="who muted">Signed in as {state.user.name}</div>
      </aside>
      <main className="content">{page}</main>
    </div>
  );
}
