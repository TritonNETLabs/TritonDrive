import { describe, expect, it, vi } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { Security, SignIn, State } from "../api";
import { apiError, fakeServer } from "../test/fakeServer";
import { Locked, Setup } from "./Auth";
import { SecurityLevel } from "./Security";
import { Settings } from "./Settings";

const passwords: SignIn = { password: true };
const THP = "fFCh8M9W2y1W9Pep37kklIDJH5xeSdJMik8aDpoodkE";
const admin = { name: "admin", admin: true, created: "", sso: false, share_password: true };
const locked: State = { setup_needed: false, user: null, pool: false, version: "test", sftp_port: 0, sign_in: passwords, locked: true, level: "admin" };

function recoveryKeys() {
  let n = 0;
  return (b: unknown) => {
    n++;
    const { label } = b as { label: string };
    return { key: `TDRK1-KEY-${n}`, slot: { id: `r${n}`, kind: "recovery", label, created: new Date().toISOString() }, saved: false };
  };
}

/** createAdmin fills in setup's first step. */
async function createAdmin(user: ReturnType<typeof userEvent.setup>) {
  await user.type(screen.getByLabelText(/^Password \*$/), "correct horse");
  await user.type(screen.getByLabelText(/Password again/), "correct horse");
  await user.click(screen.getByRole("button", { name: /Create administrator/ }));
  expect(await screen.findByRole("heading", { name: "How should TritonDrive unlock after a restart?" })).toBeInTheDocument();
}

