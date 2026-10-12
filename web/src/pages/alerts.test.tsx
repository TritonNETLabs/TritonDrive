import { describe, expect, it } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { AlertChannel, AlertRecord, Alerts } from "../api";
import { apiError, fakeServer } from "../test/fakeServer";
import { AlertSettings } from "./Alerts";

const ago = (min: number) => new Date(Date.now() - min * 60_000).toISOString();

const phone: AlertChannel = {
  id: "c1",
  kind: "ntfy",
  urgent_only: true,
  server: "https://ntfy.sh",
  topic: "tritondrive-1a2b3c",
  token_set: true,
  added: ago(600),
  label: "ntfy.sh/tritondrive-1a2b3c",
};

const discord: AlertChannel = {
  id: "c2",
  kind: "webhook",
  urgent_only: false,
  url: "https://discord.com/…",
  format: "discord",
  added: ago(600),
  label: "discord.com",
};

function record(id: string, title: string, min: number, extra: Partial<AlertRecord> = {}): AlertRecord {
  return { id, kind: "files-lost", title, text: "", urgent: true, fixed: false, time: ago(min), results: [], ...extra };
}

describe("Alert settings", () => {
  it("adds an email destination after a test that failed, then one that worked", async () => {
    let state: Alerts = { channels: [], problems: [], log: [] };
    let tries = 0;
    const calls = fakeServer({
      "GET /api/alerts": () => state,
      "POST /api/alerts/test": () => (++tries === 1 ? apiError(502, "smtp.example.com did not answer in 15s", "unavailable") : undefined),
      "POST /api/alerts": (b: unknown) => {
        const c = b as AlertChannel;
        if (!c.from) return apiError(400, "invalid request: Enter the address alerts come from.");
        state = { ...state, channels: [{ ...c, id: "c9", added: ago(0), label: "you@example.com, them@example.com", password_set: true }] };
        return state.channels[0];
      },
    });
    render(<AlertSettings />);
    expect(await screen.findByText(/None yet/)).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Add destination" }));
    const dialog = screen.getByRole("dialog", { name: "Add an alert destination" });
    expect(within(dialog).getByRole("button", { name: "Email" })).toHaveAttribute("aria-pressed", "true");
    expect(dialog).toHaveTextContent(/without encryption, so alerts still go out while TritonDrive is locked/);
    await user.type(within(dialog).getByLabelText(/Send to/), "you@example.com, them@example.com");
    await user.type(within(dialog).getByLabelText(/Mail server/), "smtp.example.com");
    await user.type(within(dialog).getByLabelText(/User name/), "nas");
    await user.type(within(dialog).getByLabelText("Password"), "app-password");

    await user.click(within(dialog).getByRole("button", { name: "Send a test" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("did not answer in 15s");
    await user.click(within(dialog).getByRole("button", { name: "Send a test" }));
    expect(await within(dialog).findByText(/Test sent. Check that it arrived./)).toBeInTheDocument();
    expect(within(dialog).queryByRole("alert")).not.toBeInTheDocument();

    // From is required by the browser too; the server's refusal still shows.
    await user.type(within(dialog).getByLabelText(/^From/), " ");
    await user.click(within(dialog).getByRole("button", { name: "Add" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("Enter the address alerts come from.");
    await user.type(within(dialog).getByLabelText(/^From/), "nas@example.com");
    await user.click(within(dialog).getByRole("button", { name: "Add" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(calls.filter((c) => c.method === "POST" && c.path === "/api/alerts").at(-1)?.body).toEqual({
      kind: "email",
      urgent_only: false,
      to: ["you@example.com", "them@example.com"],
      from: "nas@example.com",
      host: "smtp.example.com",
      security: "starttls",
      username: "nas",
      password: "app-password",
    });
    const table = await screen.findByRole("table", { name: "Alert destinations" });
    expect(within(table).getByText("you@example.com, them@example.com")).toBeInTheDocument();
    expect(within(table).getByText(/Nothing sent yet/)).toBeInTheDocument();
  });

  it("adds a webhook for urgent alerts only, and an ntfy topic that's hard to guess", async () => {
    const calls = fakeServer({
      "GET /api/alerts": { channels: [], problems: [], log: [] },
      "POST /api/alerts": (b: unknown) => ({ ...(b as object), id: "c3", added: ago(0), label: "x" }),
    });
    render(<AlertSettings />);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "Add destination" }));
    let dialog = screen.getByRole("dialog", { name: "Add an alert destination" });
    await user.click(within(dialog).getByRole("button", { name: "Webhook" }));
    expect(within(dialog).queryByLabelText(/Mail server/)).not.toBeInTheDocument();
    await user.type(within(dialog).getByLabelText(/Address/), "https://hooks.slack.com/services/T0/B0/xyz");
    await user.selectOptions(within(dialog).getByLabelText("Format"), "slack");
    await user.click(within(dialog).getByRole("checkbox", { name: /Urgent alerts only/ }));
    await user.click(within(dialog).getByRole("button", { name: "Add" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(calls.find((c) => c.method === "POST")?.body).toEqual({
      kind: "webhook",
      urgent_only: true,
      url: "https://hooks.slack.com/services/T0/B0/xyz",
      format: "slack",
    });

    await user.click(screen.getByRole("button", { name: "Add destination" }));
    dialog = screen.getByRole("dialog", { name: "Add an alert destination" });
    await user.click(within(dialog).getByRole("button", { name: "ntfy (phone)" }));
    const topic = within(dialog).getByLabelText(/Topic/) as HTMLInputElement;
    expect(topic.value).toMatch(/^tritondrive-[0-9a-f]{12}$/);
    expect(dialog).toHaveTextContent(/keep it hard to guess/);
    await user.click(within(dialog).getByRole("button", { name: "Add" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(calls.filter((c) => c.method === "POST").at(-1)?.body).toEqual({ kind: "ntfy", urgent_only: false, server: "", topic: topic.value, token: "" });
  });

  it("tests and changes a saved destination without its secrets, and removes one", async () => {
    let state: Alerts = {
      channels: [phone, discord],
      problems: [],
      log: [
        record("r2", "Files can't be read", 3, {
          results: [{ channel: "c2", kind: "webhook", label: "discord.com", error: "discord.com answered 500 Internal Server Error", trying: true }],
        }),
        record("r1", "Test alert", 90, { test: true, results: [{ channel: "c1", kind: "ntfy", label: phone.label, sent: ago(90) }] }),
      ],
    };
    const calls = fakeServer({
      "GET /api/alerts": () => state,
      "POST /api/alerts/test": undefined,
      "PUT /api/alerts/c1": (b: unknown) => {
        state = { ...state, channels: [{ ...phone, ...(b as object), label: "ntfy.sh/tritondrive-new" }, discord] };
        return state.channels[0];
      },
      "DELETE /api/alerts/c2": () => {
        state = { ...state, channels: state.channels.filter((c) => c.id !== "c2") };
        return undefined;
      },
    });
    render(<AlertSettings />);
    const table = await screen.findByRole("table", { name: "Alert destinations" });
    const rows = within(table).getAllByRole("row");
    expect(rows[0]).toHaveTextContent("ntfy.sh/tritondrive-1a2b3c");
    expect(rows[0]).toHaveTextContent("Urgent only");
    expect(rows[0]).toHaveTextContent("ntfy · Last sent 2 h ago");
    expect(rows[1]).toHaveTextContent(/Discord · Couldn't send .* ago, trying again: discord.com answered 500/);
    expect(rows[1]).not.toHaveTextContent("Urgent only");

    const user = userEvent.setup();
    await user.click(within(rows[1]).getByRole("button", { name: "Test" }));
    await waitFor(() => expect(calls.some((c) => c.path === "/api/alerts/test")).toBe(true));
    expect(calls.find((c) => c.path === "/api/alerts/test")?.body).toEqual({ id: "c2", kind: "webhook", urgent_only: false, url: "https://discord.com/…", format: "discord" });

    await user.click(within(rows[0]).getByRole("button", { name: `Change ${phone.label}` }));
    const dialog = screen.getByRole("dialog", { name: `Change ${phone.label}` });
    expect(within(dialog).queryByRole("group", { name: "Send alerts by" })).not.toBeInTheDocument();
    expect(within(dialog).getByLabelText(/Server/)).toHaveValue("");
    expect(within(dialog).getByLabelText(/Access token/)).toHaveValue("");
    expect(dialog).toHaveTextContent("Leave empty to keep the saved one.");
    expect(within(dialog).getByRole("checkbox", { name: /Urgent alerts only/ })).toBeChecked();
    await user.clear(within(dialog).getByLabelText(/Topic/));
    await user.type(within(dialog).getByLabelText(/Topic/), "tritondrive-new");
    await user.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(calls.find((c) => c.method === "PUT")?.body).toEqual({ id: "c1", kind: "ntfy", urgent_only: true, server: "", topic: "tritondrive-new", token: "" });
    expect(await within(table).findByText("ntfy.sh/tritondrive-new")).toBeInTheDocument();

    await user.click(within(table).getByRole("button", { name: "Remove discord.com" }));
    const confirm = screen.getByRole("dialog", { name: "Stop alerts to discord.com?" });
    expect(confirm).toHaveTextContent("sends one last message there");
    await user.click(within(confirm).getByRole("button", { name: "Remove" }));
    await waitFor(() => expect(within(table).queryByText("discord.com")).not.toBeInTheDocument());
    expect(calls.some((c) => c.method === "DELETE" && c.path === "/api/alerts/c2")).toBe(true);
  });

  it("shows what is wrong now, and what was sent lately", async () => {
    const log = [
      record("r7", "Fixed: Files can be read again", 1, { fixed: true, results: [{ channel: "c1", kind: "ntfy", label: phone.label, sent: ago(1) }] }),
      record("r6", "Files can't be read", 30, { results: [{ channel: "c1", kind: "ntfy", label: phone.label, error: "ntfy.sh answered 429 Too Many Requests" }] }),
      record("r5", "Test alert", 40, { test: true, results: [] }),
      record("r4", "Test alert", 50, { test: true, results: [] }),
      record("r3", "Test alert", 60, { test: true, results: [] }),
      record("r2", "Test alert", 70, { test: true, results: [] }),
      record("r1", "The oldest one", 80, { results: [] }),
    ];
    fakeServer({
      "GET /api/alerts": {
        channels: [phone],
        problems: [
          { kind: "locked", title: "TritonDrive is locked", urgent: true, since: ago(20), sent: ago(19) },
          { kind: "account-unreachable", subject: "acc1", title: "Account Drive 2 isn't answering", urgent: false, since: ago(2) },
        ],
        log,
      } satisfies Alerts,
    });
    render(<AlertSettings />);
    const now = await screen.findByRole("list", { name: "Wrong now" });
    const items = within(now).getAllByRole("listitem");
    expect(items[0]).toHaveTextContent(/Urgent.*TritonDrive is locked.*since .* ago.*sent .* ago/);
    expect(items[1]).toHaveTextContent(/Warning.*Account Drive 2 isn't answering.*sent if it doesn't pass soon/);

    const sent = screen.getByRole("list", { name: "Sent lately" });
    expect(within(sent).getAllByRole("listitem")).toHaveLength(5);
    expect(sent).toHaveTextContent("Sent to ntfy.sh/tritondrive-1a2b3c");
    expect(sent).toHaveTextContent("Not sent to ntfy.sh/tritondrive-1a2b3c: ntfy.sh answered 429 Too Many Requests");
    expect(sent).not.toHaveTextContent("The oldest one");
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Show all 7" }));
    expect(within(sent).getAllByRole("listitem")).toHaveLength(7);
    expect(sent).toHaveTextContent("The oldest one");
    await user.click(screen.getByRole("button", { name: "Show fewer" }));
    expect(within(sent).getAllByRole("listitem")).toHaveLength(5);
  });
});
