import { type DragEvent, type FormEvent, useMemo, useRef, useState } from "react";
import {
  ArrowDown,
  ArrowUp,
  ChevronRight,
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
  FolderOpen,
  FolderPlus,
  FolderSymlink,
  KeyRound,
  Link2Off,
  Lock,
  type LucideIcon,
  Pencil,
  RotateCcw,
  Trash2,
  Upload,
} from "lucide-react";
import { api, ApiError, type Entry, type Place } from "../api";
import { Alert, Badge, Button, Card, Confirm, ErrorBanner, Menu, Modal, PageHeader, Skeleton, TextField, useAction, useLoad, useToast } from "../components";
import { formatAgo, formatBytes, formatTime, joinPath } from "../format";
import { PermissionsDialog } from "./Permissions";
import { filesHref, RestoreDialog, snapshotLabel } from "./Snapshots";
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

/** opensAsFolder: a folder, or a link to one, which lists through it. */
const opensAsFolder = (e: Entry) => e.dir || !!e.link_dir;

function entryIcon(e: Entry): LucideIcon {
  if (e.link !== undefined) return e.link_broken ? Link2Off : e.link_dir ? FolderSymlink : FileSymlink;
  return e.dir ? Folder : fileIcon(e.name);
}

type SortKey = "name" | "size" | "modified";

