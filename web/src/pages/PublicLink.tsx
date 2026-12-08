import { type FormEvent, type MouseEvent, useCallback, useEffect, useState } from "react";
import { ChevronRight, Download, Eye, Folder, FolderOpen, KeyRound, Link2Off } from "lucide-react";
import { api, ApiError, type Entry, type LinkInfo } from "../api";
import { Button, Card, ErrorBanner, Logo, Skeleton, TextField, message, useAction } from "../components";
import { formatAgo, formatBytes, formatTime, joinPath } from "../format";
import { FileViewer, previewKind, type Viewed } from "./FileViewer";
import { fileIcon, Thumb, thumbable } from "./Files";

// A public link's page (ADR-0061), for anyone with its address: no
// account, no menu, only what the link opens. A folder's subfolders are
// in the address after #.

/** linkCode is the code in this page's address, /l/{code}. */
export function linkCode(pathname: string): string | null {
  const m = /^\/l\/([A-Za-z0-9_-]+)$/.exec(pathname);
  return m ? m[1] : null;
}

function hashPath(): string {
  const p = decodeURIComponent(window.location.hash.replace(/^#/, ""));
  return p.startsWith("/") ? p : "/";
}

/** why says why a link doesn't open, plainly. */
const why: Record<string, { title: string; text: string }> = {
  link_gone: { title: "This link no longer exists.", text: "Whoever sent it may have removed it, or what it opened was moved or deleted. Ask them for a new one." },
  link_expired: { title: "This link has expired.", text: "Ask whoever sent it for a new one." },
  link_unavailable: { title: "This link isn't available now.", text: "Try again later." },
  too_many: { title: "Too many wrong passwords.", text: "Wait a while, then try again." },
};

export function PublicLinkPage({ code }: { code: string }) {
  const [info, setInfo] = useState<LinkInfo | null>(null);
  const [error, setError] = useState<{ code: string; message: string } | null>(null);
  const [path, setPath] = useState(hashPath);
  const load = useCallback(async () => {
    try {
      setInfo(await api.linkInfo(code));
      setError(null);
    } catch (e) {
      setError(e instanceof ApiError ? { code: e.code, message: e.message } : { code: "error", message: message(e) });
    }
  }, [code]);
  useEffect(() => {
    load();
  }, [load]);
  useEffect(() => {
    const onHash = () => setPath(hashPath());
    window.addEventListener("hashchange", onHash);
    return () => window.removeEventListener("hashchange", onHash);
  }, []);
  useEffect(() => {
    if (info) document.title = `${info.name} · TritonDrive`;
  }, [info]);

  let body;
  if (error?.code === "link_password") body = <PasswordForm code={code} onOpened={load} />;
  else if (error) {
    const w = why[error.code];
    body = (
      <Card>
        <div className="empty">
          <div className="tile-icon">
            <Link2Off size={22} aria-hidden />
          </div>
          <h3>{w?.title ?? "This link doesn't open."}</h3>
          <p>{w?.text ?? error.message}</p>
        </div>
      </Card>
    );
  } else if (!info)
    body = (
      <Card>
        <div className="card-body stack" style={{ gap: 12 }}>
          <Skeleton height={18} width="40%" />
          <Skeleton height={14} width="60%" />
        </div>
      </Card>
    );
  else if (info.dir) body = <LinkFolder code={code} info={info} path={path} />;
  else body = <LinkFile code={code} info={info} />;

  return (
    <div className="public-link">
      <header className="public-head">
        <Logo />
        <span className="brand-name">TritonDrive</span>
      </header>
      <main className="public-main">{body}</main>
    </div>
  );
}

function PasswordForm({ code, onOpened }: { code: string; onOpened: () => void }) {
  const [password, setPassword] = useState("");
  const act = useAction();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (await act.run(() => api.linkPassword(code, password))) onOpened();
  };
  return (
    <Card title="This link needs a password" subtitle="Whoever sent you the link has it.">
      <form className="card-body stack" style={{ gap: 12 }} onSubmit={submit}>
        <TextField label="Password" type="password" value={password} onChange={setPassword} required autoFocus autoComplete="off" />
        <ErrorBanner error={act.error} />
        <div>
          <Button type="submit" variant="primary" icon={KeyRound} loading={act.busy}>
            Open
          </Button>
        </div>
      </form>
    </Card>
  );
}

function save(url: string, as: string) {
  const a = document.createElement("a");
  a.href = url;
  a.download = as;
  a.click();
}

/** LinkFile shows the one file a link opens. */
function LinkFile({ code, info }: { code: string; info: LinkInfo }) {
  const place = { link: code };
  const [viewing, setViewing] = useState(false);
  const Icon = fileIcon(info.name);
  const files: Viewed[] = [{ name: info.name, path: "/", size: info.entry.size }];
  return (
    <Card>
      <div className="public-file">
        {thumbable(info.name) ? <Thumb src={api.thumbnailURL(place, "/", info.entry.modified)} icon={Icon} big /> : <Icon size={48} aria-hidden className="public-file-icon" />}
        <div className="stack" style={{ gap: 4, minWidth: 0 }}>
          <h1 className="public-title">{info.name}</h1>
          <div className="muted small">
            {formatBytes(info.entry.size)} · changed {formatAgo(info.entry.modified)}
          </div>
        </div>
        <div className="row" style={{ gap: 8, flexWrap: "wrap" }}>
          {previewKind(info.name) && (
            <Button icon={Eye} onClick={() => setViewing(true)}>
              Preview
            </Button>
          )}
          <Button variant="primary" icon={Download} onClick={() => save(api.downloadURL(place, "/"), info.name)}>
            Download
          </Button>
        </div>
      </div>
      {viewing && <FileViewer place={place} files={files} at={0} onMove={() => {}} onClose={() => setViewing(false)} />}
    </Card>
  );
}

/** LinkFolder lists a folder a link opens, or one in it. */
function LinkFolder({ code, info, path }: { code: string; info: LinkInfo; path: string }) {
  const place = { link: code };
  const [entries, setEntries] = useState<Entry[] | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [viewing, setViewing] = useState<number | null>(null);
  useEffect(() => {
    let live = true;
    setEntries(null);
    api.list(place, path).then(
      (es) => {
        if (!live) return;
        setEntries(es.filter((e) => !e.link_broken).sort((a, b) => (a.dir !== b.dir ? (a.dir ? -1 : 1) : a.name.localeCompare(b.name, undefined, { numeric: true, sensitivity: "base" }))));
        setError(null);
      },
      (e) => live && setError(message(e)),
    );
    return () => {
      live = false;
    };
  }, [code, path]);
  const parts = path.split("/").filter(Boolean);
  const here = parts.length ? parts[parts.length - 1] : info.name;
  const isDir = (e: Entry) => e.dir || !!e.link_dir;
  const files: Viewed[] = (entries ?? []).filter((e) => !isDir(e)).map((e) => ({ name: e.name, path: joinPath(path, e.name), size: e.size }));
  const open = (ev: MouseEvent, p: string) => {
    if (ev.ctrlKey || ev.metaKey || ev.shiftKey || ev.altKey) return;
    ev.preventDefault();
    setViewing(Math.max(0, files.findIndex((f) => f.path === p)));
  };
  return (
    <>
      <div className="spread public-folder-head">
        <div className="stack" style={{ gap: 6, minWidth: 0 }}>
          <nav className="crumbs" aria-label="Folder">
            <a href="#/" aria-current={parts.length === 0 ? "page" : undefined} className="row" style={{ gap: 5, display: "inline-flex" }}>
              <FolderOpen size={13} aria-hidden />
              {info.name}
            </a>
            {parts.map((p, i) => (
              <span key={i} className="row" style={{ gap: 4, display: "inline-flex" }}>
                <ChevronRight size={14} aria-hidden />
                <a href={"#/" + parts.slice(0, i + 1).map(encodeURIComponent).join("/")} aria-current={i === parts.length - 1 ? "page" : undefined}>
                  {p}
                </a>
              </span>
            ))}
          </nav>
          <h1 className="public-title">{here}</h1>
        </div>
        <Button variant="primary" icon={Download} onClick={() => save(api.zipURL(place, path), `${here}.zip`)} disabled={!entries?.length}>
          Download all
        </Button>
      </div>
      <Card>
        <ErrorBanner error={error} />
        {!entries && !error && (
          <div className="card-body stack" style={{ gap: 14 }}>
            {[0, 1, 2].map((i) => (
              <Skeleton key={i} height={14} width={`${70 - i * 10}%`} />
            ))}
          </div>
        )}
        {entries?.length === 0 && (
          <div className="empty">
            <h3>This folder is empty.</h3>
          </div>
        )}
        {!!entries?.length && (
          <div className="table-wrap">
            <table className="files">
              <thead>
                <tr>
                  <th>Name</th>
                  <th className="hide-sm">Size</th>
                  <th className="hide-sm">Modified</th>
                  <th />
                </tr>
              </thead>
              <tbody>
                {entries.map((e) => {
                  const p = joinPath(path, e.name);
                  const Icon = isDir(e) ? Folder : fileIcon(e.name);
                  return (
                    <tr key={e.name}>
                      <td style={{ maxWidth: 0, width: "60%" }}>
                        {isDir(e) ? (
                          <a className="file-name dir" href={"#" + p.split("/").map(encodeURIComponent).join("/")}>
                            <Icon size={18} aria-hidden />
                            <span className="truncate">{e.name}</span>
                          </a>
                        ) : (
                          <a className="file-name" href={api.downloadURL(place, p)} download={e.name} onClick={(ev) => open(ev, p)}>
                            {thumbable(e.name) ? <Thumb src={api.thumbnailURL(place, p, e.modified)} icon={Icon} /> : <Icon size={18} aria-hidden />}
                            <span className="truncate">{e.name}</span>
                          </a>
                        )}
                        <div className="muted small show-sm">{isDir(e) ? "Folder" : formatBytes(e.size)}</div>
                      </td>
                      <td className="muted nowrap hide-sm">{isDir(e) ? "—" : formatBytes(e.size)}</td>
                      <td className="muted nowrap hide-sm" title={formatTime(e.modified)}>
                        {formatAgo(e.modified)}
                      </td>
                      <td className="actions-cell">
                        <Button
                          size="sm"
                          variant="ghost"
                          icon={Download}
                          aria-label={isDir(e) ? `Download ${e.name} as a zip` : `Download ${e.name}`}
                          onClick={() => (isDir(e) ? save(api.zipURL(place, p), `${e.name}.zip`) : save(api.downloadURL(place, p), e.name))}
                        />
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </Card>
      {viewing !== null && files.length > 0 && <FileViewer place={place} files={files} at={viewing} onMove={setViewing} onClose={() => setViewing(null)} />}
    </>
  );
}

