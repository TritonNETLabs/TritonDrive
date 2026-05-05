import { describe, expect, it, vi } from "vitest";
import { act, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { Trash2 } from "lucide-react";
import { Avatar, Badge, Button, CapacityMeter, CopyField, Health, Menu, Modal, ToastProvider, UsageMeter, useToast } from "./components";
import { applyTheme, storedTheme } from "./theme";

describe("Menu", () => {
  function Demo({ onSelect }: { onSelect: (s: string) => void }) {
    return (
      <>
        <button>outside</button>
        <Menu
          label="Actions for x"
          items={[
            { label: "Rename", onSelect: () => onSelect("rename") },
            false,
            { label: "Delete", icon: Trash2, danger: true, onSelect: () => onSelect("delete") },
          ]}
        />
      </>
    );
  }

  it("opens, moves with arrow keys, selects and closes", async () => {
    const onSelect = vi.fn();
    render(<Demo onSelect={onSelect} />);
    const user = userEvent.setup();
    const trigger = screen.getByRole("button", { name: "Actions for x" });
    expect(trigger).toHaveAttribute("aria-haspopup", "menu");
    await user.click(trigger);
    const menu = screen.getByRole("menu");
    expect(within(menu).getAllByRole("menuitem").map((b) => b.textContent)).toEqual(["Rename", "Delete"]);
    expect(within(menu).getByRole("menuitem", { name: "Rename" })).toHaveFocus();
    await user.keyboard("{ArrowDown}");
    expect(within(menu).getByRole("menuitem", { name: "Delete" })).toHaveFocus();
    await user.keyboard("{ArrowDown}");
    expect(within(menu).getByRole("menuitem", { name: "Rename" })).toHaveFocus();
    await user.keyboard("{ArrowUp}");
    expect(within(menu).getByRole("menuitem", { name: "Delete" })).toHaveClass("danger");
    await user.keyboard("{Enter}");
    expect(onSelect).toHaveBeenCalledWith("delete");
    expect(screen.queryByRole("menu")).not.toBeInTheDocument();
  });

  it("closes on Escape, outside clicks, a second click, and scrolling", async () => {
    render(<Demo onSelect={() => {}} />);
    const user = userEvent.setup();
    const trigger = screen.getByRole("button", { name: "Actions for x" });
    await user.click(trigger);
    await user.keyboard("{Escape}");
    expect(screen.queryByRole("menu")).not.toBeInTheDocument();
    expect(trigger).toHaveFocus();
    await user.click(trigger);
    await user.click(screen.getByRole("button", { name: "outside" }));
    expect(screen.queryByRole("menu")).not.toBeInTheDocument();
    await user.click(trigger);
    await user.click(trigger);
    expect(screen.queryByRole("menu")).not.toBeInTheDocument();
    await user.click(trigger);
    act(() => {
      window.dispatchEvent(new Event("scroll"));
    });
    expect(screen.queryByRole("menu")).not.toBeInTheDocument();
  });

  it("opens upwards near the bottom of the window", async () => {
    render(<Demo onSelect={() => {}} />);
    const trigger = screen.getByRole("button", { name: "Actions for x" });
    vi.spyOn(trigger, "getBoundingClientRect").mockReturnValue({ top: 740, bottom: 760, right: 900, left: 870, width: 30, height: 20, x: 870, y: 740, toJSON: () => ({}) });
    await userEvent.setup().click(trigger);
    expect(screen.getByRole("menu").style.bottom).not.toBe("");
    expect(screen.getByRole("menu").style.top).toBe("");
  });
});

describe("Toasts", () => {
  function Notify() {
    const toast = useToast();
    return (
      <>
        <button onClick={() => toast("ok", "Saved", "Everything is fine")}>ok</button>
        <button onClick={() => toast("bad", "Failed")}>bad</button>
        <button onClick={() => toast("info", "Note")}>info</button>
      </>
    );
  }

  it("shows, dismisses and expires notifications", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    render(
      <ToastProvider>
        <Notify />
      </ToastProvider>,
    );
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    await user.click(screen.getByRole("button", { name: "ok" }));
    await user.click(screen.getByRole("button", { name: "bad" }));
    await user.click(screen.getByRole("button", { name: "info" }));
    const region = screen.getByRole("status");
    expect(within(region).getByText("Saved")).toBeInTheDocument();
    expect(within(region).getByText("Everything is fine")).toBeInTheDocument();
    await user.click(within(region).getAllByRole("button", { name: "Dismiss" })[0]);
    expect(within(region).queryByText("Saved")).not.toBeInTheDocument();
    act(() => {
      vi.advanceTimersByTime(5000);
    });
    expect(within(region).queryByText("Note")).not.toBeInTheDocument();
    expect(within(region).getByText("Failed")).toBeInTheDocument(); // errors stay longer
    act(() => {
      vi.advanceTimersByTime(4000);
    });
    expect(within(region).queryByText("Failed")).not.toBeInTheDocument();
    vi.useRealTimers();
  });

  it("does nothing without a provider", async () => {
    render(<Notify />);
    await userEvent.setup().click(screen.getByRole("button", { name: "ok" }));
    expect(screen.queryByText("Saved")).not.toBeInTheDocument();
  });
});

