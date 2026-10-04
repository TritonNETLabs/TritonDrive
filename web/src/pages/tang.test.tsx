import { describe, expect, it, vi } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { browser, type SignIn, type TangServer, type User } from "../api";
import { apiError, fakeServer } from "../test/fakeServer";
import { TangServers } from "./Tang";
import { Volumes } from "./Volumes";

const admin: User = { name: "admin", admin: true, created: "", sso: false, share_password: true };
const passwords: SignIn = { password: true };
const authentik: SignIn = { password: false, sso: "authentik", admin_group: "tritondrive-admins" };
const THP = "fFCh8M9W2y1W9Pep37kklIDJH5xeSdJMik8aDpoodkE";

function server(extra: Partial<TangServer> = {}): TangServer {
  const now = new Date().toISOString();
  return { id: "t1", url: "http://tang.lan", thumbprints: [THP], volumes: [], added: now, checked: now, answered: now, untrusted: false, ...extra };
}

describe("Tang servers", () => {
  it("adds a server once its thumbprint is checked, and removes one that opens nothing", async () => {
    let list: TangServer[] = [];
    const calls = fakeServer({
      "GET /api/tang": () => list,
      "POST /api/tang/check": (b: unknown) => {
        if ((b as { url: string }).url !== "http://tang.lan") return apiError(503, "http://tang.lan:81 did not answer", "unavailable");
        return { url: "http://tang.lan", thumbprints: [THP] };
      },
      "POST /api/tang": (b: unknown) => {
        if ((b as { password: string }).password !== "pw") return apiError(403, "access denied", "denied");
        list = [server()];
        return list[0];
      },
      "DELETE /api/tang/t1": () => {
        list = [];
        return undefined;
      },
    });
    render(<TangServers user={admin} signIn={passwords} />);
    expect(await screen.findByText(/None yet/)).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Add Tang server" }));
    const dialog = screen.getByRole("dialog", { name: "Add a Tang server" });
    await user.type(within(dialog).getByLabelText(/Address/), "http://tang.lan:81");
    await user.click(within(dialog).getByRole("button", { name: "Check" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("did not answer");
    await user.clear(within(dialog).getByLabelText(/Address/));
    await user.type(within(dialog).getByLabelText(/Address/), "http://tang.lan");
    await user.click(within(dialog).getByRole("button", { name: "Check" }));
    expect(await within(dialog).findByText(THP)).toBeInTheDocument();
    expect(dialog).toHaveTextContent(/run tang-show-keys/);
    await user.type(within(dialog).getByLabelText(/Your password/), "bad");
    await user.click(within(dialog).getByRole("button", { name: "It matches: add it" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent("access denied");
    await user.clear(within(dialog).getByLabelText(/Your password/));
    await user.type(within(dialog).getByLabelText(/Your password/), "pw");
    await user.click(within(dialog).getByRole("button", { name: "It matches: add it" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).not.toBeInTheDocument());
    expect(calls.filter((c) => c.path === "/api/tang" && c.method === "POST").at(-1)?.body).toEqual({ url: "http://tang.lan", thumbprint: THP, password: "pw" });

    const table = await screen.findByRole("table", { name: "Tang servers" });
    expect(within(table).getByText("http://tang.lan")).toBeInTheDocument();
    expect(within(table).getByText(THP)).toBeInTheDocument();
    expect(within(table).getByText("Answering")).toBeInTheDocument();
    expect(within(table).getByText(/Opens no volume yet/)).toBeInTheDocument();
    await user.click(within(table).getByRole("button", { name: "Remove http://tang.lan" }));
    const confirm = screen.getByRole("dialog", { name: "Remove tang.lan?" });
    await user.type(within(confirm).getByLabelText(/Your password/), "pw");
    await user.click(within(confirm).getByRole("button", { name: "Remove" }));
    expect(await screen.findByText(/None yet/)).toBeInTheDocument();
    expect(calls.find((c) => c.method === "DELETE")?.body).toEqual({ password: "pw" });
  });

  it("says when a server does not answer, keeps one that opens volumes, and checks keys that changed", async () => {
    let list = [
      server({ error: "dial tcp: connection refused", volumes: [{ volume: "secret", bound: true, locked: true }, { volume: "vault", bound: false, locked: false }] }),
      server({ id: "t2", url: "http://tang2.lan", untrusted: true, error: "its keys changed" }),
    ];
    const calls = fakeServer({
      "GET /api/tang": () => list,
      "POST /api/tang/check": { url: "http://tang2.lan", thumbprints: ["new-thumbprint"] },
      "POST /api/tang/t2/trust": () => {
        list = [list[0], { ...list[1], untrusted: false, error: undefined, thumbprints: ["new-thumbprint"] }];
        return list[1];
      },
    });
    render(<TangServers user={admin} signIn={passwords} />);
    const table = await screen.findByRole("table", { name: "Tang servers" });
    const [first, second] = within(table).getAllByRole("row");
    expect(within(first).getByText("Not answering")).toBeInTheDocument();
    expect(first).toHaveTextContent(/connection refused/);
    expect(first).toHaveTextContent("Opens secret, vault (once it's next open)");
    expect(within(first).getByRole("button", { name: "Remove http://tang.lan" })).toBeDisabled();
    expect(within(second).getByText("Keys changed")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(within(second).getByRole("button", { name: "Check its keys" }));
    const dialog = screen.getByRole("dialog", { name: "Check tang2.lan's keys" });
    expect(await within(dialog).findByText("new-thumbprint")).toBeInTheDocument();
    await user.type(within(dialog).getByLabelText(/Your password/), "pw");
    await user.click(within(dialog).getByRole("button", { name: "It matches: trust them" }));
    await waitFor(() => expect(within(table).queryByText("Keys changed")).not.toBeInTheDocument());
    expect(calls.find((c) => c.path === "/api/tang/t2/trust")?.body).toEqual({ thumbprint: "new-thumbprint", password: "pw" });
  });
});

describe("Volumes and Tang", () => {
  it("chooses the Tang servers that open a private volume", async () => {
    let list = [server(), server({ id: "t2", url: "http://tang2.lan:8080" })];
    const calls = fakeServer({
      "GET /api/volumes": [
        { name: "secret", profile: "single", quota: 0, used: 0, free: -1, created: "", private: true, locked: false },
        { name: "plain", profile: "single", quota: 0, used: 0, free: -1, created: "" },
      ],
      "GET /api/profiles": [],
      "GET /api/pool": { exists: true },
      "GET /api/tang": () => list,
      "PUT /api/volumes/secret/tang": (b: unknown) => {
        const ids = (b as { servers: string[] }).servers;
        list = list.map((t) => ({ ...t, volumes: ids.includes(t.id) ? [{ volume: "secret", bound: true, locked: false }] : [] }));
        return undefined;
      },
    });
    render(<Volumes />);
    const card = await screen.findByRole("article", { name: "secret" });
    expect(within(card).queryByText(/Opens through Tang/)).not.toBeInTheDocument();
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Actions for plain" }));
    expect(within(screen.getByRole("menu")).queryByRole("menuitem", { name: "Tang servers" })).not.toBeInTheDocument();
    await user.keyboard("{Escape}");
    await user.click(screen.getByRole("button", { name: "Actions for secret" }));
    await user.click(within(screen.getByRole("menu")).getByRole("menuitem", { name: "Tang servers" }));
    const dialog = screen.getByRole("dialog", { name: "Tang servers for secret" });
    await user.click(within(dialog).getByRole("checkbox", { name: /http:\/\/tang\.lan/ }));
    await user.click(within(dialog).getByRole("checkbox", { name: /tang2\.lan:8080/ }));
    await user.type(within(dialog).getByLabelText(/Your password/), "pw");
    await user.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(within(screen.getByRole("article", { name: "secret" })).getByText("Opens through Tang: tang.lan, tang2.lan:8080")).toBeInTheDocument());
    expect(calls.find((c) => c.method === "PUT")?.body).toEqual({ servers: ["t1", "t2"], password: "pw" });

    // Taking one away warns that the volume's key changes.
    await user.click(screen.getByRole("button", { name: "Actions for secret" }));
    await user.click(within(screen.getByRole("menu")).getByRole("menuitem", { name: "Tang servers" }));
    const again = screen.getByRole("dialog", { name: "Tang servers for secret" });
    await user.click(within(again).getByRole("checkbox", { name: /tang2\.lan:8080/ }));
    expect(again).toHaveTextContent(/the volume gets a new key the next time it's open/);
  });

  it("sends the administrator to sign in again with an identity provider", async () => {
    fakeServer({
      "GET /api/volumes": [{ name: "secret", profile: "single", quota: 0, used: 0, free: -1, created: "", private: true, locked: true }],
      "GET /api/profiles": [],
      "GET /api/pool": { exists: true },
      "GET /api/tang": [server()],
      "PUT /api/volumes/secret/tang": (b: unknown) => {
        expect(b).toEqual({ servers: ["t1"] });
        return apiError(403, "sign in with authentik again", "reauth");
      },
    });
    const go = vi.spyOn(browser, "go").mockImplementation(() => {});
    render(<Volumes signIn={authentik} />);
    await screen.findByRole("article", { name: "secret" });
    const user = userEvent.setup();
    await user.click(screen.getByRole("button", { name: "Actions for secret" }));
    await user.click(within(screen.getByRole("menu")).getByRole("menuitem", { name: "Tang servers" }));
    const dialog = screen.getByRole("dialog", { name: "Tang servers for secret" });
    expect(within(dialog).queryByLabelText(/Your password/)).not.toBeInTheDocument();
    await user.click(within(dialog).getByRole("checkbox", { name: /tang\.lan/ }));
    expect(dialog).toHaveTextContent(/It's locked: a server can open it once someone has opened it here/);
    await user.click(within(dialog).getByRole("button", { name: "Save" }));
    await waitFor(() => expect(go).toHaveBeenCalledWith(expect.stringContaining("reauth=1")));
    expect(go.mock.calls[0][0]).toContain("return=volumes");
  });
});
