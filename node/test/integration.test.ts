import { readFileSync } from "node:fs";
import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import { fileURLToPath } from "node:url";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { OpenBankingClient } from "../src/index.js";

const fixtures = fileURLToPath(new URL("../../fixtures/", import.meta.url));
const readJson = <T = unknown>(name: string): T =>
  JSON.parse(readFileSync(fixtures + name, "utf8")) as T;

const API_KEY = readJson<{ apiKey: string }>("credentials.json").apiKey;
const PRIVATE_KEY = readJson<{ privateKeyPkcs8B64: string }>("keypair.json").privateKeyPkcs8B64;

let server: Server;
let baseUrl: string;
let lastSyncBody: unknown = null;
let lastHeaders: import("node:http").IncomingHttpHeaders = {};

function send(res: import("node:http").ServerResponse, status: number, body: unknown): void {
  res.writeHead(status, { "Content-Type": "application/json" });
  res.end(JSON.stringify(body));
}

beforeAll(async () => {
  server = createServer((req, res) => {
    lastHeaders = req.headers;
    // Enforce the API key — 401 otherwise.
    if (req.headers["x-api-key"] !== API_KEY) {
      send(res, 401, { error: "unauthorized" });
      return;
    }

    const url = new URL(req.url ?? "/", "http://localhost");
    const path = url.pathname;

    if (req.method === "GET" && path === "/api/accounts") {
      send(res, 200, readJson("api/accounts.json"));
      return;
    }
    if (req.method === "GET" && /^\/api\/accounts\/[^/]+\/transactions$/.test(path)) {
      send(res, 200, readJson("api/transactions.json"));
      return;
    }
    if (req.method === "GET" && path === "/api/connections") {
      send(res, 200, readJson("api/connections.json"));
      return;
    }
    if (req.method === "POST" && /^\/api\/accounts\/[^/]+\/sync$/.test(path)) {
      let raw = "";
      req.on("data", (c) => (raw += c));
      req.on("end", () => {
        lastSyncBody = JSON.parse(raw || "{}");
        send(res, 200, readJson("api/sync.json"));
      });
      return;
    }
    if (req.method === "POST" && path === "/api/sync") {
      let raw = "";
      req.on("data", (c) => (raw += c));
      req.on("end", () => {
        lastSyncBody = JSON.parse(raw || "{}");
        send(res, 200, readJson("api/sync-all.json"));
      });
      return;
    }

    send(res, 404, { error: "not found" });
  });

  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const port = (server.address() as AddressInfo).port;
  baseUrl = `http://127.0.0.1:${port}`;
});

afterAll(async () => {
  await new Promise<void>((resolve) => server.close(() => resolve()));
});

function client(apiKey = API_KEY): OpenBankingClient {
  return new OpenBankingClient({ apiBaseUrl: baseUrl, apiKey, privateKeyPkcs8: PRIVATE_KEY });
}

