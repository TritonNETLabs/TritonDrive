import { useState, type FormEvent } from "react";
import { Lock, Plus, Trash2 } from "lucide-react";
import { api, type ACE, type ACL, type Group, type Permissions, type User } from "../api";
import { Alert, Button, Checkbox, ErrorBanner, Loading, Modal, SelectField, useAction, useLoad } from "../components";

// Owners, groups and permissions (ADR-0026), as Windows' Security tab has
// them: an ordered list of allow and deny entries, each for a user, a group,
// the owner or everyone, with rights and where they apply.

/** Rights Windows names, as access masks. */
export const rights = {
  full: 0x1f01ff,
  modify: 0x1301bf,
  readExecute: 0x1200a9,
  read: 0x120089,
  write: 0x100116,
} as const;

export function rightsLabel(m: number): string {
  switch (m) {
    case rights.full:
      return "Full control";
    case rights.modify:
      return "Modify";
    case rights.readExecute:
      return "Read & execute";
    case rights.read:
      return "Read";
    case rights.write:
      return "Write";
  }
  return `Special (0x${m.toString(16)})`;
}

/** Where an entry applies, as Windows' "Applies to" names it. */
const appliesTo: { value: string; label: string; files: boolean; folders: boolean; inheritOnly: boolean }[] = [
  { value: "this", label: "This folder only", files: false, folders: false, inheritOnly: false },
  { value: "all", label: "This folder, subfolders and files", files: true, folders: true, inheritOnly: false },
  { value: "this+folders", label: "This folder and subfolders", files: false, folders: true, inheritOnly: false },
  { value: "this+files", label: "This folder and files", files: true, folders: false, inheritOnly: false },
  { value: "below", label: "Subfolders and files only", files: true, folders: true, inheritOnly: true },
  { value: "folders", label: "Subfolders only", files: false, folders: true, inheritOnly: true },
  { value: "files", label: "Files only", files: true, folders: false, inheritOnly: true },
];

export function appliesOf(e: ACE): string {
  const a = appliesTo.find((x) => x.files === !!e.files && x.folders === !!e.folders && x.inheritOnly === !!e.inherit_only);
  return a?.value ?? "this";
}

/** who is an entry's subject as the who-select names it. */
function whoOf(e: ACE): string {
  switch (e.kind) {
    case "user":
      return e.name ? `user:${e.name}` : `uid:${e.id}`;
    case "group":
      return e.name ? `group:${e.name}` : `gid:${e.id}`;
    case "owner":
      return "owner";
    case "owning_group":
      return "owning_group";
  }
  return "everyone";
}

export function whoLabel(e: ACE): string {
  switch (e.kind) {
    case "user":
      return e.name ?? `Deleted user #${e.id}`;
    case "group":
      return e.name ? `Group ${e.name}` : `Deleted group #${e.id}`;
    case "owner":
      return e.inherit_only ? "Creator owner" : "Owner";
    case "owning_group":
      return e.inherit_only ? "Creator group" : "Owning group";
  }
  return "Everyone";
}

function setWho(e: ACE, who: string): ACE {
  const [kind, rest] = who.includes(":") ? who.split(/:(.*)/s) : [who, ""];
  const out: ACE = { ...e, id: undefined, name: undefined };
  switch (kind) {
    case "user":
      return { ...out, kind: "user", name: rest };
    case "group":
      return { ...out, kind: "group", name: rest };
    case "uid":
      return { ...out, kind: "user", id: Number(rest) };
    case "gid":
      return { ...out, kind: "group", id: Number(rest) };
  }
  return { ...out, kind: who as ACE["kind"] };
}

export function PermissionsDialog({ volume, path, dir, snapshot, onClose }: { volume: string; path: string; dir: boolean; snapshot?: number; onClose: () => void }) {
  const loaded = useLoad(
    () => Promise.all([api.permissions(volume, path, snapshot), api.users(), api.groups()]),
    [volume, path, snapshot],
  );
  const name = path.split("/").filter(Boolean).pop() ?? volume;
  return (
    <Modal title={`Permissions of ${name}`} icon={Lock} onClose={onClose} wide>
      {loaded.error ? (
        <div className="modal-body">
          <ErrorBanner error={loaded.error} />
        </div>
      ) : !loaded.data ? (
        <div className="modal-body">
          <Loading />
        </div>
      ) : (
        <Editor
          volume={volume}
          path={path}
          dir={dir}
          readOnly={!!snapshot}
          perm={loaded.data[0]}
          users={loaded.data[1]}
          groups={loaded.data[2]}
          onClose={onClose}
        />
      )}
    </Modal>
  );
}

