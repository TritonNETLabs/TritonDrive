import { describe, expect, it } from "vitest";
import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { App } from "./App";
import { apiError, fakeServer } from "./test/fakeServer";

const admin = { name: "admin", admin: true, created: "" };
const signedIn = { setup_needed: false, user: admin, pool: false, version: "test", sftp_port: 2222 };

describe("App", () => {
  it("asks for the first administrator on a new node", async () => {
    let state: object = { setup_needed: true, user: null, pool: false, version: "test", sftp_port: 0 };
    const calls = fakeServer({
      "GET /api/state": () => state,
      "POST /api/setup": () => {
        state = signedIn;
        return admin;
      },
      "GET /api/accounts": [],
      "GET /api/pool": { exists: false },
      "GET /api/volumes": [],
      "GET /api/shares": [],
    });
    render(<App />);
    expect(await screen.findByText("Welcome")).toBeInTheDocument();
    const user = userEvent.setup();
    await user.type(screen.getByLabelText(/^Password \*$/), "correct horse");
    await user.type(screen.getByLabelText(/Password again/), "different");
    await user.click(screen.getByRole("button", { name: /Create administrator/ }));
    expect(await screen.findByRole("alert")).toHaveTextContent("do not match");

    await user.clear(screen.getByLabelText(/Password again/));
    await user.type(screen.getByLabelText(/Password again/), "correct horse");
    await user.click(screen.getByRole("button", { name: /Create administrator/ }));
    expect(await screen.findByText("Getting started")).toBeInTheDocument();
    expect(calls.find((c) => c.path === "/api/setup")?.body).toEqual({ username: "admin", password: "correct horse" });
  });

  it("signs in and shows server errors", async () => {
    let state: object = { ...signedIn, user: null };
    fakeServer({
      "GET /api/state": () => state,
      "POST /api/login": (body: unknown) => {
        if ((body as { password: string }).password !== "right password") return apiError(401, "wrong user name or password", "denied");
        state = signedIn;
        return admin;
      },
      "GET /api/accounts": [],
      "GET /api/pool": { exists: false },
      "GET /api/volumes": [],
      "GET /api/shares": [],
    });
    render(<App />);
    const user = userEvent.setup();
    await user.type(await screen.findByLabelText(/User name/), "admin");
    await user.type(screen.getByLabelText(/Password/), "nope");
    await user.click(screen.getByRole("button", { name: "Sign in" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("wrong user name or password");
    await user.clear(screen.getByLabelText(/Password/));
    await user.type(screen.getByLabelText(/Password/), "right password");
    await user.click(screen.getByRole("button", { name: "Sign in" }));
    expect(await screen.findByText("Signed in as admin")).toBeInTheDocument();
  });

  it("explains when the server is unreachable", async () => {
    fakeServer({ "GET /api/state": () => new Response("down", { status: 503, statusText: "Unavailable" }) });
    render(<App />);
    expect(await screen.findByRole("alert")).toHaveTextContent("Cannot reach the TritonDrive server");
  });

  it("routes between pages from the sidebar", async () => {
    fakeServer({
      "GET /api/state": signedIn,
      "GET /api/accounts": [],
      "GET /api/providers": [],
      "GET /api/pool": { exists: false },
      "GET /api/volumes": [],
      "GET /api/shares": [],
      "GET /api/users": [admin],
      "GET /api/profiles": [],
      "GET /api/settings/google": { client_id: "", configured: false, redirect_url: "" },
    });
    render(<App />);
    await screen.findByText("Getting started");
    for (const [link, heading] of [
      ["Cloud accounts", "Cloud accounts"],
      ["Storage pool", "Storage pool"],
      ["Volumes", "Volumes"],
      ["Shares & users", "Shares"],
      ["Settings", "Settings"],
    ]) {
      window.location.hash = screen.getByRole("link", { name: link }).getAttribute("href")!;
      await waitFor(() => expect(screen.getByRole("heading", { level: 1, name: heading })).toBeInTheDocument());
    }
  });
});