describe("Display components", () => {
  it("meters describe usage", () => {
    const GB = 1024 ** 3;
    const { container, rerender } = render(<CapacityMeter total={100 * GB} used={40 * GB} pool={10 * GB} />);
    expect(screen.getByRole("meter")).toHaveAccessibleName("40.0 GB of 100 GB used");
    const [pool, other] = container.querySelectorAll(".meter span");
    expect((pool as HTMLElement).style.width).toBe("10%");
    expect((other as HTMLElement).style.width).toBe("30%");
    rerender(<CapacityMeter total={0} used={5} pool={5} />);
    expect(screen.queryByRole("meter")).not.toBeInTheDocument();
    expect(container.querySelector(".meter")).toHaveAttribute("title", "The provider reports no capacity limit");

    rerender(<UsageMeter used={96} total={100} />);
    expect(container.querySelector(".meter span")).toHaveClass("full");
    rerender(<UsageMeter used={90} total={100} />);
    expect(container.querySelector(".meter span")).toHaveClass("high");
    rerender(<UsageMeter used={5 * GB} total={0} />);
    expect(screen.getByRole("meter")).toHaveAccessibleName("5.00 GB used");
  });

  it("badges, health and avatars", () => {
    render(
      <>
        <Health health="healthy" />
        <Health health="degraded" />
        <Health health="attention" />
        <Health />
        <Badge tone="ok" dot>
          On
        </Badge>
        <Avatar name="mary-jane.watson" />
        <Avatar name="bob" size="sm" />
      </>,
    );
    expect(screen.getByText("Healthy")).toBeInTheDocument();
    expect(screen.getByText("Repairing")).toBeInTheDocument();
    expect(screen.getAllByText("Needs attention")).toHaveLength(2);
    expect(screen.getByText("MJ")).toBeInTheDocument();
    expect(screen.getByText("B")).toHaveClass("sm");
  });

  it("buttons show progress", () => {
    render(
      <Button loading icon={Trash2}>
        Delete
      </Button>,
    );
    expect(screen.getByRole("button", { name: "Delete" })).toBeDisabled();
    expect(document.querySelector(".spin")).not.toBeNull();
  });

  it("copies values", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    const user = userEvent.setup();
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
    render(<CopyField value="https://nas/dav/x/" label="WebDAV address" />);
    await user.click(screen.getByRole("button", { name: "Copy WebDAV address" }));
    expect(writeText).toHaveBeenCalledWith("https://nas/dav/x/");
    expect(await screen.findByRole("button", { name: "Copied" })).toBeInTheDocument();
    writeText.mockRejectedValueOnce(new Error("insecure origin"));
    await waitFor(() => expect(screen.getByRole("button", { name: "Copy WebDAV address" })).toBeInTheDocument(), { timeout: 3000 });
    await user.click(screen.getByRole("button", { name: "Copy WebDAV address" }));
    expect(screen.getByRole("button", { name: "Copy WebDAV address" })).toBeInTheDocument();
  });

  it("modals close on Escape and the backdrop, and lock scrolling", async () => {
    const onClose = vi.fn();
    const { container } = render(
      <Modal title="Hello" description="A dialog" onClose={onClose}>
        <p>Body</p>
      </Modal>,
    );
    expect(screen.getByRole("dialog", { name: "Hello" })).toHaveFocus();
    expect(document.body.style.overflow).toBe("hidden");
    const user = userEvent.setup();
    await user.keyboard("{Escape}");
    expect(onClose).toHaveBeenCalledTimes(1);
    await user.click(screen.getByText("Body"));
    expect(onClose).toHaveBeenCalledTimes(1);
    await user.click(container.querySelector(".modal-backdrop")!);
    expect(onClose).toHaveBeenCalledTimes(2);
    await user.click(screen.getByRole("button", { name: "Close" }));
    expect(onClose).toHaveBeenCalledTimes(3);
  });
});

describe("Theme", () => {
  it("remembers a choice and applies it", () => {
    expect(storedTheme()).toBe("system");
    window.localStorage.setItem("tritondrive.theme", "dark");
    expect(storedTheme()).toBe("dark");
    window.localStorage.setItem("tritondrive.theme", "neon");
    expect(storedTheme()).toBe("system");
    applyTheme("light");
    expect(document.documentElement).toHaveAttribute("data-theme", "light");
    applyTheme("system");
    expect(document.documentElement).not.toHaveAttribute("data-theme");
  });

  it("copes with blocked storage", () => {
    vi.spyOn(Storage.prototype, "getItem").mockImplementation(() => {
      throw new Error("blocked");
    });
    expect(storedTheme()).toBe("system");
  });
});
