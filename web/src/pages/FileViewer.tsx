import { useEffect, useState } from "react";
import { ChevronLeft, ChevronRight, Download, Eye } from "lucide-react";
import { api, type Place } from "../api";
import { Button, Modal, Notice, Skeleton } from "../components";
import { formatBytes } from "../format";

// Previews (ADR-0060): a file shown in the web app, with the next and
// previous files of the folder. The node serves pictures, PDFs, sound and
// video as what they are, and everything else as plain text, so nothing
// in a file runs here.

/** textLimit is how much of a text file a preview shows. */
export const textLimit = 1 << 20;

const looks: [RegExp, "image" | "pdf" | "audio" | "video" | "text"][] = [
  [/\.(png|jpe?g|gif|webp|avif|bmp)$/i, "image"],
  [/\.pdf$/i, "pdf"],
  [/\.(mp3|m4a|aac|wav|ogg|oga|opus|flac)$/i, "audio"],
  [/\.(mp4|m4v|webm|ogv|mov)$/i, "video"],
  [
    /(\.(txt|md|markdown|log|csv|tsv|json|ya?ml|toml|ini|conf|cfg|env|xml|html?|svg|css|scss|js|mjs|cjs|ts|tsx|jsx|go|py|rb|rs|java|kt|c|h|cpp|hpp|cs|php|sh|bash|zsh|ps1|bat|sql|tex|srt|vtt|nfo|properties|gitignore|dockerfile)|^(readme|license|makefile|dockerfile|changelog))$/i,
    "text",
  ],
];

/** previewKind says how a file is shown: as a picture, a PDF, sound, video or text; null for no preview. */
export function previewKind(name: string): "image" | "pdf" | "audio" | "video" | "text" | null {
  return looks.find(([re]) => re.test(name))?.[1] ?? null;
}

export interface Viewed {
  name: string;
  /** Its path in the place. */
  path: string;
  size: number;
}

/** FileViewer shows files[at], with the previous and next ones. */
export function FileViewer({ place, files, at, snapshot, onMove, onClose }: { place: Place; files: Viewed[]; at: number; snapshot?: number; onMove: (at: number) => void; onClose: () => void }) {
  const f = files[at];
  const kind = previewKind(f.name);
  const src = api.previewURL(place, f.path, snapshot);
  const prev = at > 0 ? at - 1 : null;
  const next = at < files.length - 1 ? at + 1 : null;
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "ArrowLeft" && prev !== null) onMove(prev);
      if (e.key === "ArrowRight" && next !== null) onMove(next);
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [prev, next, onMove]);
  const download = () => {
    const a = document.createElement("a");
    a.href = api.downloadURL(place, f.path, snapshot);
    a.download = f.name;
    a.click();
  };
  return (
    <Modal title={f.name} description={formatBytes(f.size)} icon={Eye} onClose={onClose} wide>
      <div className="modal-body viewer" key={f.path}>
        {kind === "image" && <img src={src} alt={f.name} />}
        {kind === "pdf" && <iframe src={src} title={f.name} />}
        {kind === "audio" && <audio src={src} controls autoPlay aria-label={f.name} />}
        {kind === "video" && <video src={src} controls autoPlay aria-label={f.name} />}
        {kind === "text" && <TextPreview src={src} size={f.size} />}
        {kind === null && (
          <div className="empty">
            <h3>There's no preview for this kind of file.</h3>
            <p>Download it to open it.</p>
          </div>
        )}
      </div>
      <div className="modal-foot spread">
        <div className="row" style={{ gap: 8 }}>
          <Button icon={ChevronLeft} disabled={prev === null} onClick={() => prev !== null && onMove(prev)} aria-label="Previous file" />
          <span className="muted small">
            {at + 1} of {files.length}
          </span>
          <Button icon={ChevronRight} disabled={next === null} onClick={() => next !== null && onMove(next)} aria-label="Next file" />
        </div>
        <Button variant="primary" icon={Download} onClick={download}>
          Download
        </Button>
      </div>
    </Modal>
  );
}

/** TextPreview shows the start of a text file: at most textLimit bytes. */
function TextPreview({ src, size }: { src: string; size: number }) {
  const [text, setText] = useState<string | null>(null);
  const [failed, setFailed] = useState(false);
  useEffect(() => {
    let live = true;
    fetch(src, { headers: { Range: `bytes=0-${textLimit - 1}` }, credentials: "same-origin" })
      .then(async (r) => {
        if (!r.ok) throw new Error(String(r.status));
        const t = await r.text();
        if (live) setText(t);
      })
      .catch(() => live && setFailed(true));
    return () => {
      live = false;
    };
  }, [src]);
  if (failed) return <Notice kind="warn">The file could not be read.</Notice>;
  if (text === null) return <Skeleton height={120} />;
  return (
    <>
      {size > textLimit && <Notice>Showing the first {formatBytes(textLimit)} of {formatBytes(size)}.</Notice>}
      <pre className="text-preview">{text}</pre>
    </>
  );
}
