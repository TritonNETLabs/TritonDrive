import { useState } from "react";
import { ChevronRight, Database, File as FileGeneric, Folder, FolderOpen, RotateCcw, Trash2 } from "lucide-react";
import { api, type Place, type TrashItem } from "../api";
import { Button, Card, Confirm, Empty, ErrorBanner, Menu, Notice, PageHeader, Skeleton, useAction, useLoad, useToast } from "../components";
import { formatAgo, formatBytes, formatTime, parentPath } from "../format";
import { filesHref } from "./Snapshots";
import { myFilesHref } from "./Files";

// The trash (ADR-0060): what the web app deleted, kept 30 days.

/** trashHref links to a volume's trash, or to a share's. */
export function trashHref(place: { volume: string } | { share: string }) {
  return "share" in place ? `#/my-trash/${encodeURIComponent(place.share)}` : `#/trash/${encodeURIComponent(place.volume)}`;
}

const baseName = (p: string) => p.slice(p.lastIndexOf("/") + 1) || p;

/** Trash lists a volume's trash, for administrators, or what was deleted
 * from inside one of the signed-in user's shares. */
export function Trash({ volume, share }: { volume?: string; share?: string }) {
  const mine = share !== undefined;
  const place: Place = mine ? { share } : { volume: volume ?? "" };
  const name = mine ? share : (volume ?? "");
  const folderHref = (p: string) => (mine ? myFilesHref(share, p) : filesHref(volume ?? "", p));
  const items = useLoad(() => api.trash(place), [volume, share]);
  const mineShare = useLoad(async () => (mine ? ((await api.myShares()).find((s) => s.name === share) ?? null) : null), [share]);
  const writable = !mine || (mineShare.data?.access[0]?.writable ?? false);
  const act = useAction();
  const toast = useToast();
  const [forever, setForever] = useState<TrashItem | null>(null);
  const [emptying, setEmptying] = useState(false);

  const restore = (it: TrashItem) =>
    act.run(async () => {
      const { path } = await api.restoreTrashed(place, it.id);
      toast("ok", path === it.path ? `Restored ${baseName(it.path)}` : `Restored ${baseName(it.path)} as ${baseName(path)}: the name was taken`);
      items.reload();
    });

  const list = items.data ?? [];
  return (
    <>
      <PageHeader
        eyebrow={
          <nav className="crumbs" aria-label="Breadcrumb">
            {mine ? <a href="#/">My shares</a> : <a href="#/volumes">Volumes</a>}
            <ChevronRight size={14} aria-hidden />
            <a href={folderHref("/")} className="row" style={{ gap: 5, display: "inline-flex" }}>
              {mine ? <FolderOpen size={13} aria-hidden /> : <Database size={13} aria-hidden />}
              {name}
            </a>
          </nav>
        }
        title="Trash"
        subtitle={
          mine
            ? "What was deleted from this share in the web app. It is deleted for good after 30 days."
            : "What was deleted from this volume in the web app. It is deleted for good after 30 days, and counts towards the volume's space until then."
        }
        actions={
          writable &&
          list.length > 0 && (
            <Button variant="danger" icon={Trash2} onClick={() => setEmptying(true)}>
              Empty trash
            </Button>
          )
        }
      />
      <ErrorBanner error={act.error ?? items.error} />
      {!items.data && !items.error && (
        <Card>
          <div className="card-body stack" style={{ gap: 14 }}>
            {[0, 1, 2].map((i) => (
              <Skeleton key={i} height={14} width={`${70 - i * 10}%`} />
            ))}
          </div>
        </Card>
      )}
      {items.data && list.length === 0 && (
        <Empty icon={Trash2} title="The trash is empty.">
          What you delete in the web app waits here for 30 days. Files deleted over the network or by apps aren't kept here: snapshots keep those.
        </Empty>
      )}
      {list.length > 0 && (
        <Card>
          <div className="table-wrap">
            <table>
              <thead>
                <tr>
                  <th>Name</th>
                  <th className="hide-sm">Was in</th>
                  <th className="hide-sm">Size</th>
                  <th>Deleted</th>
                  <th />
                </tr>
              </thead>
              <tbody>
                {list.map((it) => {
                  const Icon = it.dir ? Folder : FileGeneric;
                  const was = parentPath(it.path);
                  return (
                    <tr key={it.id}>
                      <td style={{ maxWidth: 0, width: "40%" }}>
                        <span className="file-name">
                          <Icon size={18} aria-hidden />
                          <span className="truncate">{baseName(it.path)}</span>
                        </span>
                        <div className="muted small show-sm truncate">from {was}</div>
                      </td>
                      <td className="muted hide-sm truncate" style={{ maxWidth: 0, width: "30%" }}>
                        <a href={folderHref(was)}>{was}</a>
                      </td>
                      <td className="muted nowrap hide-sm">{formatBytes(it.size)}</td>
                      <td className="muted nowrap" title={formatTime(it.deleted)}>
                        {formatAgo(it.deleted)}
                        {it.by && <span className="hide-sm">{mine ? " by you" : ` by ${it.by}`}</span>}
                      </td>
                      <td className="actions-cell">
                        {writable && (
                          <Menu
                            label={`Actions for ${baseName(it.path)}`}
                            items={[
                              { label: "Restore", icon: RotateCcw, onSelect: () => restore(it) },
                              { label: "Delete forever", icon: Trash2, danger: true, onSelect: () => setForever(it) },
                            ]}
                          />
                        )}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        </Card>
      )}
      {!writable && mineShare.data && list.length > 0 && <Notice>You can only read this share, so you can't restore from its trash.</Notice>}
      {forever && (
        <Confirm
          title={`Delete ${baseName(forever.path)} forever?`}
          confirmLabel="Delete forever"
          onClose={() => setForever(null)}
          onConfirm={async () => {
            await api.deleteTrashed(place, forever.id);
            toast("ok", `Deleted ${baseName(forever.path)} forever`);
            items.reload();
          }}
        >
          {forever.dir ? "The folder and everything in it will be gone for good." : "The file will be gone for good."} Snapshots taken before it was deleted still have it.
        </Confirm>
      )}
      {emptying && (
        <Confirm
          title="Empty the trash?"
          confirmLabel="Empty trash"
          onClose={() => setEmptying(false)}
          onConfirm={async () => {
            const r = await api.emptyTrash(place);
            toast("ok", r.left > 0 ? `Deleted ${r.deleted} for good. ${r.left} you may not delete stayed.` : `Deleted ${r.deleted} for good`);
            items.reload();
          }}
        >
          Everything in this trash will be gone for good. Snapshots taken before it was deleted still have it.
        </Confirm>
      )}
    </>
  );
}