function Editor(props: { volume: string; path: string; dir: boolean; readOnly: boolean; perm: Permissions; users: User[]; groups: Group[]; onClose: () => void }) {
  const { perm, users, groups, readOnly } = props;
  const [owner, setOwner] = useState(perm.owner?.name ?? "");
  const [group, setGroup] = useState(perm.group?.name ?? "");
  const [acl, setACL] = useState<ACL | null>(perm.acl);
  const [below, setBelow] = useState(false);
  const act = useAction();

  const who = [
    { value: "everyone", label: "Everyone" },
    { value: "owner", label: "Owner (Creator owner when inherited only)" },
    { value: "owning_group", label: "Owning group" },
    ...users.map((u) => ({ value: `user:${u.name}`, label: u.name })),
    ...groups.map((g) => ({ value: `group:${g.name}`, label: `Group ${g.name}` })),
  ];
  const rightsOptions = (current: number) => {
    const opts = Object.values(rights).map((m) => ({ value: String(m), label: rightsLabel(m) }));
    if (!opts.some((o) => o.value === String(current))) opts.push({ value: String(current), label: rightsLabel(current) });
    return opts;
  };
  const update = (i: number, e: ACE) => acl && setACL({ ...acl, entries: acl.entries.map((x, j) => (j === i ? { ...e, inherited: false } : x)) });
  const add = () => {
    const e: ACE = { type: "allow", kind: "everyone", rights: rights.readExecute, files: props.dir, folders: props.dir };
    setACL({ protected: acl?.protected ?? false, entries: [...(acl?.entries ?? []), e] });
  };
  const submit = async (ev: FormEvent) => {
    ev.preventDefault();
    const ok = await act.run(() =>
      api.setPermissions(props.volume, props.path, {
        owner,
        group,
        ...(acl ? { acl } : { remove_acl: perm.acl !== null }),
        replace_below: props.dir && below,
      }),
    );
    if (ok) props.onClose();
  };

  return (
    <form onSubmit={submit}>
      <div className="modal-body">
        <div className="grid-2">
          <SelectField
            label="Owner"
            value={owner}
            onChange={setOwner}
            options={[{ value: "", label: perm.owner && !perm.owner.name ? `Deleted user #${perm.owner.id}` : "Nobody" }, ...users.map((u) => ({ value: u.name, label: u.name }))]}
          />
          <SelectField
            label="Group"
            value={group}
            onChange={setGroup}
            options={[{ value: "", label: perm.group && !perm.group.name ? `Deleted group #${perm.group.id}` : "None" }, ...groups.map((g) => ({ value: g.name, label: g.name }))]}
          />
        </div>
        {acl === null ? (
          <Alert
            tone="info"
            title="No permissions of its own"
            action={
              !readOnly && (
                <Button type="button" icon={Plus} onClick={add}>
                  Add permissions
                </Button>
              )
            }
          >
            Everyone with access to the share may do anything here.
          </Alert>
        ) : (
          <>
            <div className="table-wrap" style={{ marginBottom: 10 }}>
              <table aria-label="Permission entries">
                <thead>
                  <tr>
                    <th>Type</th>
                    <th>Who</th>
                    <th>Rights</th>
                    {props.dir && <th>Applies to</th>}
                    <th />
                  </tr>
                </thead>
                <tbody>
                  {acl.entries.map((e, i) => (
                    <tr key={i} className={e.inherited ? "muted" : undefined}>
                      <td>
                        <select className="input" aria-label={`Type of entry ${i + 1}`} disabled={readOnly} value={e.type} onChange={(x) => update(i, { ...e, type: x.target.value as ACE["type"] })}>
                          <option value="allow">Allow</option>
                          <option value="deny">Deny</option>
                        </select>
                      </td>
                      <td>
                        <select className="input" aria-label={`Who entry ${i + 1} is for`} disabled={readOnly} value={whoOf(e)} onChange={(x) => update(i, setWho(e, x.target.value))}>
                          {who.some((w) => w.value === whoOf(e)) ? null : <option value={whoOf(e)}>{whoLabel(e)}</option>}
                          {who.map((w) => (
                            <option key={w.value} value={w.value}>
                              {w.label}
                            </option>
                          ))}
                        </select>
                        {e.inherited && <small className="muted"> inherited</small>}
                      </td>
                      <td>
                        <select className="input" aria-label={`Rights of entry ${i + 1}`} disabled={readOnly} value={String(e.rights)} onChange={(x) => update(i, { ...e, rights: Number(x.target.value) })}>
                          {rightsOptions(e.rights).map((o) => (
                            <option key={o.value} value={o.value}>
                              {o.label}
                            </option>
                          ))}
                        </select>
                      </td>
                      {props.dir && (
                        <td>
                          <select
                            className="input"
                            aria-label={`Where entry ${i + 1} applies`}
                            disabled={readOnly}
                            value={appliesOf(e)}
                            onChange={(x) => {
                              const a = appliesTo.find((y) => y.value === x.target.value)!;
                              update(i, { ...e, files: a.files, folders: a.folders, inherit_only: a.inheritOnly });
                            }}
                          >
                            {appliesTo.map((a) => (
                              <option key={a.value} value={a.value}>
                                {a.label}
                              </option>
                            ))}
                          </select>
                        </td>
                      )}
                      <td className="actions-cell">
                        {!readOnly && (
                          <Button type="button" size="sm" variant="ghost" icon={Trash2} aria-label={`Remove entry ${i + 1}`} onClick={() => setACL({ ...acl, entries: acl.entries.filter((_, j) => j !== i) })} />
                        )}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
            {!readOnly && (
              <div className="row" style={{ gap: 8, marginBottom: 12 }}>
                <Button type="button" icon={Plus} onClick={add}>
                  Add entry
                </Button>
                <Button type="button" variant="ghost" onClick={() => setACL(null)}>
                  Remove all permissions
                </Button>
              </div>
            )}
            <Checkbox
              label="Inherit from the folder above"
              checked={!acl.protected}
              onChange={(v) => !readOnly && setACL({ ...acl, protected: !v })}
              help="entries the folder above passes on stay up to date"
            />
            <p className="muted small">The first entry that mentions a right for someone decides it; a right no entry allows is denied. The owner can always change the permissions.</p>
          </>
        )}
        {props.dir && !readOnly && (
          <Checkbox label="Replace the permissions of everything inside" checked={below} onChange={setBelow} help="everything inside gets what this folder passes on" />
        )}
        <ErrorBanner error={act.error} />
      </div>
      <div className="modal-foot">
        <Button type="button" onClick={props.onClose}>
          {readOnly ? "Close" : "Cancel"}
        </Button>
        {!readOnly && (
          <Button variant="primary" loading={act.busy}>
            Save
          </Button>
        )}
      </div>
    </form>
  );
}
