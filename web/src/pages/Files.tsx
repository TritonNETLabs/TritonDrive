import { type DragEvent, type FormEvent, type MouseEvent, useEffect, useMemo, useRef, useState } from "react";
import {
  ArrowDown,
  ArrowUp,
  ChevronRight,
  Copy,
  Database,
  Download,
  File as FileGeneric,
  FileArchive,
  FileAudio,
  FileCode,
  FileImage,
  FileSpreadsheet,
  FileText,
  FileSymlink,
  FileVideo,
  Folder,
  FolderInput,
  FolderOpen,
  FolderPlus,
  FolderSymlink,
  FolderUp,
  KeyRound,
  LayoutGrid,
  Link2,
  Link2Off,
  List,
  Lock,
  type LucideIcon,
  Pencil,
  Replace,
  RotateCcw,
  Search,
  SkipForward,
  Trash2,
  Upload,
  X,
} from "lucide-react";
import { api, ApiError, type Entry, type Exists, type Found, type Place } from "../api";
import { Alert, Badge, Button, Card, Checkbox, Confirm, ErrorBanner, Menu, message, Modal, PageHeader, Skeleton, TextField, useAction, useLoad, useToast } from "../components";
import { formatAgo, formatBytes, formatTime, joinPath } from "../format";
import { fromDropped, fromPicked, type Upload as Item, uploadFile } from "../uploads";
import { CopyDialog, CopyJobs } from "./CopyDialog";
import { FileViewer, type Viewed } from "./FileViewer";
import { ShareLinkDialog } from "./Links";
import { MoveDialog } from "./MoveDialog";
import { PermissionsDialog } from "./Permissions";
import { filesHref, RestoreDialog, snapshotLabel } from "./Snapshots";
import { trashHref } from "./Trash";
import { OpenVolume } from "./Volumes";

/** myFilesHref links to a folder of one of the signed-in user's shares. */
export function myFilesHref(share: string, path: string) {
  return `#/my/${encodeURIComponent(share)}?path=${encodeURIComponent(path)}`;
}

const kinds: [RegExp, LucideIcon][] = [
  [/\.(jpe?g|png|gif|webp|heic|bmp|svg|tiff?|raw|cr2|nef)$/i, FileImage],
  [/\.(mp4|mkv|mov|avi|webm|m4v|wmv)$/i, FileVideo],
  [/\.(mp3|flac|wav|m4a|aac|ogg|opus)$/i, FileAudio],
  [/\.(zip|tar|gz|tgz|bz2|xz|7z|rar|zst)$/i, FileArchive],
  [/\.(xlsx?|csv|ods|numbers)$/i, FileSpreadsheet],
  [/\.(js|ts|tsx|jsx|go|py|rs|java|c|cpp|h|cs|rb|php|sh|json|ya?ml|toml|html|css|sql)$/i, FileCode],
  [/\.(txt|md|pdf|docx?|odt|rtf|pages|log)$/i, FileText],
];

export function fileIcon(name: string): LucideIcon {
  return kinds.find(([re]) => re.test(name))?.[1] ?? FileGeneric;
}

/** thumbable says whether a file may have a thumbnail: the pictures the
 * node makes them for (ADR-0062). */
export const thumbable = (name: string) => /\.(jpe?g|jpe|png|gif|webp|bmp)$/i.test(name);

/** Thumb shows a picture's thumbnail, or its icon while it has none. */
export function Thumb({ src, icon: Icon, big }: { src: string; icon: LucideIcon; big?: boolean }) {
  const [failed, setFailed] = useState<string | null>(null);
  if (failed === src) return <Icon size={big ? 48 : 18} aria-hidden />;
  return <img className={big ? "thumb big" : "thumb"} src={src} alt="" loading="lazy" decoding="async" onError={() => setFailed(src)} />;
}

/** The file browser shows a list, or a grid of thumbnails; the choice is kept. */
type View = "list" | "grid";
const viewKey = "tritondrive.files.view";
const storedView = (): View => {
  try {
    return localStorage.getItem(viewKey) === "grid" ? "grid" : "list";
  } catch {
    return "list";
  }
};

/** opensAsFolder: a folder, or a link to one, which lists through it. */
const opensAsFolder = (e: Entry) => e.dir || !!e.link_dir;

function entryIcon(e: Entry): LucideIcon {
  if (e.link !== undefined) return e.link_broken ? Link2Off : e.link_dir ? FolderSymlink : FileSymlink;
  return e.dir ? Folder : fileIcon(e.name);
}

type SortKey = "name" | "size" | "modified";

/** A question an upload asks: a file of its name is there. */
interface Asking {
  name: string;
  /** How many files are still to go after it. */
  left: number;
  answer: (choice: Exists | null, forAll: boolean) => void;
}

