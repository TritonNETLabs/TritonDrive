import { describe, expect, it } from "vitest";
import { render, screen } from "@testing-library/react";
import { PackLine } from "./Pool";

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
