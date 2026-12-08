import { useState } from "react";
import { ChevronRight, Folder, FolderInput, FolderOpen } from "lucide-react";
import { api, type Place } from "../api";
import { Button, ErrorBanner, Modal, Skeleton, useAction, useLoad } from "../components";
import { joinPath } from "../format";

/** FolderPicker browses the folders of a place, from its top, named
 * root, to pick one: at. Folders in hide aren't offered. */
export function FolderPicker({ place, root, at, onAt, hide }: { place: Place; root: string; at: string; onAt: (p: string) => void; hide?: Set<string> }) {
  const list = useLoad(() => api.list(place, at), [JSON.stringify(place), at]);
  const folders = (list.data ?? []).filter((e) => e.dir && !hide?.has(joinPath(at, e.name))).sort((a, b) => a.name.localeCompare(b.name, undefined, { numeric: true }));
  const parts = at.split("/").filter(Boolean);
  return (
    <>
      <nav className="crumbs" aria-label="Folder">
        <button type="button" className="link" onClick={() => onAt("/")} aria-current={parts.length === 0 ? "page" : undefined}>
          <FolderOpen size={13} aria-hidden /> {root}
        </button>
        {parts.map((p, i) => (
          <span key={i} className="row" style={{ gap: 4, display: "inline-flex" }}>
            <ChevronRight size={14} aria-hidden />
            <button type="button" className="link" onClick={() => onAt("/" + parts.slice(0, i + 1).join("/"))} aria-current={i === parts.length - 1 ? "page" : undefined}>
              {p}
            </button>
          </span>
        ))}
      </nav>
      <div className="folder-picker">
        {!list.data && !list.error && <Skeleton height={14} width="60%" />}
        {list.data && folders.length === 0 && <p className="muted small">No folders here.</p>}
        {folders.length > 0 && (
          <ul aria-label="Folders">
            {folders.map((f) => (
              <li key={f.name}>
                <button type="button" className="folder-pick" onClick={() => onAt(joinPath(at, f.name))}>
                  <Folder size={16} aria-hidden />
                  <span className="truncate">{f.name}</span>
                </button>
              </li>
            ))}
          </ul>
        )}
      </div>
      <ErrorBanner error={list.error} />
    </>
  );
}

/** MoveDialog picks a folder of the place to move names, now in from, to,
 * and moves them there. A folder can't go into itself. */
export function MoveDialog({ place, root, from, names, onClose, onMoved }: { place: Place; root: string; from: string; names: string[]; onClose: () => void; onMoved: (moved: number, failed: string[]) => void }) {
  const [at, setAt] = useState(from);
  const act = useAction();
  const moving = new Set(names.map((n) => joinPath(from, n)));
  const inside = [...moving].some((m) => at === m || at.startsWith(m + "/"));
  const move = () =>
    act.run(async () => {
      let moved = 0;
      const failed: string[] = [];
      for (const n of names) {
        try {
          await api.move(place, joinPath(from, n), joinPath(at, n));
          moved++;
        } catch (e) {
          failed.push(`${n}: ${e instanceof Error ? e.message : String(e)}`);
        }
      }
      onMoved(moved, failed);
      onClose();
    });
  const what = names.length === 1 ? names[0] : `${names.length} items`;
  return (
    <Modal title={`Move ${what}`} description="Pick the folder to move to." icon={FolderInput} onClose={onClose}>
      <div className="modal-body stack" style={{ gap: 10 }}>
        <FolderPicker place={place} root={root} at={at} onAt={setAt} hide={moving} />
        <ErrorBanner error={act.error ?? (inside ? "A folder can't be moved into itself." : null)} />
      </div>
      <div className="modal-foot">
        <Button onClick={onClose}>Cancel</Button>
        <Button variant="primary" loading={act.busy} disabled={at === from || inside} onClick={move}>
          Move here
        </Button>
      </div>
    </Modal>
  );
}