/** Files browses a volume: list, upload (button or drag and drop),
 * download, new folder, rename and delete. Given a snapshot, it browses
 * that snapshot read-only, and restores from it. Given a share instead,
 * it browses that share of the signed-in user's, as them (ADR-0051): no
 * snapshots, owners or permissions, and no changes where they may only
 * read. */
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
  const act = useAction();
  const toast = useToast();
  const [uploads, setUploads] = useState<{ name: string; progress: number }[]>([]);
  const [mkdir, setMkdir] = useState(false);
  const [renaming, setRenaming] = useState<Entry | null>(null);
  const [deleting, setDeleting] = useState<Entry | null>(null);
  const [restoring, setRestoring] = useState<{ path: string; dir: boolean } | null>(null);
  const [permissions, setPermissions] = useState<Entry | null>(null);
  const [over, setOver] = useState(false);
  const [sort, setSort] = useState<{ key: SortKey; desc: boolean }>({ key: "name", desc: false });
  const picker = useRef<HTMLInputElement>(null);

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

  const uploadFiles = async (files: File[]) => {
    let ok = 0;
    for (const file of files) {
      setUploads((u) => [...u, { name: file.name, progress: 0 }]);
      const done = await act.run(() =>
        api.upload(place, joinPath(path, file.name), file, (p) => setUploads((u) => u.map((x) => (x.name === file.name ? { ...x, progress: p } : x)))),
      );
      if (done) ok++;
      setUploads((u) => u.filter((x) => x.name !== file.name));
    }
    if (ok > 0) toast("ok", ok === 1 ? `Uploaded ${files[0].name}` : `Uploaded ${ok} files`);
    list.reload();
  };
  const onPick = (e: React.ChangeEvent<HTMLInputElement>) => {
    const files = Array.from(e.target.files ?? []);
    e.target.value = "";
    uploadFiles(files);
  };
  const onDrop = (e: DragEvent) => {
    e.preventDefault();
    setOver(false);
    const files = Array.from(e.dataTransfer.files ?? []);
    if (files.length) uploadFiles(files);
  };
  const download = (e: Entry) => {
    const a = document.createElement("a");
    a.href = api.downloadURL(place, joinPath(path, e.name), snapshot);
    a.download = e.name;
    a.click();
  };
  const sortBy = (key: SortKey) => setSort((s) => ({ key, desc: s.key === key ? !s.desc : false }));
  const SortHead = ({ k, children, className }: { k: SortKey; children: string; className?: string }) => (
    <th className={className} aria-sort={sort.key === k ? (sort.desc ? "descending" : "ascending") : "none"}>
      <button className="sort" onClick={() => sortBy(k)}>
        {children}
        {sort.key === k && (sort.desc ? <ArrowDown size={12} aria-hidden /> : <ArrowUp size={12} aria-hidden />)}
      </button>
    </th>
  );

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
                <Button variant="primary" icon={Upload} onClick={() => picker.current?.click()} disabled={locked}>
                  Upload files
                </Button>
                <input ref={picker} type="file" multiple hidden onChange={onPick} data-testid="upload" />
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
          if (snapshot || !writable) return;
          e.preventDefault();
          setOver(true);
        }}
        onDragLeave={(e) => {
          if (!e.currentTarget.contains(e.relatedTarget as Node)) setOver(false);
        }}
        onDrop={snapshot || !writable ? undefined : onDrop}
      >
        <Card>
          {!list.data && !list.error && (
            <div className="card-body stack" style={{ gap: 14 }}>
              {[0, 1, 2, 3].map((i) => (
                <Skeleton key={i} height={14} width={`${70 - i * 10}%`} />
              ))}
            </div>
          )}
          {shown && shown.length === 0 && (
            <div className="empty">
              <div className="tile-icon">
                <FolderOpen size={22} aria-hidden />
              </div>
              <h3>{snapshot ? "This folder was empty." : "This folder is empty."}</h3>
              {!snapshot && writable && (
                <>
                  <p>Drop files here, or upload them.</p>
                  <div className="actions">
                    <Button icon={Upload} onClick={() => picker.current?.click()}>
                      Upload files
                    </Button>
                  </div>
                </>
              )}
            </div>
          )}
          {entries.length > 0 && (
            <div className="table-wrap">
              <table>
                <thead>
                  <tr>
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
                    return (
                      <tr key={e.name}>
                        <td style={{ maxWidth: 0, width: "60%" }}>
                          {e.link_broken ? (
                            <span className="file-name" title={`Link to ${e.link}, which leads nowhere in this volume`}>
                              <Icon size={18} aria-hidden />
                              <span className="truncate">{e.name}</span>
                            </span>
                          ) : opensAsFolder(e) ? (
                            <a className="file-name dir" href={href(joinPath(path, e.name), snapshot)}>
                              <Icon size={18} aria-hidden />
                              <span className="truncate">{e.name}</span>
                            </a>
                          ) : (
                            <a className="file-name" href={api.downloadURL(place, joinPath(path, e.name), snapshot)} download={e.name}>
                              <Icon size={18} aria-hidden />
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
                          {(!mine || writable || (!opensAsFolder(e) && !e.link_broken)) && (
                            <Menu
                              label={`Actions for ${e.name}`}
                              items={
                                snapshot
                                  ? [
                                      !opensAsFolder(e) && !e.link_broken && { label: "Download", icon: Download, onSelect: () => download(e) },
                                      !!snap && { label: "Restore", icon: RotateCcw, onSelect: () => setRestoring({ path: joinPath(path, e.name), dir: e.dir }) },
                                      { label: "Permissions", icon: Lock, onSelect: () => setPermissions(e) },
                                    ]
                                  : [
                                      !opensAsFolder(e) && !e.link_broken && { label: "Download", icon: Download, onSelect: () => download(e) },
                                      writable && { label: "Rename", icon: Pencil, onSelect: () => setRenaming(e) },
                                      !mine && { label: "Permissions", icon: Lock, onSelect: () => setPermissions(e) },
                                      writable && { label: "Delete", icon: Trash2, danger: true, onSelect: () => setDeleting(e) },
                                    ]
                              }
                            />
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
      {deleting && (
        <Confirm
          title={`Delete ${deleting.name}?`}
          confirmLabel="Delete"
          onClose={() => setDeleting(null)}
          onConfirm={async () => {
            await api.remove(place, joinPath(path, deleting.name));
            toast("ok", `Deleted ${deleting.name}`);
            list.reload();
          }}
        >
          {deleting.link !== undefined
            ? "The link will be deleted; what it leads to stays."
            : deleting.dir
              ? "The folder and everything in it will be deleted."
              : deleting.names && deleting.names > 1
                ? `This name will be deleted. The file has ${deleting.names - 1} other ${deleting.names === 2 ? "name" : "names"}, and stays under ${deleting.names === 2 ? "it" : "them"}.`
                : "The file will be deleted."}
        </Confirm>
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
