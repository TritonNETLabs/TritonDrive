import { describe, expect, it } from "vitest";
import { api, ApiError } from "./api";
import { apiError, fakeServer } from "./test/fakeServer";

describe("api client", () => {
  it("sends the CSRF header and JSON bodies", async () => {
    const calls = fakeServer({ "POST /api/volumes": (body: unknown) => ({ ...(body as object), used: 0, free: -1, created: "" }) });
    const v = await api.createVolume("media", "mirror", 0);
    expect(v.name).toBe("media");
    expect(calls[0].headers["X-TritonDrive"]).toBe("1");
    expect(calls[0].headers["Content-Type"]).toBe("application/json");
    expect(calls[0].body).toEqual({ name: "media", profile: "mirror", quota: 0 });
  });

  it("turns error replies into ApiError", async () => {
    fakeServer({ "GET /api/pool": () => apiError(409, "no storage pool yet", "no_pool") });
    const err = await api.pool().catch((e) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect(err.status).toBe(409);
    expect(err.code).toBe("no_pool");
    expect(err.message).toBe("no storage pool yet");
  });

  it("copes with empty and non-JSON replies", async () => {
    fakeServer({
      "DELETE /api/shares/a": undefined,
      "GET /api/users": () => new Response("<html>oops</html>", { status: 502, statusText: "Bad Gateway" }),
    });
    await expect(api.deleteShare("a")).resolves.toBeUndefined();
    await expect(api.users()).rejects.toThrow("502 Bad Gateway");
  });

  it("escapes names and paths", async () => {
    const calls = fakeServer({ "GET /api/files/my vol": [] });
    await api.list("my vol", "/a b/c");
    expect(calls[0].path).toBe("/api/files/my%20vol?path=%2Fa%20b%2Fc");
    expect(api.downloadURL("v", "/x y")).toBe("/api/files/v/content?path=%2Fx%20y");
  });
});