/** Files browses a volume: list, search, preview, upload files and
 * folders (button or drag and drop), download one file or a zip, new
 * folder, rename, move and delete to the trash, one entry or several
 * ticked. Given a snapshot, it browses that snapshot read-only, and
 * restores from it. Given a share instead, it browses that share of the
 * signed-in user's, as them (ADR-0051): no snapshots, owners or
 * permissions, and no changes where they may only read. */
export function Files({ volume = "", share, path, snapshot }: { volume?: string; share?: string; path: string; snapshot?: number }) {
  const mine = share !== undefined;
  const place: Place = mine ? { share } : volume;
  const name = mine ? share : volume;
  const href = (p: string, snap?: number) => (mine ? myFilesHref(share, p) : filesHref(volume, p, snap));
  // A private volume that is locked refuses its files (ADR-0045).
  const [locked, setLocked] = useState(false);
  const [opening, setOpening] = useState(false);
  const list = useLoad(async () => {
    try {
      const out = await api.list(place, path, snapshot);
      setLocked(false);
      return out;
    } catch (e) {
      setLocked(e instanceof ApiError && e.code === "volume_locked");
      throw e;
    }
  }, [volume, share, path, snapshot]);
  const snaps = useLoad(async () => (mine ? null : await api.snapshots(volume)), [volume, mine]);
  // The share's access says whether its user may change it.
  const mineShare = useLoad(async () => (mine ? ((await api.myShares()).find((s) => s.name === share) ?? null) : null), [share]);
  const writable = !mine || (mineShare.data?.access[0]?.writable ?? false);
  const changes = writable && !snapshot;
  // Public links (ADR-0061): an administrator's while they're on; a
  // share's users' where the share allows them.
  const linksOn = useLoad(async () => (mine ? false : (await api.linksSetting()).on), [mine]);
  const canLink = !snapshot && (mine ? !!mineShare.data?.links : !!linksOn.data);
  const choose = (v: View) => {
    setView(v);
    try {
      localStorage.setItem(viewKey, v);
    } catch {
      /* private browsing: the choice lasts this page only */
    }
  };
  const act = useAction();
  const toast = useToast();
  const [uploads, setUploads] = useState<{ name: string; progress: number }[]>([]);
  const [asking, setAsking] = useState<Asking | null>(null);
  const sticky = useRef<{ choice: Exists | null } | null>(null);
  const [mkdir, setMkdir] = useState(false);
  const [renaming, setRenaming] = useState<Entry | null>(null);
  const [deleting, setDeleting] = useState<Entry[] | null>(null);
  const [moving, setMoving] = useState<string[] | null>(null);
  const [copying, setCopying] = useState<string[] | null>(null);
  const [sharing, setSharing] = useState<Entry | null>(null);
  // Copies to another volume started here, followed once they end (ADR-0062).
  const [jobs, setJobs] = useState<string[]>([]);
  const [view, setView] = useState<View>(storedView);
  const [restoring, setRestoring] = useState<{ path: string; dir: boolean } | null>(null);
  const [permissions, setPermissions] = useState<Entry | null>(null);
  const [viewing, setViewing] = useState<{ files: Viewed[]; at: number } | null>(null);
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [query, setQuery] = useState("");
  const [found, setFound] = useState<{ q: string; results: Found[]; more: boolean } | null>(null);
  const [over, setOver] = useState(false);
  const [sort, setSort] = useState<{ key: SortKey; desc: boolean }>({ key: "name", desc: false });
  const picker = useRef<HTMLInputElement>(null);
  const folderPicker = useRef<HTMLInputElement | null>(null);

  // Another folder starts with nothing ticked and no search.
  useEffect(() => {
    setSelected(new Set());
    setFound(null);
    setQuery("");
  }, [path, snapshot]);

  const parts = path.split("/").filter(Boolean);
  const here = parts.length ? parts[parts.length - 1] : name;
  const snap = snapshot ? snaps.data?.snapshots.find((s) => s.id === snapshot) : undefined;
  const versions = snaps.data?.snapshots ?? [];

  // A failed load shows no listing: not the last folder's, kept from before.
  const shown = list.error ? null : list.data;
  const entries = useMemo(() => {
    const items = [...(shown ?? [])];
    const dir = sort.desc ? -1 : 1;
    items.sort((a, b) => {
      if (opensAsFolder(a) !== opensAsFolder(b)) return opensAsFolder(a) ? -1 : 1; // folders first
      const c =
        sort.key === "size" ? a.size - b.size : sort.key === "modified" ? a.modified.localeCompare(b.modified) : a.name.localeCompare(b.name, undefined, { numeric: true, sensitivity: "base" });
      return c * dir;
    });
    return items;
  }, [shown, sort]);
  const ticked = entries.filter((e) => selected.has(e.name));
  const viewable = (es: Entry[], dirOf: (e: Entry) => string): Viewed[] =>
    es.filter((e) => !opensAsFolder(e) && !e.link_broken).map((e) => ({ name: e.name, path: joinPath(dirOf(e), e.name), size: e.size }));

  /** ask asks what to do where a file of an upload's name is, unless a
   * choice was made for all. */
  const ask = (name: string, left: number) => (): Promise<Exists | null> => {
    if (sticky.current) return Promise.resolve(sticky.current.choice);
    return new Promise((resolve) =>
      setAsking({
        name,
        left,
        answer: (choice, forAll) => {
          if (forAll) sticky.current = { choice };
          setAsking(null);
          resolve(choice);
        },
      }),
    );
  };

  /** upload makes the folders, then uploads the files, one by one. */
  const upload = async (items: Item[]) => {
    sticky.current = null;
    act.setError(null);
    const files = items.filter((i) => i.file);
    try {
      for (const d of items.filter((i) => !i.file)) await api.mkdir(place, joinPath(path, d.path));
    } catch (e) {
      act.setError(message(e));
      list.reload();
      return;
    }
    let done = 0;
    let skipped = 0;
    const failed: string[] = [];
    for (const [i, it] of files.entries()) {
      setUploads((u) => [...u, { name: it.path, progress: 0 }]);
      try {
        const r = await uploadFile(place, joinPath(path, it.path), it.file!, ask(it.path, files.length - i - 1), (p) =>
          setUploads((u) => u.map((x) => (x.name === it.path ? { ...x, progress: p } : x))),
        );
        if (r === "done") done++;
        else skipped++;
      } catch (e) {
        failed.push(`${it.path}: ${message(e)}`);
      }
      setUploads((u) => u.filter((x) => x.name !== it.path));
    }
    if (failed.length) act.setError(failed.length === 1 ? `Couldn't upload ${failed[0]}` : `Couldn't upload ${failed.length} files. ${failed.join(" · ")}`);
    if (done > 0) toast("ok", done === 1 && files.length === 1 ? `Uploaded ${files[0].path}` : `Uploaded ${done} files${skipped ? `, skipped ${skipped}` : ""}`);
    else if (skipped > 0) toast("info", skipped === 1 ? "Skipped 1 file" : `Skipped ${skipped} files`);
    list.reload();
  };
  const onPick = (e: React.ChangeEvent<HTMLInputElement>) => {
    const files = Array.from(e.target.files ?? []);
    e.target.value = "";
    upload(files.map((f) => ({ path: f.name, file: f })));
  };
  const onPickFolder = (e: React.ChangeEvent<HTMLInputElement>) => {
    const files = Array.from(e.target.files ?? []);
    e.target.value = "";
    if (files.length) upload(fromPicked(files));
  };
  const onDrop = (e: DragEvent) => {
    e.preventDefault();
    setOver(false);
    fromDropped(e.dataTransfer).then((items) => {
      if (items.length) upload(items);
    });
  };
  const save = (url: string, as: string) => {
    const a = document.createElement("a");
    a.href = url;
    a.download = as;
    a.click();
  };
  const download = (e: Entry) =>
    opensAsFolder(e) ? save(api.zipURL(place, joinPath(path, e.name), [], snapshot), `${e.name}.zip`) : save(api.downloadURL(place, joinPath(path, e.name), snapshot), e.name);
  const downloadTicked = () => {
    if (ticked.length === 1) download(ticked[0]);
    else save(api.zipURL(place, path, ticked.map((e) => e.name), snapshot), `${here}.zip`);
  };
  /** open shows a file: a click on its name previews it; with a modifier key the browser does as it does with links. */
  const open = (ev: MouseEvent, files: Viewed[], p: string) => {
    if (ev.ctrlKey || ev.metaKey || ev.shiftKey || ev.altKey) return;
    ev.preventDefault();
    setViewing({ files, at: Math.max(0, files.findIndex((f) => f.path === p)) });
  };
  const search = async (e: FormEvent) => {
    e.preventDefault();
    const q = query.trim();
    if (!q) {
      setFound(null);
      return;
    }
    await act.run(async () => {
      const r = await api.search(place, path, q, snapshot);
      setFound({ q, ...r });
    });
  };
  const tick = (n: string, on: boolean) =>
    setSelected((s) => {
      const t = new Set(s);
      if (on) t.add(n);
      else t.delete(n);
      return t;
    });
  /** itemsFor is what an entry's menu offers. */
  const itemsFor = (e: Entry, p: string) =>
    snapshot
      ? [
          !e.link_broken && { label: opensAsFolder(e) ? "Download as zip" : "Download", icon: Download, onSelect: () => download(e) },
          !!snap && { label: "Restore", icon: RotateCcw, onSelect: () => setRestoring({ path: p, dir: e.dir }) },
          !!snap && { label: "Copy to…", icon: Copy, onSelect: () => setCopying([e.name]) },
          { label: "Permissions", icon: Lock, onSelect: () => setPermissions(e) },
        ]
      : [
          !e.link_broken && { label: opensAsFolder(e) ? "Download as zip" : "Download", icon: Download, onSelect: () => download(e) },
          canLink && !e.link_broken && { label: "Share link…", icon: Link2, onSelect: () => setSharing(e) },
          writable && { label: "Rename", icon: Pencil, onSelect: () => setRenaming(e) },
          writable && { label: "Move to…", icon: FolderInput, onSelect: () => setMoving([e.name]) },
          writable && { label: "Copy to…", icon: Copy, onSelect: () => setCopying([e.name]) },
          !mine && { label: "Permissions", icon: Lock, onSelect: () => setPermissions(e) },
          writable && { label: "Delete", icon: Trash2, danger: true, onSelect: () => setDeleting([e]) },
        ];
  const sortBy = (key: SortKey) => setSort((s) => ({ key, desc: s.key === key ? !s.desc : false }));
  const SortHead = ({ k, children, className }: { k: SortKey; children: string; className?: string }) => (
    <th className={className} aria-sort={sort.key === k ? (sort.desc ? "descending" : "ascending") : "none"}>
      <button className="sort" onClick={() => sortBy(k)}>
        {children}
        {sort.key === k && (sort.desc ? <ArrowDown size={12} aria-hidden /> : <ArrowUp size={12} aria-hidden />)}
      </button>
    </th>
  );
  const files = viewable(entries, () => path);

  return (
    <>
      <PageHeader
        eyebrow={
          <nav className="crumbs" aria-label="Breadcrumb">
            {mine ? <a href="#/">My shares</a> : <a href="#/volumes">Volumes</a>}
            <ChevronRight size={14} aria-hidden />
            <a href={href("/", snapshot)} aria-current={parts.length === 0 ? "page" : undefined} className="row" style={{ gap: 5, display: "inline-flex" }}>
              {mine ? <FolderOpen size={13} aria-hidden /> : <Database size={13} aria-hidden />}
              {name}
            </a>
            {parts.map((p, i) => (
              <span key={i} className="row" style={{ gap: 4, display: "inline-flex" }}>
                <ChevronRight size={14} aria-hidden />
                <a href={href("/" + parts.slice(0, i + 1).join("/"), snapshot)} aria-current={i === parts.length - 1 ? "page" : undefined}>
                  {p}
                </a>
              </span>
            ))}
          </nav>
        }
        title={here}
        actions={
          <>
            {(versions.length > 0 || snapshot) && (
              <select
                className="input"
                aria-label="Version"
                style={{ width: "auto", maxWidth: 260 }}
                value={snapshot ?? ""}
                onChange={(e) => {
                  window.location.hash = href(path, Number(e.target.value) || undefined);
                }}
              >
                <option value="">Current files</option>
                {versions.map((s) => (
                  <option key={s.id} value={s.id}>
                    {formatTime(s.created)} · {snapshotLabel(s)}
                  </option>
                ))}
              </select>
            )}
            {snapshot ? (
              <Button variant="primary" icon={RotateCcw} disabled={!snap} onClick={() => setRestoring({ path, dir: true })}>
                {parts.length === 0 ? "Restore volume" : "Restore folder"}
              </Button>
            ) : writable ? (
              <>
                <Button icon={FolderPlus} onClick={() => setMkdir(true)} disabled={locked}>
                  New folder
                </Button>
                <Button icon={FolderUp} onClick={() => folderPicker.current?.click()} disabled={locked}>
                  Upload folder
                </Button>
                <Button variant="primary" icon={Upload} onClick={() => picker.current?.click()} disabled={locked}>
                  Upload files
                </Button>
                <input ref={picker} type="file" multiple hidden onChange={onPick} data-testid="upload" />
                <input
                  ref={(el) => {
                    folderPicker.current = el;
                    el?.setAttribute("webkitdirectory", "");
                  }}
                  type="file"
                  multiple
                  hidden
                  onChange={onPickFolder}
                  data-testid="upload-folder"
                />
              </>
            ) : (
              mineShare.data && <Badge tone="neutral">Read only</Badge>
            )}
          </>
        }
      />
      {snapshot && (
        <Alert
          tone="info"
          title={snap ? `Snapshot of ${formatTime(snap.created)}` : "Snapshot"}
          action={
            <a href={href(path)} className="btn sm">
              Back to current files
            </a>
          }
        >
          Read-only: you can download files, or restore them to the volume.
        </Alert>
      )}
      {locked && (
        <Alert
          tone="warn"
          title={mine ? "This share is locked" : "This volume is locked"}
          action={
            <Button size="sm" icon={KeyRound} onClick={() => setOpening(true)}>
              Open
            </Button>
          }
        >
          {mine
            ? "Its files are private: they're refused until you, or someone else who uses them, opens them with a password."
            : "It is private: its files are refused until one of its members or an administrator opens it."}
        </Alert>
      )}
      <ErrorBanner error={act.error ?? (locked ? null : list.error)} />
      <div
        className={`dropzone${over ? " over" : ""}`}
        data-drop={`Drop to upload to ${here}`}
        onDragOver={(e) => {
          if (!changes) return;
          e.preventDefault();
          setOver(true);
        }}
        onDragLeave={(e) => {
          if (!e.currentTarget.contains(e.relatedTarget as Node)) setOver(false);
        }}
        onDrop={changes ? onDrop : undefined}
      >
        <Card>
          {!locked && (shown || found) && (
            <div className="files-bar">
              {ticked.length > 0 && !found ? (
                <div className="row" style={{ gap: 8 }} role="toolbar" aria-label="Ticked">
                  <strong className="small">{ticked.length} selected</strong>
                  <Button size="sm" icon={Download} onClick={downloadTicked}>
                    Download
                  </Button>
                  {changes && (
                    <Button size="sm" icon={FolderInput} onClick={() => setMoving(ticked.map((e) => e.name))}>
                      Move to…
                    </Button>
                  )}
                  {writable && (!snapshot || !!snap) && (
                    <Button size="sm" icon={Copy} onClick={() => setCopying(ticked.map((e) => e.name))}>
                      Copy to…
                    </Button>
                  )}
                  {changes && (
                    <Button size="sm" variant="danger" icon={Trash2} onClick={() => setDeleting(ticked)}>
                      Delete
                    </Button>
                  )}
                  <Button size="sm" variant="ghost" icon={X} onClick={() => setSelected(new Set())}>
                    Clear
                  </Button>
                </div>
              ) : (
                <form className="search" role="search" onSubmit={search}>
                  <Search size={15} aria-hidden />
                  <input className="input" type="search" placeholder={`Search in ${here}`} aria-label="Search by name" value={query} onChange={(e) => setQuery(e.target.value)} />
                </form>
              )}
              <div className="row" style={{ gap: 6 }}>
                {!found && (
                  <div className="seg" role="group" aria-label="Show as">
                    <Button size="sm" variant="ghost" icon={List} aria-label="List" aria-pressed={view === "list"} onClick={() => choose("list")} />
                    <Button size="sm" variant="ghost" icon={LayoutGrid} aria-label="Grid" aria-pressed={view === "grid"} onClick={() => choose("grid")} />
                  </div>
                )}
                {!snapshot && (
                  <a className="btn sm ghost" href={trashHref(mine ? { share } : { volume })}>
                    <Trash2 size={14} aria-hidden />
                    Trash
                  </a>
                )}
              </div>
            </div>
          )}
          {found && (
            <SearchResults
              found={found}
              here={here}
              href={(p) => href(p, snapshot)}
              onClear={() => {
                setFound(null);
                setQuery("");
              }}
              onOpen={(ev, f) => {
                const fs = viewable(found.results, (e) => (e as Found).folder);
                open(ev, fs, joinPath(f.folder, f.name));
              }}
              link={(f) => api.downloadURL(place, joinPath(f.folder, f.name), snapshot)}
            />
          )}
          {!found && !list.data && !list.error && (
            <div className="card-body stack" style={{ gap: 14 }}>
              {[0, 1, 2, 3].map((i) => (
                <Skeleton key={i} height={14} width={`${70 - i * 10}%`} />
              ))}
            </div>
          )}
          {!found && shown && shown.length === 0 && (
            <div className="empty">
              <div className="tile-icon">
                <FolderOpen size={22} aria-hidden />
              </div>
              <h3>{snapshot ? "This folder was empty." : "This folder is empty."}</h3>
              {changes && (
                <>
                  <p>Drop files or folders here, or upload them.</p>
                  <div className="actions">
                    <Button icon={Upload} onClick={() => picker.current?.click()}>
                      Upload files
                    </Button>
                  </div>
                </>
              )}
            </div>
          )}
          {!found && entries.length > 0 && view === "grid" && (
            <ul className="files-grid" aria-label={`In ${here}`}>
              {entries.map((e) => {
                const Icon = entryIcon(e);
                const p = joinPath(path, e.name);
                const art = thumbable(e.name) && e.link === undefined ? <Thumb src={api.thumbnailURL(place, p, e.modified, snapshot)} icon={Icon} big /> : <Icon size={40} aria-hidden />;
                const label = (
                  <>
                    <span className="tile-art">{art}</span>
                    <span className="tile-name" title={e.name}>
                      {e.name}
                    </span>
                    <span className="tile-meta">{opensAsFolder(e) ? "Folder" : e.link !== undefined ? `Link to ${e.link}` : formatBytes(e.size)}</span>
                  </>
                );
                return (
                  <li key={e.name} className={`tile${selected.has(e.name) ? " ticked" : ""}${opensAsFolder(e) ? " dir" : ""}`}>
                    <input type="checkbox" className="tile-check" aria-label={`Select ${e.name}`} checked={selected.has(e.name)} onChange={(ev) => tick(e.name, ev.target.checked)} />
                    {e.link_broken ? (
                      <span className="tile-link" title={`Link to ${e.link}, which leads nowhere in this volume`}>
                        {label}
                      </span>
                    ) : opensAsFolder(e) ? (
                      <a className="tile-link" href={href(p, snapshot)}>
                        {label}
                      </a>
                    ) : (
                      <a className="tile-link" href={api.downloadURL(place, p, snapshot)} download={e.name} onClick={(ev) => open(ev, files, p)}>
                        {label}
                      </a>
                    )}
                    {(!mine || writable || !e.link_broken) && (
                      <div className="tile-menu">
                        <Menu label={`Actions for ${e.name}`} items={itemsFor(e, p)} />
                      </div>
                    )}
                  </li>
                );
              })}
            </ul>
          )}
          {!found && entries.length > 0 && view === "list" && (
            <div className="table-wrap">
              <table className="files">
                <thead>
                  <tr>
                    <th className="select-cell">
                      <input
                        type="checkbox"
                        aria-label="Select all"
                        checked={ticked.length === entries.length}
                        ref={(el) => {
                          if (el) el.indeterminate = ticked.length > 0 && ticked.length < entries.length;
                        }}
                        onChange={(e) => setSelected(e.target.checked ? new Set(entries.map((x) => x.name)) : new Set())}
                      />
                    </th>
                    <SortHead k="name">Name</SortHead>
                    <SortHead k="size" className="hide-sm">
                      Size
                    </SortHead>
                    <SortHead k="modified" className="hide-sm">
                      Modified
                    </SortHead>
                    {!mine && <th className="hide-sm">Owner</th>}
                    <th />
                  </tr>
                </thead>
                <tbody>
                  {entries.map((e) => {
                    const Icon = entryIcon(e);
                    const isLink = e.link !== undefined;
                    const p = joinPath(path, e.name);
                    return (
                      <tr key={e.name} className={selected.has(e.name) ? "ticked" : undefined}>
                        <td className="select-cell">
                          <input type="checkbox" aria-label={`Select ${e.name}`} checked={selected.has(e.name)} onChange={(ev) => tick(e.name, ev.target.checked)} />
                        </td>
                        <td style={{ maxWidth: 0, width: "60%" }}>
                          {e.link_broken ? (
                            <span className="file-name" title={`Link to ${e.link}, which leads nowhere in this volume`}>
                              <Icon size={18} aria-hidden />
                              <span className="truncate">{e.name}</span>
                            </span>
                          ) : opensAsFolder(e) ? (
                            <a className="file-name dir" href={href(p, snapshot)}>
                              <Icon size={18} aria-hidden />
                              <span className="truncate">{e.name}</span>
                            </a>
                          ) : (
                            <a className="file-name" href={api.downloadURL(place, p, snapshot)} download={e.name} onClick={(ev) => open(ev, files, p)}>
                              {thumbable(e.name) && !isLink ? <Thumb src={api.thumbnailURL(place, p, e.modified, snapshot)} icon={Icon} /> : <Icon size={18} aria-hidden />}
                              <span className="truncate">{e.name}</span>
                            </a>
                          )}
                          {isLink && (
                            <span className="link-target muted truncate" title={e.link}>
                              → {e.link}
                            </span>
                          )}
                        </td>
                        <td className="muted nowrap hide-sm">{e.dir || isLink ? "—" : formatBytes(e.size)}</td>
                        <td className="muted nowrap hide-sm" title={formatTime(e.modified)}>
                          {formatAgo(e.modified)}
                        </td>
                        {!mine && (
                          <td className="muted nowrap hide-sm" title={e.group ? `Group ${e.group}` : undefined}>
                            {e.owner ?? "—"}
                            {e.acl && <Lock size={12} aria-label="Has permissions of its own" style={{ marginLeft: 6, verticalAlign: "-1px" }} />}
                          </td>
                        )}
                        <td className="actions-cell">
                          {(!mine || writable || !e.link_broken) && (
                            <Menu label={`Actions for ${e.name}`} items={itemsFor(e, p)} />
                          )}
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          )}
        </Card>
      </div>
      {uploads.length > 0 && (
        <div className="uploads card" role="status" aria-live="polite">
          <div className="card-head">
            <h2 className="row" style={{ gap: 8 }}>
              <Upload size={16} aria-hidden />
              Uploading {uploads.length} file{uploads.length === 1 ? "" : "s"}
            </h2>
          </div>
          {uploads.map((u) => (
            <div key={u.name} className="upload-row">
              <div className="spread small" style={{ marginBottom: 6 }}>
                <span className="truncate">Uploading {u.name}…</span>
                <span className="muted">{Math.round(u.progress * 100)}%</span>
              </div>
              <div className="progress">
                <span style={{ width: `${u.progress * 100}%` }} />
              </div>
            </div>
          ))}
        </div>
      )}
      {!mine && shown && <CopyJobs volume={volume} started={jobs} onClose={() => setJobs([])} />}
      {asking && <ReplaceDialog asking={asking} />}
      {viewing && <FileViewer place={place} files={viewing.files} at={viewing.at} snapshot={snapshot} onMove={(at) => setViewing({ ...viewing, at })} onClose={() => setViewing(null)} />}
      {mkdir && (
        <NameDialog
          title="New folder"
          label="Folder name"
          icon={FolderPlus}
          initial=""
          onClose={() => setMkdir(false)}
          onSave={async (name) => {
            await api.mkdir(place, joinPath(path, name));
            toast("ok", `Folder “${name}” created`);
            list.reload();
          }}
        />
      )}
      {renaming && (
        <NameDialog
          title={`Rename ${renaming.name}`}
          label="New name"
          icon={Pencil}
          initial={renaming.name}
          onClose={() => setRenaming(null)}
          onSave={async (name) => {
            await api.move(place, joinPath(path, renaming.name), joinPath(path, name));
            toast("ok", `Renamed to ${name}`);
            list.reload();
          }}
        />
      )}
      {moving && (
        <MoveDialog
          place={place}
          root={name}
          from={path}
          names={moving}
          onClose={() => setMoving(null)}
          onMoved={(moved, failed) => {
            if (failed.length) act.setError(`Couldn't move ${failed.join(" · ")}`);
            if (moved > 0) toast("ok", moved === 1 ? `Moved ${moving.length === 1 ? moving[0] : "1 item"}` : `Moved ${moved} items`);
            setSelected(new Set());
            list.reload();
          }}
        />
      )}
      {copying && (
        <CopyDialog
          place={place}
          root={name}
          from={path}
          names={copying}
          snapshot={snapshot}
          otherVolumes={!mine}
          onClose={() => setCopying(null)}
          onCopied={(copied, failed) => {
            if (failed.length) act.setError(`Couldn't copy ${failed.join(" · ")}`);
            if (copied.length > 0) toast("ok", copied.length === 1 ? `Copied to ${copied[0]}` : `Copied ${copied.length} items`);
            setSelected(new Set());
            list.reload();
          }}
          onJob={(job) => {
            setJobs((js) => [...js, job.id]);
            setSelected(new Set());
            toast("info", `Copying to volume ${job.to}`, "It goes on in the background; follow it below.");
          }}
        />
      )}
      {sharing && <ShareLinkDialog place={place} path={joinPath(path, sharing.name)} name={sharing.name} dir={opensAsFolder(sharing)} onClose={() => setSharing(null)} />}
      {deleting && (
        <DeleteDialog
          place={place}
          path={path}
          entries={deleting}
          onClose={() => setDeleting(null)}
          onDone={() => {
            setSelected(new Set());
            list.reload();
          }}
        />
      )}
      {permissions && (
        <PermissionsDialog
          volume={volume}
          path={joinPath(path, permissions.name)}
          dir={permissions.dir}
          snapshot={snapshot}
          onClose={() => {
            setPermissions(null);
            list.reload();
          }}
        />
      )}
      {restoring && snap && <RestoreDialog volume={volume} snapshot={snap} path={restoring.path} dir={restoring.dir} onClose={() => setRestoring(null)} />}
      {opening && (
        <OpenVolume
          {...(mine ? { share } : { volume })}
          onClose={() => setOpening(false)}
          onOpened={() => {
            list.reload();
            snaps.reload();
          }}
        />
      )}
    </>
  );
}

/** SearchResults lists what a search found, each with its folder. */
function SearchResults({
  found,
  here,
  href,
  link,
  onOpen,
  onClear,
}: {
  found: { q: string; results: Found[]; more: boolean };
  here: string;
  href: (p: string) => string;
  link: (f: Found) => string;
  onOpen: (ev: MouseEvent, f: Found) => void;
  onClear: () => void;
}) {
  return (
    <>
      <div className="spread card-body" style={{ paddingBottom: 8 }}>
        <span className="small" role="status">
          {found.results.length === 0
            ? `Nothing named like “${found.q}” in ${here}.`
            : `${found.more ? "The first " : ""}${found.results.length} found for “${found.q}” in ${here}${found.more ? ". Add words to narrow it down." : "."}`}
        </span>
        <Button size="sm" variant="ghost" icon={X} onClick={onClear}>
          Clear search
        </Button>
      </div>
      {found.results.length > 0 && (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>Name</th>
                <th className="hide-sm">Folder</th>
                <th className="hide-sm">Size</th>
                <th className="hide-sm">Modified</th>
              </tr>
            </thead>
            <tbody>
              {found.results.map((f) => {
                const Icon = entryIcon(f);
                const p = joinPath(f.folder, f.name);
                return (
                  <tr key={p}>
                    <td style={{ maxWidth: 0, width: "45%" }}>
                      {opensAsFolder(f) ? (
                        <a className="file-name dir" href={href(p)}>
                          <Icon size={18} aria-hidden />
                          <span className="truncate">{f.name}</span>
                        </a>
                      ) : (
                        <a className="file-name" href={link(f)} download={f.name} onClick={(ev) => onOpen(ev, f)}>
                          <Icon size={18} aria-hidden />
                          <span className="truncate">{f.name}</span>
                        </a>
                      )}
                      <div className="muted small show-sm truncate">in {f.folder}</div>
                    </td>
                    <td className="muted hide-sm truncate" style={{ maxWidth: 0, width: "30%" }}>
                      <a href={href(f.folder)}>{f.folder}</a>
                    </td>
                    <td className="muted nowrap hide-sm">{f.dir ? "—" : formatBytes(f.size)}</td>
                    <td className="muted nowrap hide-sm" title={formatTime(f.modified)}>
                      {formatAgo(f.modified)}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}

/** ReplaceDialog asks what to do with an upload whose name is taken. */
function ReplaceDialog({ asking }: { asking: Asking }) {
  const [forAll, setForAll] = useState(false);
  return (
    <Modal title={`“${asking.name}” is already here`} description="Replace it, keep both, or skip this file?" icon={Copy} onClose={() => asking.answer(null, false)}>
      <div className="modal-body muted small">A file you replace goes to the trash, where you can restore it for 30 days. Keep both uploads this one with a number after its name.</div>
      {asking.left > 0 && (
        <div className="modal-body" style={{ paddingTop: 0 }}>
          <Checkbox label="Do the same for every other file already here" checked={forAll} onChange={setForAll} />
        </div>
      )}
      <div className="modal-foot">
        <Button icon={SkipForward} onClick={() => asking.answer(null, forAll)}>
          Skip
        </Button>
        <Button icon={Copy} onClick={() => asking.answer("keep", forAll)}>
          Keep both
        </Button>
        <Button variant="primary" icon={Replace} onClick={() => asking.answer("replace", forAll)}>
          Replace
        </Button>
      </div>
    </Modal>
  );
}

/** DeleteDialog moves entries to the trash, after asking. */
function DeleteDialog({ place, path, entries, onClose, onDone }: { place: Place; path: string; entries: Entry[]; onClose: () => void; onDone: () => void }) {
  const toast = useToast();
  const one = entries.length === 1 ? entries[0] : null;
  return (
    <Confirm
      title={one ? `Delete ${one.name}?` : `Delete ${entries.length} items?`}
      confirmLabel="Delete"
      onClose={onClose}
      onConfirm={async () => {
        const failed: string[] = [];
        for (const e of entries) {
          try {
            await api.remove(place, joinPath(path, e.name));
          } catch (err) {
            failed.push(`${e.name}: ${message(err)}`);
          }
        }
        onDone();
        if (failed.length === entries.length) throw new Error(failed.join(" · "));
        toast("ok", one ? `Moved ${one.name} to the trash` : `Moved ${entries.length - failed.length} items to the trash`, failed.length ? `Not deleted: ${failed.join(" · ")}` : undefined);
      }}
    >
      {one === null
        ? "They go to the trash. You can restore them for 30 days."
        : one.link !== undefined
          ? "The link goes to the trash; what it leads to stays."
          : one.dir
            ? "The folder and everything in it go to the trash. You can restore it for 30 days."
            : one.names && one.names > 1
              ? `This name goes to the trash. The file has ${one.names - 1} other ${one.names === 2 ? "name" : "names"}, and stays under ${one.names === 2 ? "it" : "them"}.`
              : "The file goes to the trash. You can restore it for 30 days."}
    </Confirm>
  );
}

function NameDialog(props: { title: string; label: string; icon: LucideIcon; initial: string; onClose: () => void; onSave: (name: string) => Promise<void> }) {
  const [name, setName] = useState(props.initial);
  const act = useAction();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const n = name.trim();
    if (!n || n.includes("/") || n === "." || n === "..") {
      act.setError("Enter a name without slashes.");
      return;
    }
    if (await act.run(() => props.onSave(n))) props.onClose();
  };
  return (
    <Modal title={props.title} icon={props.icon} onClose={props.onClose}>
      <form onSubmit={submit}>
        <div className="modal-body">
          <TextField label={props.label} value={name} onChange={setName} required autoFocus />
          <ErrorBanner error={act.error} />
        </div>
        <div className="modal-foot">
          <Button type="button" onClick={props.onClose}>
            Cancel
          </Button>
          <Button variant="primary" loading={act.busy}>
            Save
          </Button>
        </div>
      </form>
    </Modal>
  );
}
