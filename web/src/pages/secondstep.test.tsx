import { describe, expect, it, vi } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { AppPassword, SecondStepStatus, State, User } from "../api";
import { ToastProvider } from "../components";
import { apiError, fakeServer } from "../test/fakeServer";
import { Locked, Login } from "./Auth";
import { AppPasswords, RequireSecondStep, SecondStepSettings } from "./SecondStep";
import { Shares } from "./Shares";

const alice: User = { name: "alice", admin: false, created: "", sso: false, share_password: true };
const setup = { secret: "JBSWY3DPEHPK3PXP", uri: "otpauth://totp/TritonDrive:alice?secret=JBSWY3DPEHPK3PXP&issuer=TritonDrive", qr: "data:image/png;base64,iVBORw0KGgo=" };
const tenCodes = ["abcd-efgh-jkmn", "pqrs-tuvw-xyz2", "3456-789a-bcde", "fghj-kmnp-qrst", "uvwx-yz23-4567", "89ab-cdef-ghjk", "mnpq-rstu-vwxy", "z234-5678-9abc", "defg-hjkm-npqr", "stuv-wxyz-2345"];

async function signInWithPassword(user: ReturnType<typeof userEvent.setup>, name = "alice") {
  await user.type(screen.getByLabelText(/User name/), name);
  await user.type(screen.getByLabelText(/^Password/), "alice's password");
  await user.click(screen.getByRole("button", { name: "Sign in" }));
}

