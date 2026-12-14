import { describe, expect, it } from "vitest";
import { render, screen } from "@testing-library/react";
import { ChangesLine, PackLine, importedChanges } from "./Pool";

// Small blocks packed together (ADR-0022) on the pool page.

const MB = 1024 ** 2;

describe("PackLine", () => {
  it("says what is packed, what deletes left to reclaim, and what is still on this node", () => {
    render(<PackLine packs={{ on: true, packs: 3, pieces: 1200, bytes: 12 * MB, live_bytes: 9 * MB, waiting_blocks: 40, waiting_bytes: 2 * MB }} />);
    const line = screen.getByText(/Small blocks/);
    expect(line).toHaveTextContent("1,200 in 3 packs");
    expect(line).toHaveTextContent("3.00 MB to reclaim");
    expect(line).toHaveTextContent("40 (2.00 MB) saved on this node, uploading within seconds");
  });

  it("says when everything is uploaded", () => {
    render(<PackLine packs={{ on: true, packs: 1, pieces: 5, bytes: MB, live_bytes: MB, waiting_blocks: 0, waiting_bytes: 0 }} />);
    const line = screen.getByText(/Small blocks/);
    expect(line).toHaveTextContent("5 in 1 pack · all uploaded");
    expect(line).not.toHaveTextContent("reclaim");
  });
});

// Changes reaching the accounts as they are made (ADR-0066).

describe("ChangesLine", () => {
  const now = Date.parse("2026-12-14T12:00:00Z");
  const ago = (min: number) => new Date(now - min * 60_000).toISOString();

  it("says how many accounts each change goes to, and when it last did", () => {
    render(<ChangesLine changes={{ saving: true, copies: 2, last_saved: ago(3) }} now={now} />);
    expect(screen.getByText(/Recent changes/)).toHaveTextContent("Recent changes: each goes to 2 accounts within seconds · last sent 3 min ago");
  });

  it("says when changes are only on this node, and why", () => {
    render(<ChangesLine changes={{ saving: true, copies: 2, since: ago(15), error: "b2: unavailable" }} now={now} />);
    const line = screen.getByText(/Recent changes/);
    expect(line).toHaveTextContent("some from 15 min ago are only on this node, the last try to send them failed");
    expect(line.closest("p")).toHaveAttribute("title", "b2: unavailable");
  });

  it("says when accounts asked for fewer uploads, and saves wait longer (ADR-0068)", () => {
    render(<ChangesLine changes={{ saving: true, copies: 2, last_saved: ago(0), slowed_to: 4 }} now={now} />);
    const line = screen.getByText(/Recent changes/);
    expect(line).toHaveTextContent("Recent changes: sent every 4 s for now, because an account said TritonDrive was sending too fast. Saves wait longer");
    expect(line.closest("p")).toHaveAttribute("title", expect.stringContaining("quicker again"));
    render(<ChangesLine changes={{ saving: true, copies: 2, slowed_to: 0.25 }} now={now} />);
    expect(screen.getByText(/every 0.3 s/)).toBeInTheDocument();
  });

  it("says changes wait for a snapshot after a restart", () => {
    render(<ChangesLine changes={{ saving: false, copies: 1 }} now={now} />);
    expect(screen.getByText(/Recent changes/)).toHaveTextContent("go with the next snapshot");
  });
});

describe("importedChanges", () => {
  it("says how far an import got past its snapshot", () => {
    expect(importedChanges({ batches: 4, through: "2026-12-14T12:00:00Z" })).toMatch(/^Changes made after the last snapshot came back too, up to .+\.$/);
    expect(importedChanges({ batches: 4, through: "2026-12-14T12:00:00Z", stopped: "batch 5 unreadable" })).toMatch(/Later changes could not be read\.$/);
    expect(importedChanges({ batches: 0, through: "2026-12-14T12:00:00Z", stopped: "no account answered" })).toMatch(/could not be read: the pool is as it was at/);
    expect(importedChanges({ batches: 2, through: "2026-12-14T12:00:00Z", failed: ["system"] })).toMatch(/The changes to users and shares could not be applied/);
    expect(importedChanges({ batches: 0, through: "2026-12-14T12:00:00Z" })).toBe("");
  });
});
