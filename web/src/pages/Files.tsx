import { type ChangeEvent, type FormEvent, useRef, useState } from "react";
import { api, type Entry } from "../api";
import { Confirm, Empty, ErrorBanner, Modal, PageHeader, TextField, useAction, useLoad } from "../components";
import { formatBytes, formatTime, joinPath, parentPath } from "../format";

function href(volume: string, path: string) {
  return `#/files/${encodeURIComponent(volume)}?path=${encodeURIComponent(path)}`;
}

/** Files browses a volume: list, upload, download, new folder, rename and
 * delete. */
export function Files({ volume, path }: { volume: string; path: string }) {
  const list = useLoad(() => api.list(volume, path), [volume, path]);
  const act = useAction();
  const [uploads, setUploads] = useState<{ name: string; progress: number }[]>([]);
  const [mkdir, setMkdir] = useState(false);
  const [renaming, setRenaming] = useState<Entry | null>(null);
  const [deleting, setDeleting] = useState<Entry | null>(null);
  const picker = useRef<HTMLInputElement>(null);

  const parts = path.split("/").filter(Boolean);
  const upload = async (e: ChangeEvent<HTMLInputElement>) => {
    const files = Array.from(e.target.files ?? []);
    e.target.value = "";
    for (const file of files) {
      setUploads((u) => [...u, { name: file.name, progress: 0 }]);
      await act.run(() =>
        api.upload(volume, joinPath(path, file.name), file, (p) => setUploads((u) => u.map((x) => (x.name === file.name ? { ...x, progress: p } : x)))),
      );
      setUploads((u) => u.filter((x) => x.name !== file.name));
      list.reload();
    }
  };

  return (
    <>
      <PageHeader
        title={volume}
        subtitle={
          <span className="crumbs">
            <a href="#/volumes">Volumes</a> / <a href={href(volume, "/")}>{volume}</a>
            {parts.map((p, i) => (
              <span key={i}>
                {" / "}
                <a href={href(volume, "/" + parts.slice(0, i + 1).join("/"))}>{p}</a>
              </span>
            ))}
          </span>
        }
        actions={
          <>
            <button onClick={() => setMkdir(true)}>New folder</button>
            <button className="primary" onClick={() => picker.current?.click()}>
              Upload files
            </button>
            <input ref={picker} type="file" multiple hidden onChange={upload} data-testid="upload" />
          </>
        }
      />
      <ErrorBanner error={act.error ?? list.error} />
      {uploads.map((u) => (
        <div key={u.name} className="upload">
          Uploading {u.name}… {Math.round(u.progress * 100)}%
          <div className="bar">
            <span style={{ width: `${u.progress * 100}%` }} />
          </div>
        </div>
      ))}
      {list.data && list.data.length === 0 && <Empty>This folder is empty.</Empty>}
      {list.data && list.data.length > 0 && (
        <table className="files">
          <thead>
            <tr>
              <th>Name</th>
              <th>Size</th>
              <th>Modified</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {path !== "/" && (
              <tr>
                <td colSpan={4}>
                  <a href={href(volume, parentPath(path))}>↩ Up</a>
                </td>
              </tr>
            )}
            {list.data.map((e) => (
              <tr key={e.name}>
                <td>
                  {e.dir ? (
                    <a href={href(volume, joinPath(path, e.name))}>📁 {e.name}</a>
                  ) : (
                    <a href={api.downloadURL(volume, joinPath(path, e.name))} download={e.name}>
                      📄 {e.name}
                    </a>
                  )}
                </td>
                <td>{e.dir ? "—" : formatBytes(e.size)}</td>
                <td className="muted">{formatTime(e.modified)}</td>
                <td className="actions">
                  <button onClick={() => setRenaming(e)}>Rename</button>
                  <button className="danger" onClick={() => setDeleting(e)}>
                    Delete
                  </button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {mkdir && (
        <NameDialog
          title="New folder"
          label="Folder name"
          initial=""
          onClose={() => setMkdir(false)}
          onSave={async (name) => {
            await api.mkdir(volume, joinPath(path, name));
            list.reload();
          }}
        />
      )}
      {renaming && (
        <NameDialog
          title={`Rename ${renaming.name}`}
          label="New name"
          initial={renaming.name}
          onClose={() => setRenaming(null)}
          onSave={async (name) => {
            await api.move(volume, joinPath(path, renaming.name), joinPath(path, name));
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
            await api.remove(volume, joinPath(path, deleting.name));
            list.reload();
          }}
        >
          {deleting.dir ? "The folder and everything in it will be deleted." : "The file will be deleted."}
        </Confirm>
      )}
    </>
  );
}

function NameDialog(props: { title: string; label: string; initial: string; onClose: () => void; onSave: (name: string) => Promise<void> }) {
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
    <Modal title={props.title} onClose={props.onClose}>
      <form onSubmit={submit}>
        <div className="modal-body">
          <TextField label={props.label} value={name} onChange={setName} required autoFocus />
        </div>
        <ErrorBanner error={act.error} />
        <div className="modal-foot">
          <button type="button" onClick={props.onClose}>
            Cancel
          </button>
          <button className="primary" disabled={act.busy}>
            Save
          </button>
        </div>
      </form>
    </Modal>
  );
}
