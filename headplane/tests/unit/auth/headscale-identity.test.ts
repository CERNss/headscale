import { describe, expect, test } from "vitest";

import { createTestAuth } from "./create-auth";

// headscale-plane: identity injected by headscale's /admin reverse proxy.
function setup(bootstrapOwners?: string[], defaultRole = "auditor") {
  return createTestAuth({
    headscaleApiKey: "configured-headscale-key",
    proxyAuth: {
      enabled: true,
      allowedCidrs: ["172.31.250.0/29"],
      headscaleIdentity: true,
      bootstrapOwners,
      defaultRole,
    },
  });
}

function req(headers: Record<string, string>, from = "172.31.250.2") {
  const request = new Request("http://localhost/admin/machines", { headers });
  return { request, from };
}

describe("headscale identity", () => {
  test("binds the console user to the headscale user without linking", async () => {
    const { auth } = setup();
    const { request, from } = req({
      "X-Headscale-User-Id": "7",
      "X-Headscale-User-Email": "alice@example.com",
      "X-Headscale-User-Name": encodeURIComponent("于辰宁"),
    });
    auth.registerRequestClientAddress(request, from);

    const principal = await auth.require(request);
    expect(principal.kind).toBe("proxy");
    if (principal.kind === "proxy") {
      expect(principal.user.subject).toBe("hs:7");
      expect(principal.user.headscaleUserId).toBe("7");
      expect(principal.user.role).toBe("owner"); // first user
      expect(principal.profile.name).toBe("于辰宁");
    }
    expect(await auth.claimedHeadscaleUserIds()).toEqual(new Set(["7"]));
  });

  test("second user gets the default role and its own binding", async () => {
    const { auth } = setup();
    for (const id of ["1", "2"]) {
      const { request, from } = req({ "X-Headscale-User-Id": id });
      auth.registerRequestClientAddress(request, from);
      const p = await auth.require(request);
      if (p.kind === "proxy") {
        expect(p.user.headscaleUserId).toBe(id);
        expect(p.user.role).toBe(id === "1" ? "owner" : "auditor");
      }
    }
  });

  test("bootstrap owners match the OIDC identity, not email", async () => {
    const { auth } = setup(["https://idp.example/boss-sub"]);
    const first = req({ "X-Headscale-User-Id": "1" });
    auth.registerRequestClientAddress(first.request, first.from);
    await auth.require(first.request);

    // Same email as a bootstrap owner but a different subject: no promotion.
    const impostor = req({
      "X-Headscale-User-Id": "2",
      "X-Headscale-User-Email": "boss@example.com",
      "X-Headscale-User-Provider-Id": "https://idp.example/other-sub",
    });
    auth.registerRequestClientAddress(impostor.request, impostor.from);
    const ip = await auth.require(impostor.request);
    expect(ip.kind === "proxy" && ip.user.role).toBe("auditor");

    const boss = req({
      "X-Headscale-User-Id": "3",
      "X-Headscale-User-Provider-Id": "https://idp.example/boss-sub",
    });
    auth.registerRequestClientAddress(boss.request, boss.from);
    const p = await auth.require(boss.request);
    expect(p.kind === "proxy" && p.user.role).toBe("owner");
  });

  test("ignores identity headers from outside the headscale network", async () => {
    const { auth } = setup();
    const { request } = req({ "X-Headscale-User-Id": "1" });
    auth.registerRequestClientAddress(request, "172.31.0.9");
    await expect(auth.require(request)).rejects.toThrow("No session cookie found");
  });

  test("ignores non-numeric ids and generic proxy headers", async () => {
    const { auth } = setup();
    const { request, from } = req({ "X-Headscale-User-Id": "1 OR 1=1", "Remote-User": "alice" });
    auth.registerRequestClientAddress(request, from);
    await expect(auth.require(request)).rejects.toThrow("No session cookie found");
  });
});