describe("Signing in with a second step (ADR-0058)", () => {
  it("asks for the code after the password, and takes a recovery code", async () => {
    const calls = fakeServer({
      "POST /api/login": { next: "code", pending: "p1" },
      "POST /api/login/code": (b: unknown) =>
        (b as { code: string }).code === "123456" ? { user: alice } : apiError(403, "That code is wrong. Type the newest one from your app, or a recovery code.", "denied"),
    });
    const done = vi.fn();
    render(<Login onDone={done} signIn={{ password: true }} />);
    const user = userEvent.setup();
    await signInWithPassword(user);
    expect(await screen.findByRole("heading", { name: "Enter your code" })).toBeInTheDocument();
    expect(done).not.toHaveBeenCalled();
    await user.type(screen.getByLabelText(/^Code/), "654321");
    await user.click(screen.getByRole("button", { name: "Sign in" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("That code is wrong.");
    await user.clear(screen.getByLabelText(/^Code/));
    await user.type(screen.getByLabelText(/^Code/), " 123456 ");
    await user.click(screen.getByRole("button", { name: "Sign in" }));
    await waitFor(() => expect(done).toHaveBeenCalled());
    expect(calls.filter((c) => c.path === "/api/login/code").map((c) => c.body)).toEqual([
      { pending: "p1", code: "654321" },
      { pending: "p1", code: "123456" },
    ]);
  });

  it("asks for the password again when the sign-in ended, or on Back", async () => {
    fakeServer({
      "POST /api/login": { next: "code", pending: "p1" },
      "POST /api/login/code": () => apiError(401, "Too many wrong codes. Sign in again.", "start_again"),
    });
    render(<Login onDone={() => {}} signIn={{ password: true }} />);
    const user = userEvent.setup();
    await signInWithPassword(user);
    await user.type(await screen.findByLabelText(/^Code/), "000000");
    await user.click(screen.getByRole("button", { name: "Sign in" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("Too many wrong codes. Sign in again.");
    expect(screen.getByLabelText(/^Password/)).toHaveValue("");
    expect(screen.getByLabelText(/User name/)).toHaveValue("alice");

    await user.type(screen.getByLabelText(/^Password/), "alice's password");
    await user.click(screen.getByRole("button", { name: "Sign in" }));
    await user.click(await screen.findByRole("button", { name: "Back" }));
    expect(screen.getByRole("heading", { name: "Sign in" })).toBeInTheDocument();
    expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  });

  it("adds the step at sign-in when it is required, then shows the recovery codes once", async () => {
    URL.createObjectURL = vi.fn(() => "blob:codes");
    URL.revokeObjectURL = vi.fn();
    const click = vi.spyOn(HTMLAnchorElement.prototype, "click").mockImplementation(() => {});
    const calls = fakeServer({
      "POST /api/login": { next: "setup", pending: "p2" },
      "POST /api/login/setup": setup,
      "POST /api/login/code": { user: alice, recovery_codes: tenCodes },
    });
    const done = vi.fn();
    render(<Login onDone={done} signIn={{ password: true }} />);
    const user = userEvent.setup();
    await signInWithPassword(user, "Alice");
    expect(await screen.findByRole("heading", { name: "Add a second sign-in step" })).toBeInTheDocument();
    expect(await screen.findByRole("img", { name: "QR code that adds TritonDrive to your authenticator app" })).toHaveAttribute("src", setup.qr);
    expect(screen.getByText(setup.secret)).toBeInTheDocument();
    await user.type(screen.getByLabelText(/Code from the app/), "123456");
    await user.click(screen.getByRole("button", { name: "Continue" }));
    expect(await screen.findByRole("heading", { name: "Save your recovery codes" })).toBeInTheDocument();
    expect(screen.getAllByText("Save your recovery codes")).toHaveLength(1);
    expect(within(screen.getByRole("list", { name: "Recovery codes" })).getAllByRole("listitem")).toHaveLength(10);
    expect(done).not.toHaveBeenCalled();
    await user.click(screen.getByRole("button", { name: "Download" }));
    expect(click).toHaveBeenCalled();
    expect(screen.getByRole("button", { name: "Continue" })).toBeDisabled();
    await user.click(screen.getByLabelText(/I've saved them/));
    await user.click(screen.getByRole("button", { name: "Continue" }));
    expect(done).toHaveBeenCalled();
    expect(calls.map((c) => `${c.method} ${c.path}`)).toEqual(["POST /api/login", "POST /api/login/setup", "POST /api/login/code"]);
    click.mockRestore();
  });

  it("asks for the code after the password unlocked TritonDrive", async () => {
    const locked: State = { setup_needed: false, user: null, pool: false, version: "test", sftp_port: 0, sign_in: { password: true }, locked: true, level: "admin" };
    fakeServer({
      "POST /api/unlock": { locked: false, next: "code", pending: "p3" },
      "POST /api/login/code": { user: { ...alice, admin: true } },
    });
    const done = vi.fn();
    render(<Locked state={locked} onDone={done} />);
    const user = userEvent.setup();
    await user.type(screen.getByLabelText(/User name/), "admin");
    await user.type(screen.getByLabelText(/^Password/), "pw");
    await user.click(screen.getByRole("button", { name: "Unlock" }));
    expect(await screen.findByRole("heading", { name: "Enter your code" })).toBeInTheDocument();
    expect(done).not.toHaveBeenCalled();
    await user.type(screen.getByLabelText(/^Code/), "123456");
    await user.click(screen.getByRole("button", { name: "Sign in" }));
    await waitFor(() => expect(done).toHaveBeenCalled());
  });
});

describe("Your second step in Settings (ADR-0058)", () => {
  it("turns it on with the password and a code, makes new recovery codes, and turns it off", async () => {
    let status: SecondStepStatus = { on: false, recovery_left: 0, required: false };
    const calls = fakeServer({
      "GET /api/me/second-step": () => status,
      "POST /api/me/second-step/start": (b: unknown) => ((b as { password: string }).password === "pw" ? setup : apiError(403, "Your password is wrong.", "denied")),
      "POST /api/me/second-step/confirm": () => {
        status = { on: true, recovery_left: 10, required: false };
        return { recovery_codes: tenCodes };
      },
      "POST /api/me/second-step/recovery-codes": () => ({ recovery_codes: tenCodes }),
      "POST /api/me/second-step/off": () => {
        status = { on: false, recovery_left: 0, required: false };
      },
    });
    const changed = vi.fn();
    render(
      <ToastProvider>
        <SecondStepSettings user={alice} onChange={changed} />
      </ToastProvider>,
    );
    expect(await screen.findByText("Off. Signing in asks only for your password.")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Turn on" }));
    let dialog = screen.getByRole("dialog", { name: "Turn on a second step" });
    await user.type(within(dialog).getByLabelText(/Your password/), "nope");
    await user.click(within(dialog).getByRole("button", { name: "Continue" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("Your password is wrong.");
    await user.clear(within(dialog).getByLabelText(/Your password/));
    await user.type(within(dialog).getByLabelText(/Your password/), "pw");
    await user.click(within(dialog).getByRole("button", { name: "Continue" }));
    expect(await screen.findByRole("img", { name: /QR code/ })).toBeInTheDocument();
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
    await user.type(screen.getByLabelText(/Code from the app/), "123456");
    await user.click(screen.getByRole("button", { name: "Turn on" }));
    expect(await screen.findByRole("list", { name: "Recovery codes" })).toBeInTheDocument();
    expect(screen.getByText("Second step is on. Your other browsers are signed out.")).toBeInTheDocument();
    expect(changed).toHaveBeenCalledTimes(1);
    await user.click(screen.getByLabelText(/I've saved them/));
    await user.click(screen.getByRole("button", { name: "Done" }));
    expect(await screen.findByText("10 recovery codes left.")).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "New recovery codes" }));
    dialog = screen.getByRole("dialog", { name: "Make new recovery codes?" });
    await user.type(within(dialog).getByLabelText(/Your password/), "pw");
    await user.click(within(dialog).getByRole("button", { name: "Make new codes" }));
    expect(await screen.findByRole("list", { name: "Recovery codes" })).toBeInTheDocument();
    await user.click(screen.getByLabelText(/I've saved them/));
    await user.click(screen.getByRole("button", { name: "Done" }));

    await user.click(await screen.findByRole("button", { name: "Turn off" }));
    dialog = screen.getByRole("dialog", { name: "Turn off the second step?" });
    await user.type(within(dialog).getByLabelText(/Your password/), "pw");
    await user.click(within(dialog).getByRole("button", { name: "Turn off" }));
    expect(await screen.findByText("Off. Signing in asks only for your password.")).toBeInTheDocument();
    expect(changed).toHaveBeenCalledTimes(2);
    expect(calls.filter((c) => c.method === "POST").map((c) => `${c.path} ${JSON.stringify(c.body)}`)).toEqual([
      '/api/me/second-step/start {"password":"nope"}',
      '/api/me/second-step/start {"password":"pw"}',
      '/api/me/second-step/confirm {"code":"123456"}',
      '/api/me/second-step/recovery-codes {"password":"pw"}',
      '/api/me/second-step/off {"password":"pw"}',
    ]);
  });

  it("can't be turned off when required, and warns when recovery codes run low", async () => {
    fakeServer({ "GET /api/me/second-step": { on: true, recovery_left: 1, required: true } });
    render(<SecondStepSettings user={alice} />);
    expect(await screen.findByText("1 recovery code left.")).toBeInTheDocument();
    expect(screen.getByText(/You're running out of recovery codes/)).toBeInTheDocument();
    expect(screen.getByText("Your administrator requires it, so it stays on.")).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Turn off" })).not.toBeInTheDocument();
  });

  it("lets an administrator require it of everyone, with their password", async () => {
    let required = "off";
    const calls = fakeServer({
      "GET /api/settings/second-step": () => ({ required }),
      "PUT /api/settings/second-step": (b: unknown) => {
        required = (b as { required: string }).required;
        return { required };
      },
    });
    const changed = vi.fn();
    render(<RequireSecondStep onChange={changed} />);
    const group = await screen.findByRole("group", { name: "Who must use a second step" });
    await waitFor(() => expect(within(group).getByRole("button", { name: "Nobody" })).toHaveAttribute("aria-pressed", "true"));
    const user = userEvent.setup();
    await user.click(within(group).getByRole("button", { name: "Everyone" }));
    const dialog = screen.getByRole("dialog", { name: "Require a second step of everyone?" });
    await user.type(within(dialog).getByLabelText(/Your password/), "pw");
    await user.click(within(dialog).getByRole("button", { name: "Require it" }));
    await waitFor(() => expect(within(group).getByRole("button", { name: "Everyone" })).toHaveAttribute("aria-pressed", "true"));
    expect(calls.find((c) => c.method === "PUT")?.body).toEqual({ required: "everyone", password: "pw" });
    expect(changed).toHaveBeenCalledTimes(1);
  });
});

describe("App passwords (ADR-0058)", () => {
  it("makes one shown once, lists when it was used, and deletes it after asking", async () => {
    let list: AppPassword[] = [];
    const calls = fakeServer({
      "GET /api/me/app-passwords": () => list,
      "POST /api/me/app-passwords": (b: unknown) => {
        const p = { id: 7, name: (b as { name: string }).name, created: new Date().toISOString() };
        list = [{ ...p, used: new Date(Date.now() - 120000).toISOString(), address: "192.0.2.7" }];
        return { ...p, password: "abcde-fghjk-mnpqr-stuvw" };
      },
      "DELETE /api/me/app-passwords/7": () => {
        list = [];
      },
    });
    render(<AppPasswords user={{ ...alice, second_step: true }} />);
    expect(await screen.findByText("No app passwords yet.")).toBeInTheDocument();
    expect(screen.getByText(/With your second step on, WebDAV and SFTP take only app passwords/)).toBeInTheDocument();
    const user = userEvent.setup();
    expect(screen.getByRole("button", { name: "Make an app password" })).toBeDisabled();
    await user.type(screen.getByLabelText("App or device"), " Files on my phone ");
    await user.click(screen.getByRole("button", { name: "Make an app password" }));
    expect(await screen.findByText("abcde-fghjk-mnpqr-stuvw")).toBeInTheDocument();
    expect(screen.getByText("New app password: Files on my phone")).toBeInTheDocument();
    const table = await screen.findByRole("table", { name: "App passwords" });
    expect(within(table).getByText("Used 2 min ago from 192.0.2.7")).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Delete app password Files on my phone" }));
    await user.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Delete app password" }));
    expect(await screen.findByText("No app passwords yet.")).toBeInTheDocument();
    expect(screen.queryByText("abcde-fghjk-mnpqr-stuvw")).not.toBeInTheDocument();
    expect(calls.filter((c) => c.method !== "GET").map((c) => `${c.method} ${c.path} ${JSON.stringify(c.body ?? null)}`)).toEqual([
      'POST /api/me/app-passwords {"name":"Files on my phone"}',
      "DELETE /api/me/app-passwords/7 null",
    ]);
  });
});

describe("A user's second step, for administrators (ADR-0058)", () => {
  it("shows who has one, and turns it off with the administrator's password", async () => {
    let users: User[] = [
      { name: "admin", admin: true, created: "", sso: false, share_password: true },
      { ...alice, second_step: true },
    ];
    const calls = fakeServer({
      "GET /api/groups": [],
      "GET /api/locks": [],
      "GET /api/shares": [],
      "GET /api/volumes": [],
      "GET /api/users": () => users,
      "POST /api/users/alice/second-step/off": () => {
        users = users.map((u) => (u.name === "alice" ? { ...u, second_step: false } : u));
      },
    });
    render(
      <ToastProvider>
        <Shares sftpPort={0} />
      </ToastProvider>,
    );
    const row = (await screen.findByText("alice")).closest("tr")!;
    expect(within(row).getByText("Second step")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(within(row).getByRole("button", { name: "Actions for alice" }));
    await user.click(screen.getByRole("menuitem", { name: "Turn off second step" }));
    const dialog = screen.getByRole("dialog", { name: "Turn off alice's second step?" });
    await user.type(within(dialog).getByLabelText(/Your password/), "pw");
    await user.click(within(dialog).getByRole("button", { name: "Turn off" }));
    await waitFor(() => expect(within(row).queryByText("Second step")).not.toBeInTheDocument());
    expect(calls.find((c) => c.method === "POST")?.body).toEqual({ password: "pw" });
    await user.click(screen.getByRole("button", { name: "Actions for admin" }));
    expect(screen.queryByRole("menuitem", { name: "Turn off second step" })).not.toBeInTheDocument();
  });
});