describe("integration against a mock API", () => {
  it("getAccounts decrypts iban/ownerName/displayName and 3 balances", async () => {
    const accounts = await client().getAccounts();
    expect(accounts).toHaveLength(1);
    const a = accounts[0]!;

    expect(a.iban).toBe("DK6466952001724927");
    expect(a.ownerName).toBe("Tatic ApS");
    expect(a.displayName).toBe("Drift");
    expect(a.balances).toHaveLength(3);

    const itbd = a.balances.find((b) => b.type === "ITBD");
    const itav = a.balances.find((b) => b.type === "ITAV");
    expect(itbd?.amount).toBe("828.13");
    expect(itav?.amount).toBe("633.90");
  });

  it("getTransactions decrypts amount and creditor", async () => {
    const page = await client().getTransactions("11111111-1111-4111-8111-111111111111", {
      limit: 50,
    });
    expect(page.total).toBe(1);
    const t = page.items[0]!;
    expect(t.amount).toBe("194.23");
    expect(t.creditorName).toBe("One.com");
  });

  it("getTransactions decrypts the upcoming rows outside items and total", async () => {
    const expected = readJson<{
      upcomingTransaction: { amount: string; creditorName: string; remittanceInformation: string };
    }>("expected.json").upcomingTransaction;
    const page = await client().getTransactions("11111111-1111-4111-8111-111111111111");
    expect(page.total).toBe(1);
    expect(page.items).toHaveLength(1);
    expect(page.upcomingAsOf).toBe("2026-12-01T06:00:00.12345+00:00");
    expect(page.upcoming).toHaveLength(1);
    const u = page.upcoming[0]!;
    expect(u.id).toBe("44444444-4444-4444-8444-444444444444");
    expect(u.status).toBe("PDNG");
    expect(u.bookingDate).toBe("2027-01-02");
    expect(u.amount).toBe(expected.amount);
    expect(u.creditorName).toBe(expected.creditorName);
    expect(u.remittanceInformation).toBe(expected.remittanceInformation);
  });

  it("getTransactions reads a response without upcoming as an empty list", async () => {
    const { items, total } = readJson<{ items: unknown[]; total: number }>("api/transactions.json");
    const older = new OpenBankingClient({
      apiBaseUrl: "http://example.test",
      apiKey: API_KEY,
      privateKeyPkcs8: PRIVATE_KEY,
      fetch: () => Promise.resolve(Response.json({ items, total })),
    });
    const page = await older.getTransactions("11111111-1111-4111-8111-111111111111");
    expect(page.items).toHaveLength(1);
    expect(page.upcoming).toEqual([]);
    expect(page.upcomingAsOf).toBeNull();
  });

  it("getConnections works", async () => {
    const conns = await client().getConnections();
    expect(conns).toHaveLength(1);
    expect(conns[0]!.aspspName).toBe("Lunar");
    expect(conns[0]!.status).toBe("Active");
  });

  it("sync POSTs a body containing the decrypted uid", async () => {
    lastSyncBody = null;
    const result = await client().sync("11111111-1111-4111-8111-111111111111");
    expect(result.totalFetched).toBe(1);
    expect(lastSyncBody).toEqual({ uid: "c5d93aa7-5e23-4da0-ba88-42b9a584492c" });
  });

  it("syncAll POSTs items with the decrypted uid", async () => {
    lastSyncBody = null;
    const result = await client().syncAll();
    expect(result.accounts).toBe(1);
    expect(lastSyncBody).toEqual({
      items: [
        {
          accountId: "11111111-1111-4111-8111-111111111111",
          uid: "c5d93aa7-5e23-4da0-ba88-42b9a584492c",
        },
      ],
    });
  });

  it("sends a User-Agent of open-banking-io/node/<version>", async () => {
    lastHeaders = {};
    await client().getAccounts();
    expect(lastHeaders["user-agent"]).toMatch(/^open-banking-io\/node\//);
  });

  it("uses a custom fetch implementation and forwards X-Api-Key/User-Agent", async () => {
    const calls: { url: string; headers: Record<string, string> }[] = [];
    const spyFetch: typeof globalThis.fetch = (input, init) => {
      const url = input instanceof Request ? input.url : String(input);
      const headers = new Headers(
        init?.headers ?? (input instanceof Request ? input.headers : undefined),
      );
      calls.push({ url, headers: Object.fromEntries(headers.entries()) });
      // Delegate to the real fetch so decryption still runs against the mock server.
      return fetch(input, init);
    };

    const spied = new OpenBankingClient({
      apiBaseUrl: baseUrl,
      apiKey: API_KEY,
      privateKeyPkcs8: PRIVATE_KEY,
      fetch: spyFetch,
    });

    const accounts = await spied.getAccounts();
    expect(accounts).toHaveLength(1);

    expect(calls).toHaveLength(1);
    expect(calls[0]!.url).toBe(`${baseUrl}/api/accounts`);
    expect(calls[0]!.headers["x-api-key"]).toBe(API_KEY);
    expect(calls[0]!.headers["user-agent"]).toMatch(/^open-banking-io\/node\//);
  });

  it("strips trailing slashes from apiBaseUrl (including a pathological input, quickly)", async () => {
    // A spy fetch that just records the URL and returns an empty account list — this lets us
    // observe how baseUrl was normalized without depending on the mock server's port.
    const seen: string[] = [];
    const spyFetch: typeof globalThis.fetch = (input) => {
      seen.push(input instanceof Request ? input.url : String(input));
      return Promise.resolve(
        new Response("[]", { headers: { "Content-Type": "application/json" } }),
      );
    };

    // One trailing slash is stripped exactly as before.
    const single = new OpenBankingClient({
      apiBaseUrl: "https://example.test/",
      apiKey: API_KEY,
      privateKeyPkcs8: PRIVATE_KEY,
      fetch: spyFetch,
    });
    await single.getAccounts();
    expect(seen.at(-1)).toBe("https://example.test/api/accounts");

    // Pathological input: 10k trailing slashes. The old /\/+$/ regex backtracks O(n²); the
    // char-scan trim must return quickly and strip every trailing slash.
    const start = performance.now();
    const many = new OpenBankingClient({
      apiBaseUrl: "https://example.test" + "/".repeat(10_000),
      apiKey: API_KEY,
      privateKeyPkcs8: PRIVATE_KEY,
      fetch: spyFetch,
    });
    await many.getAccounts();
    const elapsed = performance.now() - start;
    expect(seen.at(-1)).toBe("https://example.test/api/accounts");
    expect(elapsed).toBeLessThan(1000);
  });

  it("a wrong API key throws", async () => {
    await expect(client("wrong-key").getAccounts()).rejects.toThrow();
  });

  it("a wrong private key throws on decryption", async () => {
    const bad = new OpenBankingClient({
      apiBaseUrl: baseUrl,
      apiKey: API_KEY,
      // A different valid P-256 PKCS#8 key — derives the wrong shared secret.
      privateKeyPkcs8:
        "MIGHAgEAMBMGByqGSM49AgEGCCqGSM49AwEHBG0wawIBAQQgdB9vjCwdrF1FckSNDHrw8M7PNNkpUB/tAK/EgAbZWvihRANCAASgg8XOKlU9VeYCee9+tQKtDSkFze10CRTA4b2gGKDlHIFw+QTf1AkjAjLfWqCJ4BctUqQtAYs0v0Y90Bw1wsBF",
    });
    await expect(bad.getAccounts()).rejects.toThrow();
  });
});
