import { api, ApiError, type Exists, type Place } from "./api";

// Uploads (ADR-0060): small files go in one request, big ones in pieces
// that go on after a dropped connection. Either way the file shows only
// once it is all on the node, and a file already there is never replaced
// without asking.

/** Files bigger than piecesAbove go up in pieces of piece bytes; tests make
 * them small. A piece is a block of the node's files (ADR-0071): each piece
 * stores one whole, where a smaller piece would leave a block half written,
 * to be stored again with the next. */
export const sizes = { piecesAbove: 32 << 20, piece: 16 << 20 };
/** How often a piece is tried before the upload stops. */
const tries = 5;

/** wait pauses between tries; tests make it instant. */
export const pause = { ms: (n: number) => new Promise<void>((r) => setTimeout(r, Math.min(1000 * 2 ** n, 15000))) };

/** Ask is how an upload asks what to do where a file of its name is: Replace, Keep both, or null to skip it. */
export type Ask = () => Promise<Exists | null>;

/** uploadFile uploads file to path, asking first where a file of its
 * name is. It resolves to "done" or "skipped", and rejects with what
 * stopped it. */
export async function uploadFile(place: Place, path: string, file: File, ask: Ask, onProgress: (fraction: number) => void, exists: Exists = "fail"): Promise<"done" | "skipped"> {
  if (file.size <= sizes.piecesAbove) {
    for (;;) {
      try {
        await api.upload(place, path, file, onProgress, exists);
        return "done";
      } catch (e) {
        const next = await conflict(e, exists, ask);
        if (next === null) return "skipped";
        exists = next;
      }
    }
  }
  let id = "";
  for (;;) {
    try {
      id = (await api.startUpload(place, path, file.size, exists)).id;
      break;
    } catch (e) {
      const next = await conflict(e, exists, ask);
      if (next === null) return "skipped";
      exists = next;
    }
  }
  try {
    await sendPieces(place, id, file, onProgress);
    for (;;) {
      try {
        await api.finishUpload(place, id, exists);
        return "done";
      } catch (e) {
        // Someone put a file there meanwhile: ask, without sending it again.
        const next = await conflict(e, exists, ask);
        if (next === null) {
          await api.cancelUpload(place, id).catch(() => {});
          return "skipped";
        }
        exists = next;
      }
    }
  } catch (e) {
    // Given up on: what came of it goes, now or with the node's sweep.
    await api.cancelUpload(place, id).catch(() => {});
    throw e;
  }
}

/** conflict says what to try next after e: another choice where a file
 * was in the way and none was made yet, null to skip; anything else is
 * thrown again. */
async function conflict(e: unknown, exists: Exists, ask: Ask): Promise<Exists | null> {
  if (!(e instanceof ApiError && e.code === "exists" && exists === "fail")) throw e;
  return ask();
}

/** sendPieces sends what the node does not have of file, piece by piece.
 * After a failure it asks the node how much it has and goes on from
 * there. */
async function sendPieces(place: Place, id: string, file: File, onProgress: (fraction: number) => void) {
  let have = 0;
  let failed = 0;
  while (have < file.size) {
    const end = Math.min(have + sizes.piece, file.size);
    try {
      const at = have;
      const u = await api.uploadPiece(place, id, at, file.slice(at, end), (f) => onProgress((at + f * (end - at)) / file.size));
      have = u.have;
      failed = 0;
      onProgress(have / file.size);
    } catch (e) {
      if (e instanceof ApiError && e.status >= 400 && e.status < 500 && e.code !== "offset") throw e;
      if (++failed >= tries) throw e;
      await pause.ms(failed - 1);
      try {
        have = (await api.uploadStatus(place, id)).have;
      } catch (s) {
        if (s instanceof ApiError && s.status === 404) throw s;
        // The node is not there yet: try again from where we were.
      }
    }
  }
}

/** Upload is one thing a folder upload makes: a folder, or a file. */
export interface Upload {
  /** Where, below the folder it is uploaded to: "photos/2026/a.jpg". */
  path: string;
  file?: File;
}

/** fromPicked lists what a folder picked with <input webkitdirectory> holds.
 * Browsers leave empty folders out of it. */
export function fromPicked(files: File[]): Upload[] {
  const out: Upload[] = [];
  const dirs = new Set<string>();
  for (const f of files) {
    const rel = f.webkitRelativePath || f.name;
    const parts = rel.split("/");
    for (let i = 1; i < parts.length; i++) dirs.add(parts.slice(0, i).join("/"));
    out.push({ path: rel, file: f });
  }
  return [...[...dirs].sort().map((path) => ({ path })), ...out];
}

/** fromDropped lists what was dropped: files, and folders with
 * everything in them, empty folders too. Browsers without folder entries
 * give the files alone. */
export async function fromDropped(dt: DataTransfer): Promise<Upload[]> {
  const entries = Array.from(dt.items ?? [])
    .map((i) => (i.kind === "file" && typeof i.webkitGetAsEntry === "function" ? i.webkitGetAsEntry() : null))
    .filter((e): e is FileSystemEntry => !!e);
  if (entries.length === 0) return Array.from(dt.files ?? []).map((f) => ({ path: f.name, file: f }));
  const dirs: Upload[] = [];
  const files: Upload[] = [];
  const walk = async (e: FileSystemEntry, at: string): Promise<void> => {
    const path = at ? `${at}/${e.name}` : e.name;
    if (e.isFile) {
      const file = await new Promise<File>((res, rej) => (e as FileSystemFileEntry).file(res, rej));
      files.push({ path, file });
      return;
    }
    dirs.push({ path });
    const reader = (e as FileSystemDirectoryEntry).createReader();
    for (;;) {
      const batch = await new Promise<FileSystemEntry[]>((res, rej) => reader.readEntries(res, rej));
      if (batch.length === 0) break;
      for (const k of batch) await walk(k, path);
    }
  };
  for (const e of entries) await walk(e, "");
  return [...dirs.sort((a, b) => a.path.localeCompare(b.path)), ...files];
}