describe("Setup's security level", () => {
  it("picks Administrator by default, saves a recovery key, then sets the level", async () => {
    const calls = fakeServer({
      "POST /api/setup": admin,
      "POST /api/keys/recovery": recoveryKeys(),
      "PUT /api/security": (b: unknown) => ({ ...(b as object), env: false }),
    });
    URL.createObjectURL = vi.fn(() => "blob:key");
    URL.revokeObjectURL = vi.fn();
    const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
    const done = vi.fn();
    render(<Setup onDone={done} />);
    const user = userEvent.setup();
    await createAdmin(user);
    expect(screen.getByRole("radio", { name: /^Administrator \(recommended\)/ })).toBeChecked();
    expect(screen.getAllByRole("img", { name: /Security \d of 4/ }).map((m) => m.getAttribute("aria-label"))).toEqual([
      "Security 1 of 4",
      "Security 2 of 4",
      "Security 3 of 4",
      "Security 4 of 4",
    ]);
    await user.click(screen.getByLabelText(/Service accounts can unlock it/));
    await user.click(screen.getByRole("button", { name: "Continue" }));

    expect(await screen.findByRole("heading", { name: "Save your recovery key" })).toBeInTheDocument();
    expect(await screen.findByText("TDRK1-KEY-1")).toBeInTheDocument();
    expect(calls.filter((c) => c.path === "/api/keys/recovery").map((c) => c.body)).toEqual([{ label: "", password: "correct horse" }]);
    const go = screen.getByRole("button", { name: "Continue" });
    expect(go).toBeDisabled();
    await user.click(screen.getByRole("button", { name: "Download" }));
    expect(click).toHaveBeenCalled();
    await user.click(screen.getByLabelText(/I've saved it somewhere safe/));
    await user.click(go);
    await waitFor(() => expect(done).toHaveBeenCalled());
    expect(calls.find((c) => c.path === "/api/security")?.body).toEqual({ level: "admin", also: ["services"], password: "correct horse" });
    click.mockRestore();
  });

  it("goes straight on at Automatic, with no recovery key", async () => {
    const calls = fakeServer({ "POST /api/setup": admin, "PUT /api/security": { level: "automatic", also: [], env: false } });
    const done = vi.fn();
    render(<Setup onDone={done} />);
    const user = userEvent.setup();
    await createAdmin(user);
    await user.click(screen.getByRole("radio", { name: /^Automatic/ }));
    expect(screen.queryByLabelText(/Service accounts can unlock it/)).not.toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Continue" }));
    await waitFor(() => expect(done).toHaveBeenCalled());
    expect(calls.some((c) => c.path === "/api/keys/recovery")).toBe(false);
    expect(calls.find((c) => c.path === "/api/security")?.body).toEqual({ level: "automatic", also: [], password: "correct horse" });
  });

  it("asks for two recovery keys at Recovery key only", async () => {
    const calls = fakeServer({ "POST /api/setup": admin, "POST /api/keys/recovery": recoveryKeys(), "PUT /api/security": { level: "recovery", also: [], env: false } });
    const done = vi.fn();
    render(<Setup onDone={done} />);
    const user = userEvent.setup();
    await createAdmin(user);
    await user.click(screen.getByLabelText(/Any user can unlock it/));
    await user.click(screen.getByRole("radio", { name: /^Recovery key only/ }));
    await user.click(screen.getByRole("button", { name: "Continue" }));
    expect(await screen.findByRole("heading", { name: "Save two recovery keys" })).toBeInTheDocument();
    expect(await screen.findByText("TDRK1-KEY-2")).toBeInTheDocument();
    expect(screen.getByText("First key")).toBeInTheDocument();
    expect(screen.getByText("Second key")).toBeInTheDocument();
    expect(calls.filter((c) => c.path === "/api/keys/recovery").map((c) => (c.body as { label: string }).label)).toEqual(["First key", "Second key"]);
    await user.click(screen.getByLabelText(/I've saved both, in different places/));
    await user.click(screen.getByRole("button", { name: "Continue" }));
    await waitFor(() => expect(done).toHaveBeenCalled());
    // Who else may unlock it doesn't apply at Recovery key only.
    expect(calls.find((c) => c.path === "/api/security")?.body).toEqual({ level: "recovery", also: [], password: "correct horse" });
  });

  it("adds the Tang server at Your network, once its key is checked", async () => {
    const calls = fakeServer({
      "POST /api/setup": admin,
      "POST /api/keys/recovery": recoveryKeys(),
      "POST /api/tang/check": (b: unknown) => {
        if ((b as { url: string }).url !== "http://tang.lan") return apiError(503, "http://nope did not answer", "unavailable");
        return { url: "http://tang.lan", thumbprints: [THP] };
      },
      "POST /api/tang": { id: "t1", url: "http://tang.lan", thumbprints: [THP], volumes: [], added: "", untrusted: false },
      "PUT /api/security": (b: unknown) => {
        if ((b as Security).level !== "network") return apiError(400, "wrong level");
        return { level: "network", also: [], env: false };
      },
    });
    const done = vi.fn();
    render(<Setup onDone={done} />);
    const user = userEvent.setup();
    await createAdmin(user);
    await user.click(screen.getByRole("radio", { name: /^Your network/ }));
    await user.click(screen.getByRole("button", { name: "Continue" }));
    expect(await screen.findByText("TDRK1-KEY-1")).toBeInTheDocument();
    await user.click(screen.getByLabelText(/I've saved it somewhere safe/));
    await user.click(screen.getByRole("button", { name: "Continue" }));

    expect(await screen.findByRole("heading", { name: "Add your Tang server" })).toBeInTheDocument();
    await user.type(screen.getByLabelText(/Address/), "http://nope");
    await user.click(screen.getByRole("button", { name: "Check" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("did not answer");
    await user.clear(screen.getByLabelText(/Address/));
    await user.type(screen.getByLabelText(/Address/), "http://tang.lan");
    await user.click(screen.getByRole("button", { name: "Check" }));
    expect(await screen.findByText(THP)).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "It matches: add it" }));
    await waitFor(() => expect(done).toHaveBeenCalled());
    expect(calls.find((c) => c.method === "POST" && c.path === "/api/tang")?.body).toEqual({ url: "http://tang.lan", thumbprint: THP, password: "correct horse" });
    expect(calls.find((c) => c.path === "/api/security")?.body).toEqual({ level: "network", also: [], password: "correct horse" });
  });
});

describe("Locked", () => {
  it("unlocks with an administrator's sign-in, or with a recovery key", async () => {
    const calls = fakeServer({
      "POST /api/unlock": (b: unknown) => {
        const how = b as { password?: string; secret?: string };
        if (how.password === "pw" || how.secret === "TDRK1-GOOD") return { locked: false };
        if (how.secret) return apiError(401, "That's not one of TritonDrive's recovery keys or passphrases.", "denied");
        return apiError(401, "wrong user name or password", "denied");
      },
    });
    const done = vi.fn();
    render(<Locked state={locked} onDone={done} />);
    expect(screen.getByRole("heading", { name: "TritonDrive is locked" })).toBeInTheDocument();
    expect(screen.getByText("It restarted. An administrator needs to sign in to unlock it.")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.type(screen.getByLabelText(/User name/), "admin");
    await user.type(screen.getByLabelText(/^Password/), "bad");
    await user.click(screen.getByRole("button", { name: "Unlock" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("wrong user name or password");
    expect(done).not.toHaveBeenCalled();
    await user.clear(screen.getByLabelText(/^Password/));
    await user.type(screen.getByLabelText(/^Password/), "pw");
    await user.click(screen.getByRole("button", { name: "Unlock" }));
    await waitFor(() => expect(done).toHaveBeenCalled());
    expect(calls.find((c) => c.path === "/api/unlock")?.body).toEqual({ username: "admin", password: "bad" });

    done.mockClear();
    await user.click(screen.getByRole("button", { name: "Use a recovery key instead" }));
    expect(screen.getByText("Enter a recovery key or passphrase to unlock it.")).toBeInTheDocument();
    expect(screen.queryByLabelText(/User name/)).not.toBeInTheDocument();
    await user.type(screen.getByLabelText(/Recovery key or passphrase/), "TDRK1-BAD");
    await user.click(screen.getByRole("button", { name: "Unlock" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("That's not one of TritonDrive's recovery keys");
    await user.clear(screen.getByLabelText(/Recovery key or passphrase/));
    await user.type(screen.getByLabelText(/Recovery key or passphrase/), " TDRK1-GOOD ");
    await user.click(screen.getByRole("button", { name: "Unlock" }));
    await waitFor(() => expect(done).toHaveBeenCalled());
    expect(calls.at(-1)?.body).toEqual({ secret: "TDRK1-GOOD" });
    await user.click(screen.getByRole("button", { name: "Sign in instead" }));
    expect(screen.getByLabelText(/User name/)).toBeInTheDocument();
  });

  it("asks only for a recovery key at Recovery key only, and says when the pool didn't open", async () => {
    fakeServer({ "POST /api/unlock": { locked: true, error: "an account did not answer" } });
    render(<Locked state={{ ...locked, level: "recovery", unlock_error: "The pool's accounts did not answer." }} onDone={() => {}} />);
    expect(screen.getByText("Enter a recovery key or passphrase to unlock it.")).toBeInTheDocument();
    expect(screen.queryByLabelText(/User name/)).not.toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Sign in instead/ })).not.toBeInTheDocument();
    expect(screen.getByText(/The pool's accounts did not answer. TritonDrive tries again/)).toBeInTheDocument();
    const user = userEvent.setup();
    await user.type(screen.getByLabelText(/Recovery key or passphrase/), "TDRK1-GOOD");
    await user.click(screen.getByRole("button", { name: "Unlock" }));
    expect(await screen.findByText(/the storage pool didn't open yet: an account did not answer/)).toBeInTheDocument();
  });

  it("says what each level waits for", () => {
    const { unmount } = render(<Locked state={{ ...locked, level: "network" }} onDone={() => {}} />);
    expect(screen.getByText("It can't reach your Tang server. An administrator can sign in to unlock it.")).toBeInTheDocument();
    unmount();
    render(<Locked state={{ ...locked, level: "automatic" }} onDone={() => {}} />);
    expect(screen.getByText("It can't find its key file. Enter a recovery key or passphrase to unlock it.")).toBeInTheDocument();
    expect(screen.getByLabelText(/Recovery key or passphrase/)).toBeInTheDocument();
  });

  it("looks again every few seconds", () => {
    vi.useFakeTimers();
    const done = vi.fn();
    render(<Locked state={locked} onDone={done} />);
    vi.advanceTimersByTime(5000);
    expect(done).toHaveBeenCalledTimes(1);
    vi.useRealTimers();
  });
});

describe("Security level in Settings", () => {
  it("shows the level and raises it after the password", async () => {
    let sec: Security = { level: "admin", also: ["services"], env: false };
    const calls = fakeServer({
      "GET /api/security": () => sec,
      "PUT /api/security": (b: unknown) => {
        const r = b as { level: Security["level"]; also: Security["also"]; password: string };
        if (r.password !== "pw") return apiError(403, "access denied", "denied");
        sec = { level: r.level, also: r.also, env: false };
        return sec;
      },
    });
    render(<SecurityLevel signIn={passwords} />);
    expect(await screen.findByText("Administrator")).toBeInTheDocument();
    expect(screen.getByText("3 of 4")).toBeInTheDocument();
    expect(screen.getByText(/Waits for an administrator to sign in. .* Service accounts can unlock it too./)).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Change" }));
    const dialog = screen.getByRole("dialog");
    expect(within(dialog).getByRole("button", { name: "Save" })).toBeDisabled();
    await user.click(within(dialog).getByRole("radio", { name: /^Recovery key only/ }));
    expect(within(dialog).getByRole("heading", { name: "Raise to Recovery key only?" })).toBeInTheDocument();
    expect(within(dialog).getByText(/only a recovery key or passphrase unlocks TritonDrive .* replace its master key/)).toBeInTheDocument();
    await user.type(within(dialog).getByLabelText(/Your password/), "bad");
    await user.click(within(dialog).getByRole("button", { name: "Raise level" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("access denied");
    await user.clear(within(dialog).getByLabelText(/Your password/));
    await user.type(within(dialog).getByLabelText(/Your password/), "pw");
    await user.click(within(dialog).getByRole("button", { name: "Raise level" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(await screen.findByText("Recovery key only")).toBeInTheDocument();
    expect(calls.filter((c) => c.method === "PUT").at(-1)?.body).toEqual({ level: "recovery", also: [], password: "pw" });
  });

  it("says what lowering does, and what changing who can unlock does", async () => {
    fakeServer({ "GET /api/security": { level: "admin", also: ["services"], env: false } });
    render(<SecurityLevel signIn={passwords} />);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "Change" }));
    const dialog = screen.getByRole("dialog");
    await user.click(within(dialog).getByRole("radio", { name: /^Automatic/ }));
    expect(within(dialog).getByRole("heading", { name: "Lower to Automatic?" })).toBeInTheDocument();
    expect(within(dialog).getByText(/^After this, TritonDrive unlocks by itself. Anyone who takes this machine/)).toBeInTheDocument();
    expect(within(dialog).queryByText(/replace its master key/)).not.toBeInTheDocument();
    await user.click(within(dialog).getByRole("radio", { name: /^Administrator/ }));
    await user.click(within(dialog).getByLabelText(/Service accounts can unlock it/));
    await user.click(within(dialog).getByLabelText(/Any user can unlock it/));
    expect(within(dialog).getByRole("heading", { name: "Change who can unlock it?" })).toBeInTheDocument();
    expect(within(dialog).getByText(/Any user can unlock it too. Service accounts can't unlock it any more. TritonDrive will replace its master key/)).toBeInTheDocument();
  });

  it("says when the Docker settings choose it, and what it waits for", async () => {
    fakeServer({
      "GET /api/security": { level: "automatic", also: [], env: true, wanted: { level: "network", also: [] }, pending: "add a Tang server first" },
    });
    render(<SecurityLevel signIn={passwords} />);
    expect(await screen.findByText("Automatic")).toBeInTheDocument();
    expect(screen.getByText("Waiting to switch to Your network")).toBeInTheDocument();
    expect(screen.getByText("Add a Tang server first.")).toBeInTheDocument();
    expect(screen.getByText("Set by TD_SECURITY_LEVEL in the Docker settings. Change it there.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Change" })).not.toBeInTheDocument();
  });
});

describe("Settings after a level change", () => {
  it("shows the key slots again", async () => {
    let slots = [{ id: "a1", kind: "admin", label: "admin", created: "" }];
    const calls = fakeServer({
      "GET /api/settings/google": { client_id: "", configured: false, redirect_url: "" }, "GET /api/settings/microsoft": { client_id: "", configured: false, redirect_url: "" },
      "GET /api/tang": [],
      "GET /api/security": { level: "admin", also: [], env: false },
      "GET /api/me/sessions": [],
      "GET /api/me/activity": [],
      "GET /api/sign-in-protection": { blocked: [], protected: [], recent: [], limits: { tries: 10, window_minutes: 15, block_minutes: 60, protect_minutes: 15, place_days: 30 }, proxies: { trusted: [] } },
      "PUT /api/security": () => {
        slots = [{ id: "n1", kind: "node", label: "", created: "" }];
        return { level: "automatic", also: [], env: false };
      },
      "GET /api/keys": () => ({ current: "m", older: [], legacy: false, slots, saved: true }),
    });
    render(<Settings user={admin} onSignOut={() => {}} />);
    const user = userEvent.setup();
    await user.click(await screen.findByRole("button", { name: "Change" }));
    const dialog = screen.getByRole("dialog");
    await user.click(within(dialog).getByRole("radio", { name: /^Automatic/ }));
    await user.type(within(dialog).getByLabelText(/Your password/), "pw");
    await user.click(within(dialog).getByRole("button", { name: "Lower level" }));
    expect(await screen.findByText("This machine")).toBeInTheDocument();
    expect(calls.filter((c) => c.path === "/api/keys").length).toBeGreaterThan(1);
  });
});
